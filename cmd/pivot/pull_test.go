package main

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	gogit "github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/object"
	"go.uber.org/zap"

	"hyperspike.io/pivot/internal/git"
)

// mergeOnForge commits file to branch in forge's repo, through a clone of
// it, as a merge in the forge would.
func mergeOnForge(t *testing.T, forge *fakeForge, branch, file string) {
	t.Helper()
	dir := t.TempDir()
	r, err := gogit.PlainClone(dir, false, &gogit.CloneOptions{
		URL: forge.bare, ReferenceName: plumbing.NewBranchReferenceName(branch),
	})
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, dir, file, "merged\n")
	w, err := r.Worktree()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Add(file); err != nil {
		t.Fatal(err)
	}
	if _, err := w.Commit("Merge "+file, &gogit.CommitOptions{
		Author: &object.Signature{Name: "forge", Email: "forge@example.com"},
	}); err != nil {
		t.Fatal(err)
	}
	if err := r.Push(&gogit.PushOptions{}); err != nil {
		t.Fatal(err)
	}
}

func TestPullMain(t *testing.T) {
	forge := newFakeForge(t)
	dir, repo := commitRepo(t, forge)
	log := zap.NewNop().Sugar()
	run := func(o pullOptions) (string, error) {
		var out bytes.Buffer
		o.dir, o.connect = dir, forge.connect
		err := pullInfra(context.Background(), log, &out, o)
		return out.String(), err
	}
	if out, err := run(pullOptions{}); err != nil || !strings.Contains(out, "main is up to date") {
		t.Fatalf("nothing to pull: %v\n%s", err, out)
	}

	mergeOnForge(t, forge, mainBranch, "shop/deploy.yaml")
	mergeOnForge(t, forge, mainBranch, "shop/svc.yaml")
	writeFile(t, dir, "notes.txt", "mine\n") // untracked, and in neither commit
	out, err := run(pullOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "2 new commits") {
		t.Errorf("output:\n%s", out)
	}
	remoteHas(t, forge.bare, mainBranch, repo)
	for _, f := range []string{"shop/svc.yaml", "notes.txt"} {
		if _, err := os.Stat(filepath.Join(dir, f)); err != nil {
			t.Errorf("%s isn't in the worktree: %v", f, err)
		}
	}
	// A repo opened again: go-git caches the index the pull replaced.
	fresh, err := git.OpenRepo(context.Background(), log, dir)
	if err != nil {
		t.Fatal(err)
	}
	if changes, _ := fresh.Changes(); strings.Join(changes, " ") != "notes.txt" {
		t.Errorf("changes after pulling %v, want only the untracked notes.txt", changes)
	}
}

func TestPullRefuses(t *testing.T) {
	forge := newFakeForge(t)
	dir, repo := commitRepo(t, forge)
	log := zap.NewNop().Sugar()
	run := func(o pullOptions) error {
		o.dir, o.connect = dir, forge.connect
		return pullInfra(context.Background(), log, &bytes.Buffer{}, o)
	}
	mergeOnForge(t, forge, mainBranch, "shop/deploy.yaml")

	// An untracked file the pull would write over.
	writeFile(t, dir, "shop/deploy.yaml", "mine\n")
	if err := run(pullOptions{}); err == nil || !strings.Contains(err.Error(), "written over: shop/deploy.yaml") {
		t.Errorf("untracked clash: %v", err)
	}
	if err := os.Remove(filepath.Join(dir, "shop/deploy.yaml")); err != nil {
		t.Fatal(err)
	}
	// A change to a tracked file.
	writeFile(t, dir, git.InitFile, "changed\n")
	if err := run(pullOptions{}); err == nil || !strings.Contains(err.Error(), "commit or stash") {
		t.Errorf("dirty worktree: %v", err)
	}
	if err := repo.SwitchKeeping(mainBranch); err != nil {
		t.Fatal(err)
	}
	// A commit on main the forge's doesn't have.
	if _, err := repo.CommitAll("mine", nil); err != nil {
		t.Fatal(err)
	}
	if err := run(pullOptions{}); err == nil || !strings.Contains(err.Error(), "move them to a branch") {
		t.Errorf("diverged main: %v", err)
	}
}

func TestPullOnBranch(t *testing.T) {
	forge := newFakeForge(t)
	dir, repo := commitRepo(t, forge)
	log := zap.NewNop().Sugar()
	writeFile(t, dir, "shop/deploy.yaml", "kind: Deployment\n")
	if err := commitInfra(context.Background(), log, &bytes.Buffer{},
		commitOptions{dir: dir, message: "Add the shop", noPR: true, connect: forge.connect}); err != nil {
		t.Fatal(err)
	}
	// Edited in the forge's web editor, and main moved on.
	mergeOnForge(t, forge, "add-the-shop", "shop/svc.yaml")
	mergeOnForge(t, forge, mainBranch, "other.yaml")

	var out bytes.Buffer
	o := pullOptions{dir: dir, connect: forge.connect}
	if err := pullInfra(context.Background(), log, &out, o); err != nil {
		t.Fatal(err)
	}
	remoteHas(t, forge.bare, "add-the-shop", repo)
	remoteHas(t, forge.bare, mainBranch, repo)
	if b, _ := repo.Branch(); b != "add-the-shop" || !strings.Contains(out.String(), "pull --main") {
		t.Errorf("on %s after pulling:\n%s", b, out.String())
	}
	if _, err := os.Stat(filepath.Join(dir, "shop/svc.yaml")); err != nil {
		t.Errorf("the branch's worktree didn't move: %v", err)
	}

	// Once more, moving the branch and checking main out in one pull.
	mergeOnForge(t, forge, "add-the-shop", "shop/cm.yaml")
	out.Reset()
	o.toMain = true
	if err := pullInfra(context.Background(), log, &out, o); err != nil {
		t.Fatal(err)
	}
	if b, _ := repo.Branch(); b != mainBranch {
		t.Errorf("--main left %s checked out", b)
	}
	if _, err := os.Stat(filepath.Join(dir, "other.yaml")); err != nil {
		t.Errorf("main's worktree isn't checked out: %v", err)
	}
	if !strings.Contains(out.String(), "add-the-shop: ") {
		t.Errorf("the branch didn't move first:\n%s", out.String())
	}
	remoteHas(t, forge.bare, "add-the-shop", repo)
}
