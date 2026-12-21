package git

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/go-git/go-git/v5"
	"go.uber.org/zap"
	"sigs.k8s.io/kustomize/api/krusty"
	"sigs.k8s.io/kustomize/kyaml/filesys"
)

func TestAddToKustomization(t *testing.T) {
	dir := t.TempDir()
	repo, err := git.PlainInit(dir, false)
	if err != nil {
		t.Fatal(err)
	}
	s := &Spool{Repo: repo, Path: dir, log: zap.NewNop().Sugar()}
	if err := os.MkdirAll(filepath.Join(dir, "argocd"), 0750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "argocd", "install.yaml"), []byte("{}"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := s.createKustomization("argocd", "kustomization"); err != nil {
		t.Fatal(err)
	}
	if err := s.AddToKustomization("argocd", "tls.yaml", "patches", []byte("a: b\n")); err != nil {
		t.Fatal(err)
	}
	if err := s.AddToKustomization("argocd", "extra.yaml", "resources", []byte("c: d\n")); err != nil {
		t.Fatal(err)
	}
	// Adding again must not duplicate entries.
	if err := s.AddToKustomization("argocd", "extra.yaml", "resources", []byte("c: d\n")); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(filepath.Join(dir, "argocd", "kustomization.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	got := string(b)
	for _, want := range []string{"namespace: argocd", "- install.yaml", "- extra.yaml", "- path: tls.yaml"} {
		if !strings.Contains(got, want) {
			t.Errorf("kustomization missing %q:\n%s", want, got)
		}
	}
	if strings.Count(got, "extra.yaml") != 1 {
		t.Errorf("extra.yaml listed more than once:\n%s", got)
	}
	if err := s.AddToKustomization("argocd", "../../escape.yaml", "resources", nil); err == nil {
		t.Error("expected path outside the repo to be rejected")
	}
}

// TestAddComponent checks a component's directory: the values, and a
// kustomization that builds its namespace and what pivot adds later.
func TestAddComponent(t *testing.T) {
	dir := t.TempDir()
	repo, err := git.PlainInit(dir, false)
	if err != nil {
		t.Fatal(err)
	}
	s := &Spool{Repo: repo, Path: dir, log: zap.NewNop().Sugar()}
	if err := s.AddComponent("cloudnative-pg", "cnpg-system", []byte("a: 1\n")); err != nil {
		t.Fatal(err)
	}
	ca := "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: ca\n"
	if err := s.AddToKustomization("cloudnative-pg", "ca.yaml", "resources", []byte(ca)); err != nil {
		t.Fatal(err)
	}
	m, err := krusty.MakeKustomizer(krusty.MakeDefaultOptions()).Run(filesys.MakeFsOnDisk(), filepath.Join(dir, "cloudnative-pg"))
	if err != nil {
		t.Fatal(err)
	}
	got := make([]string, 0, len(m.Resources()))
	for _, r := range m.Resources() {
		got = append(got, r.GetKind()+"/"+r.GetNamespace()+"/"+r.GetName())
	}
	// Not values.yaml: it's for the chart, not the kustomization.
	if want := "Namespace//cnpg-system,ConfigMap/cnpg-system/ca"; strings.Join(got, ",") != want {
		t.Errorf("built %v, want %s", got, want)
	}

	head := func() string {
		ref, err := repo.Head()
		if err != nil {
			t.Fatal(err)
		}
		return ref.Hash().String()
	}
	before := head()
	if err := s.WriteValues("cloudnative-pg", []byte("a: 1\n")); err != nil {
		t.Fatal(err)
	}
	if head() != before {
		t.Error("writing the same values made a commit")
	}
	if err := s.WriteValues("cloudnative-pg", []byte("a: 2\n")); err != nil {
		t.Fatal(err)
	}
	if head() == before {
		t.Error("new values weren't committed")
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "cloudnative-pg", ValuesFile)); string(b) != "a: 2\n" {
		t.Errorf("values.yaml = %q", b)
	}
	if err := s.AddComponent("../escape", "x", nil); err == nil {
		t.Error("expected a directory outside the repo to be rejected")
	}
}

func TestTrustCA(t *testing.T) {
	dir := t.TempDir()
	repo, err := git.PlainInit(dir, false)
	if err != nil {
		t.Fatal(err)
	}
	s := &Spool{Repo: repo, Path: dir, log: zap.NewNop().Sugar()}
	if err := s.TrustCA("https://localhost:3000/", []byte("PEM")); err != nil {
		t.Fatal(err)
	}
	if err := s.TrustCA("https://git.example.com/", []byte("PEM")); err != nil {
		t.Fatal(err)
	}
	cfg, err := os.ReadFile(filepath.Join(dir, ".git", "config"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(cfg), `[http "https://localhost:3000/"]`) || !strings.Contains(string(cfg), "sslCAInfo") {
		t.Errorf("config:\n%s", cfg)
	}
	if !strings.Contains(string(cfg), `[http "https://git.example.com/"]`) {
		t.Errorf("both remotes should trust the CA, config:\n%s", cfg)
	}
	if string(s.CABundle) != "PEM" {
		t.Error("CABundle not set")
	}
}
