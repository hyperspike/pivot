package git

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/object"
	"go.uber.org/zap"
)

func TestResolveDefaults(t *testing.T) {
	got, err := Versions{CertManager: "v1.0.0"}.Resolve()
	if err != nil {
		t.Fatal(err)
	}
	want := DefaultVersions
	want.CertManager = "v1.0.0"
	// crucible is optional: left empty, it isn't installed.
	want.Crucible = ""
	want.ArgoCDAgent = ""
	want.ExternalDNS = ""
	want.VaultOperator = ""
	want.ExternalSecrets = ""
	want.Gatekeeper = ""
	want.ImageUpdater = ""
	want.RenovateOperator = ""
	if got != want {
		t.Errorf("Resolve() = %+v, want %+v", got, want)
	}
}

func TestResolveOptional(t *testing.T) {
	got, err := Versions{Crucible: "v0.2.0"}.Resolve()
	if err != nil {
		t.Fatal(err)
	}
	if got.Crucible != "v0.2.0" || got.ArgoCD != DefaultVersions.ArgoCD {
		t.Errorf("Resolve() = %+v", got)
	}
	if _, err := (Versions{Crucible: "../main"}).Resolve(); err == nil {
		t.Error("Resolve() with a bad crucible tag: want error")
	}
	without, err := Versions{}.Resolve()
	if err != nil {
		t.Fatal(err)
	}
	if md := without.Markdown(); strings.Contains(md, "crucible") {
		t.Errorf("Markdown() lists crucible, which isn't installed:\n%s", md)
	}
	if md := got.Markdown(); !strings.Contains(md, "[crucible](https://github.com/hyperspike/crucible) | [v0.2.0]") {
		t.Errorf("Markdown() missing the crucible row:\n%s", md)
	}
}

func TestResolveLatest(t *testing.T) {
	var auth []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth = append(auth, r.Header.Get("Authorization"))
		if r.URL.Path != "/repos/argoproj/argo-cd/releases/latest" {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write([]byte(`{"tag_name":"v9.9.9"}`))
	}))
	defer srv.Close()
	old := githubAPI
	githubAPI = srv.URL
	defer func() { githubAPI = old }()
	t.Setenv("GITHUB_TOKEN", "secret")

	got, err := Versions{ArgoCD: Latest}.Resolve()
	if err != nil {
		t.Fatal(err)
	}
	if got.ArgoCD != "v9.9.9" {
		t.Errorf("ArgoCD = %q, want v9.9.9", got.ArgoCD)
	}
	if !reflect.DeepEqual(auth, []string{"Bearer secret"}) {
		t.Errorf("Authorization headers = %q, want one Bearer secret", auth)
	}

	// A failed lookup (rate limit, 404, ...) is an error, not an empty tag.
	if _, err := (Versions{CertManager: Latest}).Resolve(); err == nil {
		t.Error("Resolve() with a 404 from GitHub: want error")
	}
}

func TestResolveRejectsBadTag(t *testing.T) {
	for _, tag := range []string{"../master", "..", ".", "v1?x", "v1#x", "%2F..", "v1 x", "-v1", "v1..2"} {
		if _, err := (Versions{ArgoCD: tag}).Resolve(); err == nil {
			t.Errorf("Resolve() with tag %q: want error", tag)
		}
	}
	for _, tag := range []string{"v3.6.4", "v1.0.0-rc.1", "v1.2.3+build", "2024.01_1"} {
		if _, err := (Versions{ArgoCD: tag}).Resolve(); err != nil {
			t.Errorf("Resolve() with tag %q: %v", tag, err)
		}
	}
}

func TestMarkdown(t *testing.T) {
	md := DefaultVersions.Markdown()
	if !strings.Contains(md, "[Argo CD](https://github.com/argoproj/argo-cd) | [v") {
		t.Errorf("Markdown() missing Argo CD row:\n%s", md)
	}
}

func TestUnpushed(t *testing.T) {
	dir := t.TempDir()
	repo, err := git.PlainInitWithOptions(dir, &git.PlainInitOptions{
		InitOptions: git.InitOptions{DefaultBranch: plumbing.Main},
	})
	if err != nil {
		t.Fatal(err)
	}
	s := &Spool{Repo: repo, Path: dir, log: zap.NewNop().Sugar()}
	w, err := repo.Worktree()
	if err != nil {
		t.Fatal(err)
	}
	commit := func(name string) plumbing.Hash {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(name), 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := w.Add(name); err != nil {
			t.Fatal(err)
		}
		h, err := w.Commit("add "+name+"\n\nbody", &git.CommitOptions{
			Author: &object.Signature{Name: "t", Email: "t@t", When: time.Now()},
		})
		if err != nil {
			t.Fatal(err)
		}
		return h
	}
	first := commit("a")

	// Never pushed: everything is unpushed.
	got, err := s.Unpushed("local")
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || !strings.HasSuffix(got[0], " add a") {
		t.Errorf("Unpushed() before any push = %q", got)
	}

	ref := plumbing.NewHashReference(plumbing.NewRemoteReferenceName("local", "main"), first)
	if err := repo.Storer.SetReference(ref); err != nil {
		t.Fatal(err)
	}
	commit("b")
	commit("c")
	got, err = s.Unpushed("local")
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || !strings.HasSuffix(got[0], " add c") || !strings.HasSuffix(got[1], " add b") {
		t.Errorf("Unpushed() = %q, want add c, add b", got)
	}
}

// The README lists pivot itself only when a release ran, in a row
// ReadmeVersion reads like a component's.
func TestMarkdownPivot(t *testing.T) {
	for version, want := range map[string]string{"v0.8.0": "v0.8.0", "v0.8.0-rc.1": "v0.8.0-rc.1", "3a3753a": "", "": ""} {
		md := Versions{ArgoCD: DefaultVersions.ArgoCD, Pivot: version}.Markdown()
		got, ok := ReadmeVersion([]byte(md), PivotRepo)
		if got != want || ok != (want != "") {
			t.Errorf("pivot %q: README lists %q (%v), want %q", version, got, ok, want)
		}
	}
}
