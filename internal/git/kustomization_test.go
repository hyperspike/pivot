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

// certManagerManifest is the part of cert-manager's release manifest that
// sets up leader election.
const certManagerManifest = `
apiVersion: rbac.authorization.k8s.io/v1
kind: Role
metadata:
  name: cert-manager:leaderelection
  namespace: kube-system
---
apiVersion: apps/v1
kind: Deployment
metadata:
  name: cert-manager
  namespace: cert-manager
spec:
  template:
    spec:
      containers:
      - name: cert-manager-controller
        args: [--v=2, --leader-election-namespace=kube-system, --max-concurrent-challenges=60]
---
apiVersion: apps/v1
kind: Deployment
metadata:
  name: cert-manager-cainjector
  namespace: cert-manager
spec:
  template:
    spec:
      containers:
      - name: cert-manager-cainjector
        args: [--v=2, --leader-election-namespace=kube-system]
---
apiVersion: apps/v1
kind: Deployment
metadata:
  name: cert-manager-webhook
  namespace: cert-manager
spec:
  template:
    spec:
      containers:
      - name: cert-manager-webhook
        args: [--v=2]
`

// TestCertManagerLeaderElection checks that cert-manager takes its leases
// in the namespace its Roles end up in.
func TestCertManagerLeaderElection(t *testing.T) {
	dir := t.TempDir()
	repo, err := git.PlainInit(dir, false)
	if err != nil {
		t.Fatal(err)
	}
	s := &Spool{Repo: repo, Path: dir, log: zap.NewNop().Sugar()}
	cm := filepath.Join(dir, certManagerDir)
	if err := os.MkdirAll(cm, 0750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cm, "cert-manager.yaml"), []byte(certManagerManifest), 0600); err != nil {
		t.Fatal(err)
	}
	if err := s.createKustomization(certManagerDir, "kustomization"); err != nil {
		t.Fatal(err)
	}
	if err := s.fixCertManagerLeaderElection(); err != nil {
		t.Fatal(err)
	}
	// pivot run adds the CA later, which rewrites the kustomization.
	ca := "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: ca\n"
	if err := s.AddToKustomization(certManagerDir, "pivot-ca.yaml", "resources", []byte(ca)); err != nil {
		t.Fatal(err)
	}
	m, err := krusty.MakeKustomizer(krusty.MakeDefaultOptions()).Run(filesys.MakeFsOnDisk(), cm)
	if err != nil {
		t.Fatal(err)
	}
	// The last --leader-election-namespace is the one that counts.
	want := map[string]string{"cert-manager": certManagerDir, "cert-manager-cainjector": certManagerDir, "cert-manager-webhook": ""}
	for _, r := range m.Resources() {
		if r.GetKind() == "Role" && r.GetNamespace() != certManagerDir {
			t.Errorf("Role %s is in %s", r.GetName(), r.GetNamespace())
		}
		if r.GetKind() != "Deployment" {
			continue
		}
		args, err := r.GetSlice("spec.template.spec.containers[0].args")
		if err != nil {
			t.Fatal(err)
		}
		got := ""
		for _, a := range args {
			if ns, ok := strings.CutPrefix(a.(string), "--leader-election-namespace="); ok {
				got = ns
			}
		}
		if got != want[r.GetName()] {
			t.Errorf("%s elects its leader in %q, want %q (args %v)", r.GetName(), got, want[r.GetName()], args)
		}
		delete(want, r.GetName())
	}
	if len(want) > 0 {
		t.Errorf("Deployments missing from the build: %v", want)
	}
}
