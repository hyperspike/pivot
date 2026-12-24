package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	gogit "github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/object"
	"github.com/spf13/cobra"

	"hyperspike.io/pivot/internal/kubernetes"
)

func TestCheckNoRepo(t *testing.T) {
	dir := t.TempDir()
	if c := checkNoRepo(filepath.Join(dir, "infra")); c.Outcome != kubernetes.Pass {
		t.Errorf("missing dir: %s", c.Outcome)
	}
	if c := checkNoRepo(dir); c.Outcome != kubernetes.Fail {
		t.Errorf("existing dir: %s", c.Outcome)
	}
}

func TestCheckResolves(t *testing.T) {
	old := lookupHost
	t.Cleanup(func() { lookupHost = old })
	lookupHost = func(_ context.Context, host string) ([]string, error) {
		if host == "git.example.com" {
			return []string{"192.0.2.1"}, nil
		}
		return nil, errors.New("no such host")
	}
	if c := checkResolves("--remote", "git.example.com"); c.Outcome != kubernetes.Pass ||
		!strings.Contains(c.Detail, "192.0.2.1") {
		t.Errorf("resolves: %s %q", c.Outcome, c.Detail)
	}
	if c := checkResolves("--remote", "git.local.net"); c.Outcome != kubernetes.Warn {
		t.Errorf("doesn't resolve: %s, want warn", c.Outcome)
	}
	if c := checkUIResolves("--renovate-host", "renovate.local.net"); c.Outcome != kubernetes.Warn ||
		strings.Contains(c.Detail, "Argo CD") {
		t.Errorf("--renovate-host: %+v", c)
	}
}

func TestFlagOrEnv(t *testing.T) {
	newCmd := func() *cobra.Command {
		cmd := &cobra.Command{}
		cmd.Flags().String("remote", "git.local.net", "")
		return cmd
	}
	t.Setenv("PIVOT_REMOTE", "")
	if got := flagOrEnv(newCmd(), "remote", "PIVOT_REMOTE"); got != "git.local.net" {
		t.Errorf("default: %q", got)
	}
	t.Setenv("PIVOT_REMOTE", "git.env.example")
	if got := flagOrEnv(newCmd(), "remote", "PIVOT_REMOTE"); got != "git.env.example" {
		t.Errorf("env: %q", got)
	}
	cmd := newCmd()
	if err := cmd.Flags().Set("remote", "git.flag.example"); err != nil {
		t.Fatal(err)
	}
	if got := flagOrEnv(cmd, "remote", "PIVOT_REMOTE"); got != "git.flag.example" {
		t.Errorf("flag over env: %q", got)
	}
}

func commit(t *testing.T, repo *gogit.Repository, dir, msg string) plumbing.Hash {
	t.Helper()
	w, err := repo.Worktree()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "f"), []byte(msg), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := w.Add("f"); err != nil {
		t.Fatal(err)
	}
	author := &object.Signature{Name: "t", Email: "t@example.com", When: time.Now()}
	h, err := w.Commit(msg, &gogit.CommitOptions{Author: author})
	if err != nil {
		t.Fatal(err)
	}
	return h
}

func TestCheckRepo(t *testing.T) {
	dir := t.TempDir()
	if c := checkRepo(dir); c.Outcome != kubernetes.Warn {
		t.Errorf("no repo: %s, want warn", c.Outcome)
	}
	repo, err := gogit.PlainInitWithOptions(dir, &gogit.PlainInitOptions{
		InitOptions: gogit.InitOptions{DefaultBranch: plumbing.Main},
	})
	if err != nil {
		t.Fatal(err)
	}
	first := commit(t, repo, dir, "first")
	commit(t, repo, dir, "second")
	// Nothing pushed yet: both are unpushed.
	if c := checkRepo(dir); c.Outcome != kubernetes.Warn || !strings.Contains(c.Detail, "2 commit(s)") ||
		!strings.Contains(c.Detail, "never pushed") || strings.Contains(c.Detail, "second") {
		t.Errorf("nothing pushed: %s %q", c.Outcome, c.Detail)
	}
	ref := plumbing.NewHashReference(plumbing.NewRemoteReferenceName("local", "main"), first)
	if err := repo.Storer.SetReference(ref); err != nil {
		t.Fatal(err)
	}
	if c := checkRepo(dir); c.Outcome != kubernetes.Warn || !strings.Contains(c.Detail, "1 commit(s)") ||
		!strings.Contains(c.Detail, "second") {
		t.Errorf("one unpushed: %s %q", c.Outcome, c.Detail)
	}
	head, err := repo.Head()
	if err != nil {
		t.Fatal(err)
	}
	ref = plumbing.NewHashReference(plumbing.NewRemoteReferenceName("local", "main"), head.Hash())
	if err := repo.Storer.SetReference(ref); err != nil {
		t.Fatal(err)
	}
	if c := checkRepo(dir); c.Outcome != kubernetes.Pass {
		t.Errorf("all pushed: %s %q", c.Outcome, c.Detail)
	}
	for i := 0; i < maxListed+2; i++ {
		commit(t, repo, dir, fmt.Sprintf("more %d", i))
	}
	c := checkRepo(dir)
	if c.Outcome != kubernetes.Warn || !strings.Contains(c.Detail, fmt.Sprintf("%d commit(s)", maxListed+2)) ||
		!strings.Contains(c.Detail, "and 2 more") || strings.Contains(c.Detail, "more 0") {
		t.Errorf("many unpushed: %s %q", c.Outcome, c.Detail)
	}
}

