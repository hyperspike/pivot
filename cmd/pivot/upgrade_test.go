package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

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
// pull returns, so only Argo CD has an upgrade. It returns the repo's
// directory.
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
		"argo-cd: v3.6.4 → v3.6.4 (chart 2.0.0); " +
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

func TestUpgradeRefusesExistingBranchFirst(t *testing.T) {
	dir := upgradeRepo(t)
	repo, err := git.OpenRepo(context.Background(), zap.NewNop().Sugar(), dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := repo.NewBranch("taken"); err != nil {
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
	if err := commitUpgrades(repo, "pivot-upgrade", plan); err != nil {
		t.Fatal(err)
	}
	after, err := repo.ReadFile(git.InitFile)
	if err != nil {
		t.Fatal(err)
	}
	if got, _ := git.ChartElements(after, kubernetes.ChartsAppSet); got[0].Digest != next {
		t.Errorf("digest %s, want %s", got[0].Digest, next)
	}
	if !strings.Contains(string(after), "kind: PriorityClass") {
		t.Error("the AppProject doesn't allow PriorityClass")
	}
	readme, _ := repo.ReadFile("README.md")
	if v, _ := git.ReadmeVersion(readme, componentRepos[chart.ArgoCD]); v != "v3.7.0" {
		t.Errorf("README says %s", v)
	}
	head, err := repo.Repo.Head()
	if err != nil || head.Name().Short() != "pivot-upgrade" {
		t.Fatalf("HEAD %v %v", head, err)
	}
	c, err := repo.Repo.CommitObject(head.Hash())
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(c.Message, "Upgrade argo-cd to v3.7.0\n") || !strings.Contains(c.Message, next) ||
		!strings.Contains(c.Message, "PriorityClass") {
		t.Errorf("commit message:\n%s", c.Message)
	}
	if err := repo.Clean(); err != nil {
		t.Errorf("left changes behind: %v", err)
	}
	if err := commitUpgrades(repo, "pivot-upgrade", plan); err == nil || !strings.Contains(err.Error(), "already exists") {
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
	withSettings, err := argo.ValuesWith(map[string]interface{}{"configs": map[string]interface{}{"cm": "x"}})
	if err != nil {
		t.Fatal(err)
	}
	if drifted(argo, withSettings) {
		t.Error("Argo CD's values with pivot's settings drifted")
	}
}
