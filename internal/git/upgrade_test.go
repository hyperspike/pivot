package git

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"go.uber.org/zap"
)

// testdata/init.yaml and README.md are from pivot run --dry-run.
func readTestdata(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

const argoDigest = "sha256:aac1f041ec9a3aedbc63fb12f7f7255e69fedb5dda6c851619e797e60aadd63b"

func TestChartElements(t *testing.T) {
	els, err := ChartElements(readTestdata(t, "init.yaml"), "charts")
	if err != nil {
		t.Fatal(err)
	}
	if len(els) != 5 {
		t.Fatalf("got %d elements, want 5: %+v", len(els), els)
	}
	argo := els[0]
	if argo.Path != "argocd" || argo.Namespace != "argocd" || argo.Digest != argoDigest ||
		argo.ChartURL != "oci://gitea.pivot.svc/infra/argo-cd" {
		t.Errorf("first element %+v", argo)
	}
	if _, err := ChartElements(readTestdata(t, "init.yaml"), "nope"); !errors.Is(err, ErrNoCharts) {
		t.Errorf("missing ApplicationSet: %v, want ErrNoCharts", err)
	}
}

func TestSetDigest(t *testing.T) {
	in := readTestdata(t, "init.yaml")
	const next = "sha256:0000000000000000000000000000000000000000000000000000000000000001"
	out, err := SetDigest(in, argoDigest, next)
	if err != nil {
		t.Fatal(err)
	}
	if want := strings.Replace(string(in), argoDigest, next, 1); string(out) != want {
		t.Error("SetDigest changed more than the digest")
	}
	els, err := ChartElements(out, "charts")
	if err != nil || els[0].Digest != next {
		t.Errorf("after SetDigest: %+v, %v", els, err)
	}
	if _, err := SetDigest(in, next, argoDigest); err == nil {
		t.Error("a digest that isn't there should be an error")
	}
	// A blank line after the digest stays: the match ends at the line's end.
	blank := []byte("- digest: " + argoDigest + "\n\n  path: x\n")
	if out, err := SetDigest(blank, argoDigest, next); err != nil || string(out) != "- digest: "+next+"\n\n  path: x\n" {
		t.Errorf("blank line after the digest: %q, %v", out, err)
	}
	twice := append(append([]byte{}, in...), []byte("        digest: "+argoDigest+"\n")...)
	if _, err := SetDigest(twice, argoDigest, next); err == nil {
		t.Error("a digest that's there twice should be an error")
	}
}

func TestAllowInProject(t *testing.T) {
	in := readTestdata(t, "init.yaml")
	same, added, err := AllowInProject(in, "pivot", Allowed{
		Kinds:      []GroupKind{{"rbac.authorization.k8s.io", "ClusterRole"}},
		Namespaces: []string{"argocd"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !added.Empty() || string(same) != string(in) {
		t.Errorf("allowing what's allowed changed the file, added %+v", added)
	}

	out, added, err := AllowInProject(in, "pivot", Allowed{
		Kinds:      []GroupKind{{"scheduling.k8s.io", "PriorityClass"}, {"", "Namespace"}},
		Namespaces: []string{"kube-system"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(added.Kinds) != 1 || added.Kinds[0].Kind != "PriorityClass" ||
		len(added.Namespaces) != 1 || added.Namespaces[0] != "kube-system" {
		t.Errorf("added %+v", added)
	}
	// Only lines added: the rest of the file reads as pivot run wrote it.
	inLines, outLines := strings.Split(string(in), "\n"), strings.Split(string(out), "\n")
	j := 0
	for _, l := range outLines {
		if j < len(inLines) && l == inLines[j] {
			j++
		}
	}
	if j != len(inLines) {
		t.Errorf("rewriting the AppProject changed line %d, %q:\n%s", j+1, inLines[j], out)
	}
	if extra := len(outLines) - len(inLines); extra != 4 {
		t.Errorf("added %d lines, want 4:\n%s", extra, out)
	}
	for _, want := range []string{"  - group: scheduling.k8s.io\n    kind: PriorityClass\n",
		"  - namespace: kube-system\n    server: https://kubernetes.default.svc\n"} {
		if !strings.Contains(string(out), want) {
			t.Errorf("output lacks %q", want)
		}
	}
	// A core kind gets a group of "", not null.
	core, _, err := AllowInProject(in, "pivot", Allowed{Kinds: []GroupKind{{"", "PersistentVolume"}}})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(core), "  - group: \"\"\n    kind: PersistentVolume\n") {
		t.Errorf("core kind:\n%s", core)
	}
	// A glob destination on the in-cluster server covers a namespace; one
	// on another cluster doesn't.
	globbed := strings.Replace(string(in), "  - namespace: argocd\n    server: https://kubernetes.default.svc\n",
		"  - namespace: argocd\n    server: https://kubernetes.default.svc\n"+
			"  - namespace: team-*\n    server: https://kubernetes.default.svc\n"+
			"  - namespace: remote-*\n    server: https://remote.example.com\n", 1)
	_, added, err = AllowInProject([]byte(globbed), "pivot", Allowed{Namespaces: []string{"team-a", "remote-a"}})
	if err != nil {
		t.Fatal(err)
	}
	if len(added.Namespaces) != 1 || added.Namespaces[0] != "remote-a" {
		t.Errorf("globs: added %+v, want only remote-a", added)
	}
	// Argo CD matches whitelisted groups and kinds as globs, so a kind a
	// glob entry covers isn't added again.
	globKinds := strings.Replace(string(in), "  clusterResourceWhitelist:\n",
		"  clusterResourceWhitelist:\n  - group: '*'\n    kind: PriorityClass\n  - group: '*.k8s.io'\n    kind: '*'\n", 1)
	_, added, err = AllowInProject([]byte(globKinds), "pivot", Allowed{Kinds: []GroupKind{
		{"scheduling.k8s.io", "PriorityClass"}, {"storage.k8s.io", "StorageClass"}, {"", "PersistentVolume"},
	}})
	if err != nil {
		t.Fatal(err)
	}
	if len(added.Kinds) != 1 || added.Kinds[0].Kind != "PersistentVolume" {
		t.Errorf("glob kinds: added %+v, want only PersistentVolume", added)
	}
	if _, _, err := AllowInProject(in, "other", Allowed{}); err == nil {
		t.Error("a missing AppProject should be an error")
	}
	// A comment before the first separator, and a document's own form,
	// such as a blank line before the next separator, are kept.
	headed := "# managed by pivot\n" + strings.ReplaceAll(string(in), "\n---", "\n\n---")
	out, _, err = AllowInProject([]byte(headed), "pivot", Allowed{Kinds: []GroupKind{{"", "PersistentVolume"}}})
	if err != nil {
		t.Fatal(err)
	}
	pv := "  - group: \"\"\n    kind: PersistentVolume\n"
	if !strings.HasPrefix(string(out), "# managed by pivot\n---\n") ||
		strings.Replace(string(out), pv, "", 1) != headed {
		t.Errorf("header comment or blank lines changed:\n%s", out)
	}
}

func TestSetReadmeVersion(t *testing.T) {
	in := readTestdata(t, readmeFile)
	out, ok := SetReadmeVersion(in, "argoproj/argo-cd", "v3.7.0")
	if !ok {
		t.Fatal("no Argo CD row")
	}
	want := "| [Argo CD](https://github.com/argoproj/argo-cd) | [v3.7.0](https://github.com/argoproj/argo-cd/releases/tag/v3.7.0) |"
	if !strings.Contains(string(out), want) || strings.Count(string(out), "v3.6.4") != 0 {
		t.Errorf("README:\n%s", out)
	}
	if strings.Replace(string(out), "v3.7.0", "v3.6.4", 2) != string(in) {
		t.Error("changed more than the Argo CD row")
	}
	if _, ok := SetReadmeVersion(in, "zalando/postgres-operator", "v1"); ok {
		t.Error("found a row that isn't there")
	}
}

func TestOpenRepoBranchCommit(t *testing.T) {
	dir := t.TempDir()
	log := zap.NewNop().Sugar()
	created, err := CreateRepo(context.Background(), log, dir, DefaultVersions)
	if err != nil {
		t.Fatal(err)
	}
	_ = created
	s, err := OpenRepo(context.Background(), log, dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Clean(); err != nil {
		t.Errorf("fresh repo: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, ".DS_Store"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := s.Clean(); err != nil {
		t.Errorf("an untracked file: %v", err)
	}
	if err := s.CanBranch("pivot-upgrade"); err != nil {
		t.Errorf("CanBranch, before: %v", err)
	}
	if err := s.CanBranch("bad..name"); err == nil {
		t.Error("CanBranch should refuse an invalid name")
	}
	if err := os.WriteFile(filepath.Join(dir, readmeFile), []byte("edited"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := s.Clean(); err == nil || !strings.Contains(err.Error(), readmeFile) {
		t.Errorf("edited README: %v", err)
	}
	if err := s.Commit("edit", map[string][]byte{readmeFile: []byte("edited"), "init/init.yaml": []byte("x")}); err != nil {
		t.Fatal(err)
	}
	if err := s.NewBranch("pivot-upgrade"); err != nil {
		t.Fatal(err)
	}
	if err := s.Commit("on the branch", map[string][]byte{"init/init.yaml": []byte("y")}); err != nil {
		t.Fatal(err)
	}
	head, err := s.Repo.Head()
	if err != nil || head.Name().Short() != "pivot-upgrade" {
		t.Errorf("HEAD %v, %v", head, err)
	}
	if b, err := s.ReadFile("init/init.yaml"); err != nil || string(b) != "y" {
		t.Errorf("ReadFile: %q, %v", b, err)
	}
	if err := s.NewBranch("pivot-upgrade"); !errors.Is(err, ErrBranchExists) {
		t.Errorf("existing branch: %v", err)
	}
	if err := s.CanBranch("pivot-upgrade"); !errors.Is(err, ErrBranchExists) {
		t.Errorf("CanBranch, existing branch: %v", err)
	}
	if _, err := s.ReadFile("../escape"); err == nil {
		t.Error("ReadFile outside the repo should fail")
	}
}

// A repo opened as "." reads and writes its files, and still refuses a
// path outside it.
func TestInRepo(t *testing.T) {
	const root = "infra"
	for _, c := range []struct {
		root, f string
		want    bool
	}{
		{".", readmeFile, true},
		{".", "init/init.yaml", true},
		{".", "../escape", false},
		{".", ".", false},
		{root, root + "/README.md", true},
		{root + "/", root + "/README.md", true},
		{root, root, false},
		{root, root + "2/README.md", false},
		{root, "../README.md", false},
		{"/tmp/infra", "/tmp/infra/a", true},
		{"/tmp/infra", "/tmp/other/a", false},
	} {
		if got := inRepo(c.root, c.f); got != c.want {
			t.Errorf("inRepo(%q, %q) = %v, want %v", c.root, c.f, got, c.want)
		}
	}
}

// CheckoutMain discards what pivot upgrade wrote to tracked files, staged
// or not, but keeps untracked ones, which Clean lets through.
func TestCheckoutMainKeepsUntracked(t *testing.T) {
	dir := t.TempDir()
	log := zap.NewNop().Sugar()
	if _, err := CreateRepo(context.Background(), log, dir, DefaultVersions); err != nil {
		t.Fatal(err)
	}
	s, err := OpenRepo(context.Background(), log, dir)
	if err != nil {
		t.Fatal(err)
	}
	notes := filepath.Join(dir, "notes.txt")
	if err := os.WriteFile(notes, []byte("keep me"), 0o600); err != nil {
		t.Fatal(err)
	}
	readme, err := s.ReadFile(readmeFile)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.NewBranch("pivot-upgrade"); err != nil {
		t.Fatal(err)
	}
	if err := s.Commit("on the branch", map[string][]byte{InitFile: []byte("y")}); err != nil {
		t.Fatal(err)
	}
	// A commit that failed partway: one file staged, one only written.
	w, err := s.Repo.Worktree()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, InitFile), []byte("z"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := w.Add(InitFile); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, readmeFile), []byte("half done"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := s.CheckoutMain(); err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(notes); err != nil || string(b) != "keep me" {
		t.Errorf("untracked file: %q, %v", b, err)
	}
	if b, err := s.ReadFile(readmeFile); err != nil || string(b) != string(readme) {
		t.Errorf("README.md not restored: %q, %v", b, err)
	}
	if _, err := s.ReadFile(InitFile); !os.IsNotExist(err) {
		t.Errorf("%s, which main doesn't have, is still there: %v", InitFile, err)
	}
	if head, err := s.Repo.Head(); err != nil || head.Name().Short() != "main" {
		t.Errorf("HEAD %v, %v", head, err)
	}
	if err := s.Clean(); err != nil {
		t.Errorf("after CheckoutMain: %v", err)
	}
}

func TestSetImage(t *testing.T) {
	const old, next = "codeberg.org/forgejo/forgejo:11.0.1", "codeberg.org/forgejo/forgejo:17.0.3"
	for in, want := range map[string]string{
		"spec:\n  image: " + old + "\n  tls: true\n":          "spec:\n  image: " + next + "\n  tls: true\n",
		"spec:\n  image: \"" + old + "\"\n":                   "spec:\n  image: \"" + next + "\"\n",
		"spec:\n  image: '" + old + "' # pinned\n":            "spec:\n  image: '" + next + "' # pinned\n",
		"spec:\n  image: " + old + "\n  other: " + old + "\n": "spec:\n  image: " + next + "\n  other: " + old + "\n",
	} {
		got, err := SetImage([]byte(in), "forgejo/forgejo.yaml", old, next)
		if err != nil || string(got) != want {
			t.Errorf("SetImage(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
	for _, in := range []string{
		"spec:\n  tls: true\n",
		"spec:\n  image: " + old + "-rootless\n",
		"spec:\n  image: " + old + "\n---\nspec:\n  image: " + old + "\n",
	} {
		if _, err := SetImage([]byte(in), "forgejo/forgejo.yaml", old, next); err == nil ||
			!strings.Contains(err.Error(), "forgejo/forgejo.yaml") {
			t.Errorf("SetImage(%q): %v, want an error naming the file", in, err)
		}
	}
}

func TestMoveWebhookHost(t *testing.T) {
	const legacy, host = "external,argocd-server.argocd.svc", "argocd-server.argocd.svc"
	const head = "# the forge\n---\napiVersion: hyperspike.io/v1\nkind: Forge\nmetadata:\n  name: gitea\nspec:\n"
	const user = "---\napiVersion: hyperspike.io/v1\nkind: User\nmetadata:\n  name: pivot\n"
	for name, tc := range map[string]struct {
		spec, want string
		move       WebhookMove
	}{
		"pivot's section": {
			spec: "  config:\n  - section: repository.signing\n    settings:\n      MERGES: always\n" +
				"  - section: webhook\n    settings:\n      ALLOWED_HOST_LIST: " + legacy + "\n  tls: true\n",
			want: "  config:\n  - section: repository.signing\n    settings:\n      MERGES: always\n  tls: true\n" +
				"  webhookHosts:\n  - " + host + "\n",
			move: WebhookMove{Changed: true, Removed: true},
		},
		"the only section": {
			spec: "  config:\n  - section: webhook\n    settings:\n      ALLOWED_HOST_LIST: " + legacy + "\n  tls: true\n",
			want: "  tls: true\n  webhookHosts:\n  - " + host + "\n",
			move: WebhookMove{Changed: true, Removed: true},
		},
		"other webhook settings": {
			spec: "  config:\n  - section: webhook\n    settings:\n      ALLOWED_HOST_LIST: " + legacy +
				"\n      DELIVER_TIMEOUT: \"10\"\n",
			want: "  config:\n  - section: webhook\n    settings:\n      DELIVER_TIMEOUT: \"10\"\n" +
				"  webhookHosts:\n  - " + host + "\n",
			move: WebhookMove{Changed: true, Removed: true},
		},
		"edited": {
			spec: "  config:\n  - section: webhook\n    settings:\n      ALLOWED_HOST_LIST: " + legacy + ",hooks.internal\n",
			want: "  config:\n  - section: webhook\n    settings:\n      ALLOWED_HOST_LIST: " + legacy + ",hooks.internal\n" +
				"  webhookHosts:\n  - " + host + "\n",
			move: WebhookMove{Changed: true, Kept: legacy + ",hooks.internal"},
		},
		"other hosts": {
			spec: "  webhookHosts:\n  - hooks.internal\n",
			want: "  webhookHosts:\n  - hooks.internal\n  - " + host + "\n",
			move: WebhookMove{Changed: true},
		},
		"up to date": {
			spec: "  tls: true\n  webhookHosts:\n  - " + host + "\n",
			want: "  tls: true\n  webhookHosts:\n  - " + host + "\n",
		},
	} {
		t.Run(name, func(t *testing.T) {
			out, move, err := MoveWebhookHost([]byte(head+tc.spec+user), "gitea/gitea.yaml", legacy, host)
			if err != nil {
				t.Fatal(err)
			}
			if move != tc.move {
				t.Errorf("move = %+v, want %+v", move, tc.move)
			}
			if string(out) != head+tc.want+user {
				t.Errorf("got\n%s\nwant\n%s", out, head+tc.want+user)
			}
			again, move, err := MoveWebhookHost(out, "gitea/gitea.yaml", legacy, host)
			if err != nil || move.Changed || !bytes.Equal(again, out) {
				t.Errorf("a second run changed it: %+v, %v", move, err)
			}
		})
	}
	if _, _, err := MoveWebhookHost([]byte(user), "gitea/gitea.yaml", legacy, host); err == nil {
		t.Error("no error for a file without a Forge")
	}
}

// pivot upgrade records its release in the README, in the row pivot run
// writes, adding it to a README from before pivot listed itself.
func TestSetPivotRelease(t *testing.T) {
	const argo = "v3.6.4"
	old := []byte("# Pivot GitOps\n\nBootstrapped by pivot with:\n\n" + Versions{ArgoCD: argo}.Markdown())
	withRow := []byte("# Pivot GitOps\n\nBootstrapped by pivot with:\n\n" + Versions{ArgoCD: argo, Pivot: "v0.8.0"}.Markdown())
	for name, readme := range map[string][]byte{"no row": old, "row": withRow} {
		out, ok := SetPivotRelease(readme, "v0.9.0")
		if !ok {
			t.Fatalf("%s: no table", name)
		}
		if v, _ := ReadmeVersion(out, PivotRepo); v != "v0.9.0" {
			t.Errorf("%s: pivot is %q", name, v)
		}
		if v, _ := ReadmeVersion(out, "argoproj/argo-cd"); v != argo {
			t.Errorf("%s: Argo CD is %q", name, v)
		}
		if n := bytes.Count(out, []byte("hyperspike/pivot)")); n != 1 {
			t.Errorf("%s: %d pivot rows", name, n)
		}
	}
	if _, ok := SetPivotRelease([]byte("# hand-written\n"), "v0.9.0"); ok {
		t.Error("added a row to a README with no version table")
	}
}
