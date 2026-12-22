package git

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/config"
	"github.com/go-git/go-git/v5/plumbing"
	"go.uber.org/zap"
)

// commitRepo is a repo with README.md, gone.yaml and .gitignore committed.
func commitRepo(t *testing.T) *Spool {
	t.Helper()
	dir := t.TempDir()
	if _, err := git.PlainInitWithOptions(dir, &git.PlainInitOptions{
		InitOptions: git.InitOptions{DefaultBranch: plumbing.Main},
	}); err != nil {
		t.Fatal(err)
	}
	s, err := OpenRepo(context.Background(), zap.NewNop().Sugar(), dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Commit("first", map[string][]byte{
		"README.md": []byte("hi\n"), "gone.yaml": []byte("x: 1\n"), ".gitignore": []byte("*.swp\n"),
	}); err != nil {
		t.Fatal(err)
	}
	return s
}

func write(t *testing.T, s *Spool, name, content string) {
	t.Helper()
	p := filepath.Join(s.Path, name)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestCommitAll(t *testing.T) {
	s := commitRepo(t)
	if _, err := s.CommitAll("nothing", nil); !errors.Is(err, ErrNothingToCommit) {
		t.Fatalf("clean worktree: %v, want ErrNothingToCommit", err)
	}
	write(t, s, "README.md", "hello\n")
	write(t, s, "shop/deploy.yaml", "kind: Deployment\n")
	write(t, s, "README.md.swp", "ignored")
	if err := os.Remove(filepath.Join(s.Path, "gone.yaml")); err != nil {
		t.Fatal(err)
	}
	cfg, err := s.Repo.Config()
	if err != nil {
		t.Fatal(err)
	}
	cfg.User.Name, cfg.User.Email = "Someone", "someone@example.com"
	if err := s.Repo.SetConfig(cfg); err != nil {
		t.Fatal(err)
	}

	files, err := s.CommitAll("Add the shop\n", nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(files, " "); got != "README.md gone.yaml shop/deploy.yaml" {
		t.Errorf("committed %s", got)
	}
	if changes, err := s.Changes(); err != nil || len(changes) != 0 {
		t.Errorf("after CommitAll: changes %v, %v", changes, err)
	}
	head, err := s.Repo.Head()
	if err != nil {
		t.Fatal(err)
	}
	c, err := s.Repo.CommitObject(head.Hash())
	if err != nil {
		t.Fatal(err)
	}
	if c.Author.Name != "Someone" || c.Author.Email != "someone@example.com" {
		t.Errorf("author %s <%s>, want git config's", c.Author.Name, c.Author.Email)
	}
	if _, err := c.File("gone.yaml"); err == nil {
		t.Error("the deleted file is still in the commit")
	}
	if _, err := c.File("README.md.swp"); err == nil {
		t.Error("the ignored file was committed")
	}
}

func TestBranchCommitsAndPush(t *testing.T) {
	s := commitRepo(t)
	bare := t.TempDir()
	if _, err := git.PlainInit(bare, true); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Repo.CreateRemote(&config.RemoteConfig{Name: "local", URLs: []string{"https://localhost:3000/x.git"}}); err != nil {
		t.Fatal(err)
	}
	if err := s.PushBranch("local", bare, "main", "", "", nil); err != nil {
		t.Fatal(err)
	}
	if err := s.NewBranch("work"); err != nil {
		t.Fatal(err)
	}
	if commits, err := s.BranchCommits("work", "local"); err != nil || len(commits) != 0 {
		t.Fatalf("new branch: %v, %v", commits, err)
	}
	for _, msg := range []string{"one\n\nbody", "two"} {
		write(t, s, "f", msg)
		if _, err := s.CommitAll(msg, nil); err != nil {
			t.Fatal(err)
		}
	}
	commits, err := s.BranchCommits("work", "local")
	if err != nil || strings.Join(commits, ",") != "one,two" {
		t.Fatalf("BranchCommits: %v, %v; want one,two", commits, err)
	}
	if b, err := s.Branch(); err != nil || b != "work" {
		t.Errorf("Branch: %s, %v", b, err)
	}
	if err := s.PushBranch("local", bare, "work", "", "", nil); err != nil {
		t.Fatal(err)
	}
	// Again, with nothing new, is fine.
	if err := s.PushBranch("local", bare, "work", "", "", nil); err != nil {
		t.Fatal(err)
	}
	remote, err := git.PlainOpen(bare)
	if err != nil {
		t.Fatal(err)
	}
	theirs, err := remote.Reference("refs/heads/work", true)
	if err != nil {
		t.Fatal(err)
	}
	ours, err := s.Repo.Reference("refs/remotes/local/work", true)
	if err != nil {
		t.Fatal(err)
	}
	if theirs.Hash() != ours.Hash() {
		t.Error("the remote-tracking branch didn't move with the push")
	}
}