// TestCheckRepoMerge checks that commits reachable only through a local
// merge's second parent count, and that a branch pushed to its own copy on
// Gitea doesn't.
func TestCheckRepoMerge(t *testing.T) {
	dir := t.TempDir()
	repo, err := gogit.PlainInitWithOptions(dir, &gogit.PlainInitOptions{
		InitOptions: gogit.InitOptions{DefaultBranch: plumbing.Main},
	})
	if err != nil {
		t.Fatal(err)
	}
	base := commit(t, repo, dir, "base")
	setRemote := func(branch string, h plumbing.Hash) {
		t.Helper()
		ref := plumbing.NewHashReference(plumbing.NewRemoteReferenceName("local", branch), h)
		if err := repo.Storer.SetReference(ref); err != nil {
			t.Fatal(err)
		}
	}
	setRemote("main", base)
	w, err := repo.Worktree()
	if err != nil {
		t.Fatal(err)
	}
	feature := plumbing.NewBranchReferenceName("feature")
	if err := w.Checkout(&gogit.CheckoutOptions{Branch: feature, Create: true}); err != nil {
		t.Fatal(err)
	}
	side := commit(t, repo, dir, "side")
	// On its own branch, pushed to Gitea's copy of it: nothing to report.
	setRemote("feature", side)
	if c := checkRepo(dir); c.Outcome != kubernetes.Pass {
		t.Errorf("branch pushed: %s %q, want pass", c.Outcome, c.Detail)
	}
	// Back on main, merge it locally without pushing: the merge's first
	// parent is on local/main, but the side commit only reaches it through
	// the second.
	if err := w.Checkout(&gogit.CheckoutOptions{Branch: plumbing.NewBranchReferenceName("main")}); err != nil {
		t.Fatal(err)
	}
	author := &object.Signature{Name: "t", Email: "t@example.com", When: time.Now()}
	merge, err := w.Commit("merge", &gogit.CommitOptions{Author: author, AllowEmptyCommits: true,
		Parents: []plumbing.Hash{base, side}})
	if err != nil {
		t.Fatal(err)
	}
	if err := repo.Storer.RemoveReference(plumbing.NewRemoteReferenceName("local", "feature")); err != nil {
		t.Fatal(err)
	}
	c := checkRepo(dir)
	if c.Outcome != kubernetes.Warn || !strings.Contains(c.Detail, "2 commit(s)") ||
		!strings.Contains(c.Detail, side.String()[:7]) || !strings.Contains(c.Detail, merge.String()[:7]) {
		t.Errorf("local merge: %s %q, want both the merge and its side commit", c.Outcome, c.Detail)
	}
}

func TestPrintChecks(t *testing.T) {
	checks := []kubernetes.Check{
		{Name: "cluster-admin", Outcome: kubernetes.Pass, Detail: "allowed"},
		{Name: "IngressClass", Outcome: kubernetes.Fail, Detail: "none"},
	}
	var text bytes.Buffer
	if err := printChecks(&text, "text", checks); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"ok   cluster-admin  allowed", "FAIL IngressClass   none", "1 pass, 0 warn, 1 fail"} {
		if !strings.Contains(text.String(), want) {
			t.Errorf("text output lacks %q:\n%s", want, text.String())
		}
	}
	var js bytes.Buffer
	if err := printChecks(&js, "json", checks); err != nil {
		t.Fatal(err)
	}
	var back []kubernetes.Check
	if err := json.Unmarshal(js.Bytes(), &back); err != nil || len(back) != 2 || back[1].Outcome != kubernetes.Fail {
		t.Errorf("json output %s: %v", js.String(), err)
	}
	if !failed(checks) || failed(checks[:1]) {
		t.Error("failed() is wrong")
	}
}
