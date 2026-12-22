package git

import (
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/config"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/object"
	githttp "github.com/go-git/go-git/v5/plumbing/transport/http"
)

// ErrNothingToCommit is returned by CommitAll for a worktree without changes.
var ErrNothingToCommit = errors.New("nothing to commit")

// Changes lists, sorted, the files with changes git hasn't committed,
// untracked files among them, but not ones .gitignore ignores.
func (s *Spool) Changes() ([]string, error) {
	w, err := s.Repo.Worktree()
	if err != nil {
		return nil, err
	}
	status, err := w.Status()
	if err != nil {
		return nil, err
	}
	var changed []string
	for file, fs := range status {
		if fs.Staging != git.Unmodified || fs.Worktree != git.Unmodified {
			changed = append(changed, file)
		}
	}
	sort.Strings(changed)
	return changed, nil
}

// CommitAll commits every change in the worktree with msg, as git add -A
// and git commit would, and returns the files it committed. The author is
// the one git's config names, or pivot if it names none. signer, if it
// isn't nil, signs it; see Signer. Argo CD doesn't need it signed: like
// pivot upgrade's, it goes to a branch, and reaches main through a pull
// request whose merge commit the forge signs.
func (s *Spool) CommitAll(msg string, signer git.Signer) ([]string, error) {
	changed, err := s.Changes()
	if err != nil {
		return nil, err
	}
	if len(changed) == 0 {
		return nil, ErrNothingToCommit
	}
	w, err := s.Repo.Worktree()
	if err != nil {
		return nil, err
	}
	status, err := w.Status()
	if err != nil {
		return nil, err
	}
	for _, file := range changed {
		if status[file].Worktree == git.Deleted {
			_, err = w.Remove(file)
		} else {
			_, err = w.Add(file)
		}
		if err != nil {
			return nil, fmt.Errorf("staging %s: %w", file, err)
		}
	}
	author, err := s.author()
	if err != nil {
		return nil, err
	}
	s.log.Infow("committing", "message", msg, "files", changed)
	if _, err := w.Commit(msg, &git.CommitOptions{Author: author, Signer: signer}); err != nil {
		return nil, err
	}
	return changed, nil
}

// author is the identity git's config gives commits, or pivot's.
func (s *Spool) author() (*object.Signature, error) {
	cfg, err := s.Repo.ConfigScoped(config.SystemScope)
	if err != nil {
		return nil, err
	}
	sig := &object.Signature{Name: Name, Email: Email, When: time.Now()}
	switch {
	case cfg.Author.Name != "" && cfg.Author.Email != "":
		sig.Name, sig.Email = cfg.Author.Name, cfg.Author.Email
	case cfg.User.Name != "" && cfg.User.Email != "":
		sig.Name, sig.Email = cfg.User.Name, cfg.User.Email
	}
	return sig, nil
}

// Branch returns the branch HEAD is, or an error if it's detached.
func (s *Spool) Branch() (string, error) {
	head, err := s.Repo.Head()
	if err != nil {
		return "", err
	}
	if !head.Name().IsBranch() {
		return "", errors.New("HEAD is detached: check a branch out")
	}
	return head.Name().Short(), nil
}

// HasBranch reports whether branch is a local branch.
func (s *Spool) HasBranch(branch string) (bool, error) {
	_, err := s.Repo.Reference(plumbing.NewBranchReferenceName(branch), false)
	switch {
	case err == nil:
		return true, nil
	case errors.Is(err, plumbing.ErrReferenceNotFound):
		return false, nil
	default:
		return false, err
	}
}

// BranchCommits lists, oldest first, the subjects of the commits on branch
// that remote's main branch doesn't have, as far as the last push or fetch
// knows.
func (s *Spool) BranchCommits(branch, remote string) ([]string, error) {
	tip, err := s.Repo.Reference(plumbing.NewBranchReferenceName(branch), true)
	if err != nil {
		return nil, fmt.Errorf("branch %s: %w", branch, err)
	}
	merged := map[plumbing.Hash]bool{}
	ref, err := s.Repo.Reference(plumbing.NewRemoteReferenceName(remote, plumbing.Main.Short()), true)
	switch {
	case err == nil:
		iter, err := s.Repo.Log(&git.LogOptions{From: ref.Hash()})
		if err != nil {
			return nil, err
		}
		if err := iter.ForEach(func(c *object.Commit) error { merged[c.Hash] = true; return nil }); err != nil {
			return nil, err
		}
	case errors.Is(err, plumbing.ErrReferenceNotFound):
		// Nothing pushed yet: every commit is the branch's.
	default:
		return nil, err
	}
	iter, err := s.Repo.Log(&git.LogOptions{From: tip.Hash()})
	if err != nil {
		return nil, err
	}
	var subjects []string
	err = iter.ForEach(func(c *object.Commit) error {
		if !merged[c.Hash] {
			subject, _, _ := strings.Cut(c.Message, "\n")
			subjects = append(subjects, subject)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	for i, j := 0, len(subjects)-1; i < j; i, j = i+1, j-1 {
		subjects[i], subjects[j] = subjects[j], subjects[i]
	}
	return subjects, nil
}

// PushBranch pushes branch to the branch of the same name at url, as
// remote's, so its remote-tracking branch moves too. url stands in for
// remote's own, a port-forward to the forge, say. An empty user pushes
// without credentials, and an empty ca trusts the system's roots.
func (s *Spool) PushBranch(remote, url, branch, user, pass string, ca []byte) error {
	name := plumbing.NewBranchReferenceName(branch)
	opts := &git.PushOptions{
		RemoteName: remote,
		RemoteURL:  url,
		RefSpecs:   []config.RefSpec{config.RefSpec(name + ":" + name)},
		CABundle:   ca,
	}
	if user != "" {
		opts.Auth = &githttp.BasicAuth{Username: user, Password: pass}
	}
	s.log.Infow("pushing", "remote", remote, "branch", branch)
	err := s.Repo.Push(opts)
	if errors.Is(err, git.NoErrAlreadyUpToDate) {
		return nil
	}
	return err
}

// SwitchKeeping checks branch out, keeping the changes in the worktree.
func (s *Spool) SwitchKeeping(branch string) error {
	w, err := s.Repo.Worktree()
	if err != nil {
		return err
	}
	return w.Checkout(&git.CheckoutOptions{Branch: plumbing.NewBranchReferenceName(branch), Keep: true})
}
