package git

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/go-git/go-git/v5"
	"go.uber.org/zap"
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
	cfg, err := os.ReadFile(filepath.Join(dir, ".git", "config"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(cfg), `[http "https://localhost:3000/"]`) || !strings.Contains(string(cfg), "sslCAInfo") {
		t.Errorf("config:\n%s", cfg)
	}
	if string(s.CABundle) != "PEM" {
		t.Error("CABundle not set")
	}
}
