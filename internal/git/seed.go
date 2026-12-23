package git

import (
	"errors"
	"fmt"
	"sort"
	"time"

	"github.com/go-git/go-billy/v5/memfs"
	"github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/config"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/object"
	githttp "github.com/go-git/go-git/v5/plumbing/transport/http"
	"github.com/go-git/go-git/v5/storage/memory"
)

// Seed pushes files, by their path, to url's main branch as its first
// commit, msg, as user with pass, trusting ca (nil for the system's CAs).
// The repo is built in memory: pivot keeps no copy of it. retry calls the
// push until it succeeds or gives up; each try pushes the same commit, so
// one whose response was lost leaves the remote up to date, not diverged.
func Seed(url string, files map[string][]byte, ca []byte, user, pass, msg string,
	retry func(push func() error) error) error {
	fs := memfs.New()
	repo, err := git.InitWithOptions(memory.NewStorage(), fs, git.InitOptions{DefaultBranch: plumbing.Main})
	if err != nil {
		return err
	}
	w, err := repo.Worktree()
	if err != nil {
		return err
	}
	names := make([]string, 0, len(files))
	for name := range files {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		f, err := fs.Create(name)
		if err != nil {
			return err
		}
		if _, err := f.Write(files[name]); err != nil {
			_ = f.Close()
			return err
		}
		if err := f.Close(); err != nil {
			return err
		}
		if _, err := w.Add(name); err != nil {
			return err
		}
	}
	sig := &object.Signature{Name: Name, Email: Email, When: time.Now()}
	if _, err := w.Commit(msg, &git.CommitOptions{Author: sig, Committer: sig}); err != nil {
		return err
	}
	if _, err := repo.CreateRemote(&config.RemoteConfig{Name: "local", URLs: []string{url}}); err != nil {
		return err
	}
	err = retry(func() error {
		err := repo.Push(&git.PushOptions{
			RemoteName: "local",
			CABundle:   ca,
			Auth:       &githttp.BasicAuth{Username: user, Password: pass},
		})
		if errors.Is(err, git.NoErrAlreadyUpToDate) {
			return nil
		}
		return err
	})
	if err != nil {
		return fmt.Errorf("pushing to %s: %w", url, err)
	}
	return nil
}
