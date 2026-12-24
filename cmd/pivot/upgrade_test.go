package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/go-git/go-git/v5/plumbing"
	"go.uber.org/zap"

	"hyperspike.io/pivot/internal/chart"
	"hyperspike.io/pivot/internal/git"
	"hyperspike.io/pivot/internal/kubernetes"
)

// chartWith returns chart name at version, with files besides its
// Chart.yaml, by their path in the chart.
func chartWith(t *testing.T, name, version string, files map[string]string) *chart.Chart {
	t.Helper()
	all := map[string]string{"Chart.yaml": "apiVersion: v2\nname: " + name + "\nversion: " + version + "\n"}
	for k, v := range files {
		all[k] = v
	}
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for path, content := range all {
		if err := tw.WriteHeader(&tar.Header{Name: name + "/" + path, Mode: 0o644, Size: int64(len(content))}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write([]byte(content)); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return &chart.Chart{Name: name, Version: version, Archive: buf.Bytes()}
}

func digestOf(t *testing.T, c *chart.Chart) string {
	t.Helper()
	a, err := c.Artifact()
	if err != nil {
		t.Fatal(err)
	}
	return a.Digest.String()
}

// upgradeRepo makes an infra repo in a temporary directory, as pivot run
// would, with every component but Argo CD pinned to the chart the stubbed
// pull returns, so only Argo CD has an upgrade, from v3.5.0 by its README.
// It returns the repo's directory.
func upgradeRepo(t *testing.T) string {
	t.Helper()
	log := zap.NewNop().Sugar()
	charts := map[string]*chart.Chart{}
	for name := range chart.DefaultPins {
		charts[name] = chartWith(t, name, "1.0.0", nil)
	}
	// Argo CD's new chart has a cluster-scoped kind and a namespace the
	// AppProject doesn't allow yet.
	charts[chart.ArgoCD] = chartWith(t, chart.ArgoCD, "2.0.0", map[string]string{
		"templates/pc.yaml": "apiVersion: scheduling.k8s.io/v1\nkind: PriorityClass\n" +
			"metadata:\n  name: argocd\nvalue: 1000\n",
		"templates/cm.yaml": "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: x\n  namespace: argocd-extra\n" +
			"data:\n  replicas: '{{ .Values.replicas }}'\n",
	})
	old := pullPinned
	t.Cleanup(func() { pullPinned = old })
	pullPinned = func(_ context.Context, src chart.Source, _ chart.Pin) (*chart.Chart, error) {
		return charts[src.Chart], nil
	}

	dir := filepath.Join(t.TempDir(), "infra")
	if _, err := git.CreateRepo(context.Background(), log, dir, git.DefaultVersions); err != nil {
		t.Fatal(err)
	}
	initYAML, err := os.ReadFile("../../internal/git/testdata/init.yaml")
	if err != nil {
		t.Fatal(err)
	}
	els, err := git.ChartElements(initYAML, kubernetes.ChartsAppSet)
	if err != nil {
		t.Fatal(err)
	}
	files := map[string][]byte{}
	for _, e := range els {
		component, ok := componentByName(e.Path)
		if !ok {
			t.Fatalf("no component for %s", e.Path)
		}
		if component != chart.ArgoCD {
			if initYAML, err = git.SetDigest(initYAML, e.Digest, digestOf(t, charts[component])); err != nil {
				t.Fatal(err)
			}
		}
		files[filepath.Join(e.Path, git.ValuesFile)] = []byte("replicas: 2\n")
	}
	files[git.InitFile] = initYAML
	repo, err := git.OpenRepo(context.Background(), log, dir)
	if err != nil {
		t.Fatal(err)
	}
	readme, err := repo.ReadFile("README.md")
	if err != nil {
		t.Fatal(err)
	}
	readme, ok := git.SetReadmeVersion(readme, componentRepos[chart.ArgoCD], "v3.5.0")
	if !ok {
		t.Fatal("no Argo CD in the README")
	}
	files["README.md"] = readme
	if err := repo.Commit("as pivot run leaves it", files); err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestUpgradeDryRun(t *testing.T) {
	dir := upgradeRepo(t)
	var out bytes.Buffer
	err := upgrade(context.Background(), zap.NewNop().Sugar(), &out, upgradeOptions{
		dir: dir, branch: "pivot-upgrade", dryRun: true, namespace: "pivot",
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"cert-manager: up to date",
		"argo-cd: v3.5.0 → v3.6.4 (chart 2.0.0); " +
			"the pivot AppProject now allows PriorityClass.scheduling.k8s.io, argocd-extra",
		"Dry run: nothing pushed or committed.",
		// The repo's values differ from pivot's.
		"argocd/values.yaml differs from this pivot's defaults",
	} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("output lacks %q:\n%s", want, out.String())
		}
	}
	repo, err := git.OpenRepo(context.Background(), zap.NewNop().Sugar(), dir)
	if err != nil {
		t.Fatal(err)
	}
	if head, _ := repo.Repo.Head(); head.Name().Short() != "main" {
		t.Errorf("a dry run moved HEAD to %s", head.Name())
	}
}

func TestUpgradeNamedComponent(t *testing.T) {
	dir := upgradeRepo(t)
	var out bytes.Buffer
	if err := upgrade(context.Background(), zap.NewNop().Sugar(), &out, upgradeOptions{
		dir: dir, dryRun: true, components: []string{"cert-manager"},
	}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "Nothing to upgrade.") || strings.Contains(out.String(), "argo-cd") {
		t.Errorf("upgrading only cert-manager:\n%s", out.String())
	}
	if err := upgrade(context.Background(), zap.NewNop().Sugar(), &out, upgradeOptions{
		dir: dir, dryRun: true, components: []string{"postgres-operator"},
	}); err == nil || !strings.Contains(err.Error(), "unknown component") {
		t.Errorf("unknown component: %v", err)
	}
}

func TestUpgradeRefusesDowngradeAndDirtyRepo(t *testing.T) {
	dir := upgradeRepo(t)
	readme, err := os.ReadFile(filepath.Join(dir, "README.md"))
	if err != nil {
		t.Fatal(err)
	}
	newer, _ := git.SetReadmeVersion(readme, componentRepos[chart.ArgoCD], "v9.0.0")
	if err := os.WriteFile(filepath.Join(dir, "README.md"), newer, 0o600); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	err = upgrade(context.Background(), zap.NewNop().Sugar(), &out, upgradeOptions{dir: dir, dryRun: true})
	if err == nil || !strings.Contains(err.Error(), "README.md") {
		t.Errorf("dirty repo: %v", err)
	}
	repo, err := git.OpenRepo(context.Background(), zap.NewNop().Sugar(), dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := repo.Commit("newer Argo CD", map[string][]byte{"README.md": newer}); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	err = upgrade(context.Background(), zap.NewNop().Sugar(), &out, upgradeOptions{dir: dir, dryRun: true})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "argo-cd: the repo has v9.0.0, newer than this pivot's v3.6.4; not downgraded") {
		t.Errorf("downgrade:\n%s", out.String())
	}
}

// TestUpgradeSameRelease checks that a chart at the release pivot pins, but
// not pivot's chart, is only replaced when the component is named.
func TestUpgradeSameRelease(t *testing.T) {
	dir := upgradeRepo(t)
	repo, err := git.OpenRepo(context.Background(), zap.NewNop().Sugar(), dir)
	if err != nil {
		t.Fatal(err)
	}
	readme, err := repo.ReadFile("README.md")
	if err != nil {
		t.Fatal(err)
	}
	same, _ := git.SetReadmeVersion(readme, componentRepos[chart.ArgoCD], "v3.6.4")
	if err := repo.Commit("Argo CD's chart, pushed by hand", map[string][]byte{"README.md": same}); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	err = upgrade(context.Background(), zap.NewNop().Sugar(), &out, upgradeOptions{dir: dir, dryRun: true})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "argo-cd: the repo has v3.6.4, as this pivot does, but another chart") ||
		!strings.Contains(out.String(), "Nothing to upgrade.") {
		t.Errorf("same release, unnamed:\n%s", out.String())
	}
	out.Reset()
	if err := upgrade(context.Background(), zap.NewNop().Sugar(), &out, upgradeOptions{
		dir: dir, dryRun: true, components: []string{"argocd"},
	}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "argo-cd: v3.6.4 → v3.6.4 (chart 2.0.0)") {
		t.Errorf("same release, named:\n%s", out.String())
	}
}

// TestUpgradeNoReadmeRelease checks that a chart whose release the README
// doesn't give, so it could be newer, is only replaced when it's named.
func TestUpgradeNoReadmeRelease(t *testing.T) {
	dir := upgradeRepo(t)
	repo, err := git.OpenRepo(context.Background(), zap.NewNop().Sugar(), dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := repo.Commit("a README of my own", map[string][]byte{"README.md": []byte("# infra\n")}); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	err = upgrade(context.Background(), zap.NewNop().Sugar(), &out, upgradeOptions{dir: dir, dryRun: true})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "argo-cd: the README doesn't say which release the repo has") ||
		!strings.Contains(out.String(), "Nothing to upgrade.") {
		t.Errorf("no README release, unnamed:\n%s", out.String())
	}
	out.Reset()
	if err := upgrade(context.Background(), zap.NewNop().Sugar(), &out, upgradeOptions{
		dir: dir, dryRun: true, components: []string{"argo-cd"},
	}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "argo-cd: sha256:") || !strings.Contains(out.String(), "→ v3.6.4 (chart 2.0.0)") {
		t.Errorf("no README release, named:\n%s", out.String())
	}
}

// TestUpgradeRefusesStaleMain checks that pivot upgrade only starts from
// main, and only when main has what the forge's has.
func TestUpgradeRefusesStaleMain(t *testing.T) {
	dir := upgradeRepo(t)
	repo, err := git.OpenRepo(context.Background(), zap.NewNop().Sugar(), dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := repo.NewBranch("elsewhere"); err != nil {
		t.Fatal(err)
	}
	err = upgrade(context.Background(), zap.NewNop().Sugar(), &bytes.Buffer{}, upgradeOptions{dir: dir, dryRun: true})
	if !errors.Is(err, git.ErrNotOnMain) {
		t.Errorf("on another branch: %v", err)
	}
	// A commit the forge merged that main hasn't pulled.
	if err := repo.Commit("merged in the forge", map[string][]byte{"x": []byte("x")}); err != nil {
		t.Fatal(err)
	}
	head, err := repo.Repo.Head()
	if err != nil {
		t.Fatal(err)
	}
	ref := plumbing.NewHashReference(plumbing.NewRemoteReferenceName(localRemote, "main"), head.Hash())
	if err := repo.Repo.Storer.SetReference(ref); err != nil {
		t.Fatal(err)
	}
	if err := repo.CheckoutMain(); err != nil {
		t.Fatal(err)
	}
	err = upgrade(context.Background(), zap.NewNop().Sugar(), &bytes.Buffer{}, upgradeOptions{dir: dir, dryRun: true})
	if !errors.Is(err, git.ErrBehind) || !strings.Contains(err.Error(), "pivot pull") {
		t.Errorf("behind the forge: %v", err)
	}
}

func TestUpgradeRefusesExistingBranchFirst(t *testing.T) {
	dir := upgradeRepo(t)
	repo, err := git.OpenRepo(context.Background(), zap.NewNop().Sugar(), dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := repo.NewBranch("taken"); err != nil {
		t.Fatal(err)
	}
	if err := repo.CheckoutMain(); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	// Not a dry run, and no cluster: it must fail on the branch before it
	// pulls a chart or asks the cluster anything.
	err = upgrade(context.Background(), zap.NewNop().Sugar(), &out, upgradeOptions{dir: dir, branch: "taken"})
	if !errors.Is(err, git.ErrBranchExists) {
		t.Errorf("existing branch: %v", err)
	}
	if out.Len() != 0 {
		t.Errorf("reported before refusing:\n%s", out.String())
	}
}

func TestUpgradeVendoredRepo(t *testing.T) {
	dir := upgradeRepo(t)
	repo, err := git.OpenRepo(context.Background(), zap.NewNop().Sugar(), dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := repo.Commit("old layout", map[string][]byte{git.InitFile: []byte("---\nkind: AppProject\n")}); err != nil {
		t.Fatal(err)
	}
	err = upgrade(context.Background(), zap.NewNop().Sugar(), &bytes.Buffer{}, upgradeOptions{dir: dir, dryRun: true})
	if err == nil || !strings.Contains(err.Error(), "Repos with vendored manifests") {
		t.Errorf("vendored repo: %v", err)
	}
}

func TestCommitUpgrades(t *testing.T) {
	dir := upgradeRepo(t)
	log := zap.NewNop().Sugar()
	repo, err := git.OpenRepo(context.Background(), log, dir)
	if err != nil {
		t.Fatal(err)
	}
	initYAML, err := repo.ReadFile(git.InitFile)
	if err != nil {
		t.Fatal(err)
	}
	els, err := git.ChartElements(initYAML, kubernetes.ChartsAppSet)
	if err != nil {
		t.Fatal(err)
	}
	const next = "sha256:00000000000000000000000000000000000000000000000000000000000000aa"
	plan := []*plannedUpgrade{{
		component: chart.ArgoCD,
		release:   chart.Releases[chart.ArgoCD],
		from:      els[0],
		chart:     &chart.Chart{Name: chart.ArgoCD, Version: "2.0.0"},
		digest:    next,
		tag:       "v3.7.0",
		allow:     git.Allowed{Kinds: []git.GroupKind{{Group: "scheduling.k8s.io", Kind: "PriorityClass"}}},
	}}
	if err := commitUpgrades(repo, "pivot-upgrade", plan, nil, nil, false); err != nil {
		t.Fatal(err)
	}
	// It leaves main checked out, as it found it.
	head, err := repo.Repo.Head()
	if err != nil || head.Name().Short() != "main" {
		t.Fatalf("HEAD %v %v, want main", head, err)
	}
	branch, err := repo.Repo.Reference(plumbing.NewBranchReferenceName("pivot-upgrade"), true)
	if err != nil {
		t.Fatal(err)
	}
	c, err := repo.Repo.CommitObject(branch.Hash())
	if err != nil {
		t.Fatal(err)
	}
	fileAt := func(name string) []byte {
		t.Helper()
		f, err := c.File(name)
		if err != nil {
			t.Fatal(err)
		}
		content, err := f.Contents()
		if err != nil {
			t.Fatal(err)
		}
		return []byte(content)
	}
	after := fileAt(git.InitFile)
	if got, _ := git.ChartElements(after, kubernetes.ChartsAppSet); got[0].Digest != next {
		t.Errorf("digest %s, want %s", got[0].Digest, next)
	}
	if !strings.Contains(string(after), "kind: PriorityClass") {
		t.Error("the AppProject doesn't allow PriorityClass")
	}
	if v, _ := git.ReadmeVersion(fileAt("README.md"), componentRepos[chart.ArgoCD]); v != "v3.7.0" {
		t.Errorf("README says %s", v)
	}
	if !strings.HasPrefix(c.Message, "Upgrade argo-cd to v3.7.0\n") || !strings.Contains(c.Message, next) ||
		!strings.Contains(c.Message, "PriorityClass") {
		t.Errorf("commit message:\n%s", c.Message)
	}
	if err := repo.Clean(); err != nil {
		t.Errorf("left changes behind: %v", err)
	}
	err = commitUpgrades(repo, "pivot-upgrade", plan, nil, nil, false)
	if err == nil || !strings.Contains(err.Error(), "already exists") {
		t.Errorf("existing branch: %v", err)
	}
}

func TestDrifted(t *testing.T) {
	r := chart.Releases[chart.CertManager]
	base, err := r.Values()
	if err != nil {
		t.Fatal(err)
	}
	if drifted(r, base) {
		t.Error("pivot's own values drifted")
	}
	if !drifted(r, append(append([]byte{}, base...), "extra: 1\n"...)) {
		t.Error("edited values didn't drift")
	}
	argo := chart.Releases[chart.ArgoCD]
	withSettings, err := argo.ValuesWith(map[string]interface{}{
		"configs": map[string]interface{}{"cm": map[string]interface{}{"oidc.config": "x"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if drifted(argo, withSettings) {
		t.Error("Argo CD's values with pivot's settings drifted")
	}
	moved := argo
	moved.Namespace = "elsewhere"
	if drifted(moved, withSettings) {
		t.Error("Argo CD's values with pivot's settings drifted in another namespace")
	}
	// The settings pivot run generates for a cluster, then with a key of
	// the user's among them, which ValuesWith writes back just the same.
	full, err := kubernetes.ArgoSettings{
		ArgoHost: testArgoHost, GiteaHost: "git.example.com", InClusterHost: "gitea.pivot.svc",
		CA: []byte("ca"), Keys: []kubernetes.GPGKey{{ID: "0A0632B0EAA0EA16", Public: []byte("key")}},
		Agents: true,
	}.Values()
	if err != nil {
		t.Fatal(err)
	}
	generated, err := argo.ValuesWith(full)
	if err != nil {
		t.Fatal(err)
	}
	if drifted(argo, generated) {
		t.Error("Argo CD's values with every setting pivot generates drifted")
	}
	// Each --notify service's notifications, whose service is named for
	// it.
	for _, n := range []*kubernetes.Notify{
		{Service: kubernetes.NotifyWebhook, Credentials: map[string]string{"WEBHOOK_URL": "https://h"}},
		{Service: kubernetes.NotifySlack, To: testChannel, Credentials: map[string]string{"SLACK_TOKEN": "t"}},
		{Service: kubernetes.NotifyEmail, To: "ops@example.com", Credentials: map[string]string{
			"EMAIL_HOST": "smtp.example.com", "EMAIL_PORT": "25", "EMAIL_FROM": "a@example.com"}},
	} {
		v, err := kubernetes.ArgoSettings{ArgoHost: testArgoHost, Notify: n}.Values()
		if err != nil {
			t.Fatal(err)
		}
		notified, err := argo.ValuesWith(v)
		if err != nil {
			t.Fatal(err)
		}
		if drifted(argo, notified) {
			t.Errorf("Argo CD's values with --notify %s drifted", n.Service)
		}
	}
	// Each --profile's settings, with and without --notify.
	for _, p := range kubernetes.Profiles {
		for _, n := range []*kubernetes.Notify{nil, {Service: kubernetes.NotifyWebhook,
			Credentials: map[string]string{"WEBHOOK_URL": "https://h"}}} {
			v, err := kubernetes.ArgoSettings{ArgoHost: testArgoHost, Notify: n, Profile: p}.Values()
			if err != nil {
				t.Fatal(err)
			}
			sized, err := argo.ValuesWith(v)
			if err != nil {
				t.Fatal(err)
			}
			if drifted(argo, sized) {
				t.Errorf("Argo CD's values with --profile %s (notify %v) drifted", p, n != nil)
			}
		}
	}
	full["configs"].(map[string]interface{})["params"] = map[string]interface{}{"server.insecure": true}
	nested, err := argo.ValuesWith(full)
	if err != nil {
		t.Fatal(err)
	}
	if !drifted(argo, nested) {
		t.Error("a key pivot doesn't generate, among its settings, didn't drift")
	}
	for name, tail := range map[string]string{
		"a key pivot doesn't generate": "controller:\n  replicas: 3\n",
		"a generated key, edited":      "configs:\n  cm: \"y\"\n",
		"a comment":                    "# mine\n",
	} {
		if !drifted(argo, append(append([]byte{}, withSettings...), tail...)) {
			t.Errorf("%s after pivot's settings didn't drift", name)
		}
	}
}

func TestDescribeAllow(t *testing.T) {
	got := describeAllow(git.Allowed{
		Kinds:      []git.GroupKind{{Kind: "PersistentVolume"}, {Group: "scheduling.k8s.io", Kind: "PriorityClass"}},
		Namespaces: []string{"extra"},
	})
	if want := "; the pivot AppProject now allows PersistentVolume, PriorityClass.scheduling.k8s.io, extra"; got != want {
		t.Errorf("got %q, want %q", got, want)
	}
}

// TestUpgradeElementNamespace checks that a chart is rendered and sized up
// for the namespace its charts ApplicationSet element installs it in, which
// is Argo CD's destination, not the one pivot would pick.
func TestUpgradeElementNamespace(t *testing.T) {
	dir := upgradeRepo(t)
	stubbed := pullPinned
	pullPinned = func(ctx context.Context, src chart.Source, p chart.Pin) (*chart.Chart, error) {
		if src.Chart == chart.ArgoCD {
			return chartWith(t, chart.ArgoCD, "2.0.0", map[string]string{
				"templates/cm.yaml": "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: x\n" +
					"  namespace: '{{ .Release.Namespace }}'\n",
			}), nil
		}
		return stubbed(ctx, src, p)
	}
	repo, err := git.OpenRepo(context.Background(), zap.NewNop().Sugar(), dir)
	if err != nil {
		t.Fatal(err)
	}
	initYAML, err := repo.ReadFile(git.InitFile)
	if err != nil {
		t.Fatal(err)
	}
	moved := bytes.Replace(initYAML, []byte("        namespace: argocd\n        path: argocd\n"),
		[]byte("        namespace: argo-alt\n        path: argocd\n"), 1)
	if bytes.Equal(moved, initYAML) {
		t.Fatal("no argocd element to move")
	}
	if err := repo.Commit("Argo CD in another namespace", map[string][]byte{git.InitFile: moved}); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	err = upgrade(context.Background(), zap.NewNop().Sugar(), &out, upgradeOptions{dir: dir, dryRun: true})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "the pivot AppProject now allows argo-alt") {
		t.Errorf("element namespace:\n%s", out.String())
	}
}

// A digest pivot upgrade can't edit is found while planning, before any
// chart is pushed, so a dry run reports it too.
func TestUpgradeUneditableDigest(t *testing.T) {
	dir := upgradeRepo(t)
	log := zap.NewNop().Sugar()
	repo, err := git.OpenRepo(context.Background(), log, dir)
	if err != nil {
		t.Fatal(err)
	}
	initYAML, err := repo.ReadFile(git.InitFile)
	if err != nil {
		t.Fatal(err)
	}
	els, err := git.ChartElements(initYAML, kubernetes.ChartsAppSet)
	if err != nil {
		t.Fatal(err)
	}
	var argo string
	for _, e := range els {
		if e.Path == chart.Releases[chart.ArgoCD].Name {
			argo = e.Digest
		}
	}
	// The same digest twice: SetDigest won't guess which to replace.
	twice := strings.Replace(string(initYAML), "  clusterResourceWhitelist:\n",
		"  digest: "+argo+"\n  clusterResourceWhitelist:\n", 1)
	if err := repo.Commit("hand edit", map[string][]byte{git.InitFile: []byte(twice)}); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	err = upgrade(context.Background(), log, &out, upgradeOptions{
		dir: dir, branch: "pivot-upgrade", dryRun: true, namespace: "pivot",
	})
	if err == nil || !strings.Contains(err.Error(), "argo-cd: ") || !strings.Contains(err.Error(), "2 times") {
		t.Errorf("err %v, want the digest found twice", err)
	}
}

// A commit that fails deletes the branch, so a run that fixes the cause
// can make it again, and leaves main checked out.
func TestCommitUpgradesFailureDeletesBranch(t *testing.T) {
	dir := upgradeRepo(t)
	repo, err := git.OpenRepo(context.Background(), zap.NewNop().Sugar(), dir)
	if err != nil {
		t.Fatal(err)
	}
	plan := []*plannedUpgrade{{
		component: chart.ArgoCD,
		release:   chart.Releases[chart.ArgoCD],
		from:      git.ChartElement{Digest: "sha256:not-in-the-file"},
		chart:     &chart.Chart{Name: chart.ArgoCD, Version: "2.0.0"},
		digest:    "sha256:00",
		tag:       "v3.7.0",
	}}
	if err := commitUpgrades(repo, "pivot-upgrade", plan, nil, nil, false); err == nil {
		t.Fatal("want an error for a digest that isn't there")
	}
	if head, _ := repo.Repo.Head(); head.Name().Short() != "main" {
		t.Errorf("HEAD %s, want main", head.Name())
	}
	if err := repo.CanBranch("pivot-upgrade"); err != nil {
		t.Errorf("the branch is still there: %v", err)
	}
	if err := repo.Clean(); err != nil {
		t.Errorf("left changes behind: %v", err)
	}
}

// pivot upgrade records its release in the README only when it upgrades
// everything, is a release, and is newer than the release listed.
func TestRecordPivot(t *testing.T) {
	saved := Version
	t.Cleanup(func() { Version = saved })
	const next = "v0.9.0"
	readme := func(pivot string) []byte {
		return []byte("# Pivot GitOps\n\nBootstrapped by pivot with:\n\n" +
			git.Versions{ArgoCD: "v3.6.4", Pivot: pivot}.Markdown())
	}
	for _, c := range []struct {
		version, listed string
		named           []string
		want            bool
	}{
		{next, "v0.8.0", nil, true},
		{next, "", nil, true},
		{next, next, nil, false},
		{next, "v0.10.0", nil, false},
		{next, "v0.8.0", []string{chart.ArgoCD}, false},
		{"3a3753a", "v0.8.0", nil, false},
	} {
		Version = c.version
		if got := recordPivot(io.Discard, readme(c.listed), upgradeOptions{components: c.named}); got != c.want {
			t.Errorf("pivot %s, README %q, named %v: record %v, want %v", c.version, c.listed, c.named, got, c.want)
		}
	}
}
