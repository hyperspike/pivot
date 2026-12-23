package git

import (
	"net/http/cgi"
	"net/http/httptest"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing"
)

// Seed pushes its files as main's one commit, and a retry after a push
// that landed leaves it as it is.
func TestSeed(t *testing.T) {
	gitPath, err := exec.LookPath("git")
	if err != nil {
		t.Skip("no git for git http-backend")
	}
	root := t.TempDir()
	bare := filepath.Join(root, "renovate.git")
	if out, err := exec.Command(gitPath, "init", "--bare", "-b", "main", bare).CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	if out, err := exec.Command(gitPath, "-C", bare, "config", "http.receivepack", "true").CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	srv := httptest.NewServer(&cgi.Handler{
		Path: gitPath,
		Args: []string{"http-backend"},
		Env:  []string{"GIT_PROJECT_ROOT=" + root, "GIT_HTTP_EXPORT_ALL=1", "REMOTE_USER=pivot"},
	})
	defer srv.Close()

	files := map[string][]byte{"README.md": []byte("# renovate\n"), ".forgejo/workflows/renovate.yaml": []byte("name: renovate\n")}
	tries := 0
	twice := func(push func() error) error {
		for range 2 {
			tries++
			if err := push(); err != nil {
				return err
			}
		}
		return nil
	}
	if err := Seed(srv.URL+"/renovate.git", files, nil, "pivot", "secret", "Add Renovate", twice); err != nil {
		t.Fatal(err)
	}
	if tries != 2 {
		t.Fatalf("pushed %d times", tries)
	}
	repo, err := git.PlainOpen(bare)
	if err != nil {
		t.Fatal(err)
	}
	ref, err := repo.Reference(plumbing.NewBranchReferenceName("main"), true)
	if err != nil {
		t.Fatal(err)
	}
	commit, err := repo.CommitObject(ref.Hash())
	if err != nil {
		t.Fatal(err)
	}
	if commit.NumParents() != 0 || !strings.HasPrefix(commit.Message, "Add Renovate") {
		t.Errorf("main is %q with %d parents", commit.Message, commit.NumParents())
	}
	for name, want := range files {
		f, err := commit.File(name)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if got, _ := f.Contents(); got != string(want) {
			t.Errorf("%s is %q", name, got)
		}
	}
}
