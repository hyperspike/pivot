package main

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	gogit "github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing"

	"hyperspike.io/pivot/internal/kubernetes"
)

func TestConfirm(t *testing.T) {
	var out bytes.Buffer
	if err := confirm(strings.NewReader("kind-pivot\n"), &out, "kind-pivot"); err != nil {
		t.Errorf("the context's name: %v", err)
	}
	if !strings.Contains(out.String(), "kind-pivot") {
		t.Errorf("prompt %q doesn't name the context", out.String())
	}
	for _, in := range []string{"y\n", "yes\n", "", "kind-other\n"} {
		if err := confirm(strings.NewReader(in), &out, "kind-pivot"); !errors.Is(err, errDeclined) {
			t.Errorf("%q: %v, want errDeclined", in, err)
		}
	}
	// A file that isn't a terminal can't be asked.
	f, err := os.Open(os.DevNull)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = f.Close() })
	if err := confirm(f, &out, "kind-pivot"); err == nil || !strings.Contains(err.Error(), "--yes") {
		t.Errorf("not a terminal: %v, want one suggesting --yes", err)
	}
}

func TestRepoState(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "infra")
	if r := repoState(dir); r.exists || r.unpushed != "" {
		t.Errorf("no repo: %+v", r)
	}
	repo, err := gogit.PlainInitWithOptions(dir, &gogit.PlainInitOptions{
		InitOptions: gogit.InitOptions{DefaultBranch: plumbing.Main},
	})
	if err != nil {
		t.Fatal(err)
	}
	first := commit(t, repo, dir, "first")
	if r := repoState(dir); !r.exists || !strings.Contains(r.unpushed, "never been pushed") {
		t.Errorf("never pushed: %+v", r)
	}
	ref := plumbing.NewHashReference(plumbing.NewRemoteReferenceName("local", "main"), first)
	if err := repo.Storer.SetReference(ref); err != nil {
		t.Fatal(err)
	}
	if r := repoState(dir); !r.exists || r.unpushed != "" {
		t.Errorf("all pushed: %+v", r)
	}
	commit(t, repo, dir, "second")
	if r := repoState(dir); !strings.Contains(r.unpushed, "1 commit(s) Gitea doesn't") {
		t.Errorf("one unpushed: %+v", r)
	}
}

func TestPrintPlan(t *testing.T) {
	plan := &kubernetes.Teardown{
		UserApps: []string{"myapp"},
		Kept:     []string{"crucible"},
		Stages: []kubernetes.Stage{
			{Name: "Gitea", Objects: []kubernetes.Object{
				{Group: "hyperspike.io", Kind: "Forge", Namespace: "pivot", Name: "gitea"},
			}},
			{Name: "cert-manager", Objects: []kubernetes.Object{{Kind: "Namespace", Name: "cert-manager"}}},
		},
		Retained: []string{"pv-1 (claim pivot/data)"},
		Skipped:  []string{"metrics.k8s.io/v1beta1"},
	}
	var out bytes.Buffer
	printPlan(&out, "kind-pivot", plan, repo{exists: true, unpushed: "infra/ has 2 commit(s) Gitea doesn't"})
	for _, want := range []string{
		`context "kind-pivot"`,
		"  myapp\n",
		"Left running, with everything of theirs:\n  crucible\n",
		"1. Gitea\n     Forge.hyperspike.io pivot/gitea\n",
		"2. cert-manager\n     Namespace cert-manager\n",
		"pv-1 (claim pivot/data)",
		"couldn't read metrics.k8s.io/v1beta1",
		"WARNING: infra/ has 2 commit(s) Gitea doesn't, and Gitea is about to go.",
	} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("plan doesn't contain %q:\n%s", want, out.String())
		}
	}
	out.Reset()
	printPlan(&out, "kind-pivot", &kubernetes.Teardown{}, repo{})
	if !strings.Contains(out.String(), "There's no infra/ here") {
		t.Errorf("no repo: %s", out.String())
	}
}
