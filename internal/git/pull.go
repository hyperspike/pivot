package git

import (
	"errors"
	"fmt"
	"sort"
	"strings"

	"github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/object"
	"github.com/go-git/go-git/v5/plumbing/storer"
	githttp "github.com/go-git/go-git/v5/plumbing/transport/http"
)

// ErrDiverged is returned by FastForward for a branch with commits the
// one it's moved to doesn't have.
var ErrDiverged = errors.New("it has commits the forge's doesn't, so it can't be fast-forwarded")

// Fetch fetches every branch from url into remote's remote-tracking
// branches. url stands in for remote's own, a port-forward to the forge,
// say. An empty user fetches without credentials, and an empty ca trusts
// the system's roots.
func (s *Spool) Fetch(remote, url, user, pass string, ca []byte) error {
	opts := &git.FetchOptions{RemoteName: remote, RemoteURL: url, CABundle: ca}
	if user != "" {
		opts.Auth = &githttp.BasicAuth{Username: user, Password: pass}
	}
	s.log.Infow("fetching", "remote", remote)
	err := s.Repo.FetchContext(s.ctx, opts)
	if errors.Is(err, git.NoErrAlreadyUpToDate) {
		return nil
	}
	return err
}

// Move is a branch FastForward moved, from one commit to another.
type Move struct {
	From, To plumbing.Hash
	// Commits is how many commits it gained.
	Commits int
}

// FastForward moves branch to the commit remote's branch of the same
// name is at, if it's behind, and returns how far, or nil if it wasn't
// behind or remote hasn't the branch. A branch that's checked out moves
// with the worktree, which mustn't have changes to tracked files, nor
// untracked files the move would write over.
func (s *Spool) FastForward(branch, remote string) (*Move, error) {
	name := plumbing.NewBranchReferenceName(branch)
	ours, err := s.Repo.Reference(name, true)
	if err != nil {
		return nil, fmt.Errorf("branch %s: %w", branch, err)
	}
	theirs, err := s.Repo.Reference(plumbing.NewRemoteReferenceName(remote, branch), true)
	if errors.Is(err, plumbing.ErrReferenceNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if ours.Hash() == theirs.Hash() {
		return nil, nil
	}
	from, err := s.Repo.CommitObject(ours.Hash())
	if err != nil {
		return nil, err
	}
	to, err := s.Repo.CommitObject(theirs.Hash())
	if err != nil {
		return nil, err
	}
	if ok, err := to.IsAncestor(from); err != nil {
		return nil, err
	} else if ok {
		// Ours is ahead: nothing to pull.
		return nil, nil
	}
	if ok, err := from.IsAncestor(to); err != nil {
		return nil, err
	} else if !ok {
		return nil, fmt.Errorf("%s: %w", branch, ErrDiverged)
	}
	move := &Move{From: from.Hash, To: to.Hash}
	iter, err := s.Repo.Log(&git.LogOptions{From: to.Hash})
	if err != nil {
		return nil, err
	}
	// from is an ancestor of to, so the walk reaches it.
	err = iter.ForEach(func(c *object.Commit) error {
		if c.Hash == from.Hash {
			return storer.ErrStop
		}
		move.Commits++
		return nil
	})
	if err != nil {
		return nil, err
	}

	head, err := s.Repo.Head()
	if err != nil {
		return nil, err
	}
	if head.Name() != name {
		return move, s.Repo.Storer.SetReference(plumbing.NewHashReference(name, to.Hash))
	}
	files, err := s.canMoveWorktree(from, to)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", branch, err)
	}
	if err := s.Repo.Storer.SetReference(plumbing.NewHashReference(name, to.Hash)); err != nil {
		return nil, err
	}
	w, err := s.Repo.Worktree()
	if err != nil {
		return nil, err
	}
	// Only the files the commits change: a hard reset of every file
	// deletes the untracked ones.
	return move, w.Reset(&git.ResetOptions{Commit: to.Hash, Mode: git.HardReset, Files: files})
}

// canMoveWorktree returns the files from and to differ in, or an error if
// the worktree, at from, has changes to tracked files, or untracked files
// that moving it to to would write.
func (s *Spool) canMoveWorktree(from, to *object.Commit) ([]string, error) {
	if err := s.Clean(); err != nil {
		return nil, fmt.Errorf("%w; commit or stash them first", err)
	}
	w, err := s.Repo.Worktree()
	if err != nil {
		return nil, err
	}
	status, err := w.Status()
	if err != nil {
		return nil, err
	}
	fromTree, err := from.Tree()
	if err != nil {
		return nil, err
	}
	toTree, err := to.Tree()
	if err != nil {
		return nil, err
	}
	changes, err := fromTree.Diff(toTree)
	if err != nil {
		return nil, err
	}
	var files, clash []string
	for _, c := range changes {
		if c.From.Name != "" {
			files = append(files, c.From.Name)
		}
		if f := c.To.Name; f != "" {
			if f != c.From.Name {
				files = append(files, f)
			}
			if status.IsUntracked(f) {
				clash = append(clash, f)
			}
		}
	}
	if len(clash) > 0 {
		sort.Strings(clash)
		return nil, fmt.Errorf("untracked files would be written over: %s; move them first", strings.Join(clash, ", "))
	}
	return files, nil
}

// Switch checks branch out, if the worktree has no changes to tracked
// files, nor untracked files the switch would write over.
func (s *Spool) Switch(branch string) error {
	name := plumbing.NewBranchReferenceName(branch)
	head, err := s.Repo.Head()
	if err != nil {
		return err
	}
	if head.Name() == name {
		return nil
	}
	ref, err := s.Repo.Reference(name, true)
	if err != nil {
		return fmt.Errorf("branch %s: %w", branch, err)
	}
	from, err := s.Repo.CommitObject(head.Hash())
	if err != nil {
		return err
	}
	to, err := s.Repo.CommitObject(ref.Hash())
	if err != nil {
		return err
	}
	if _, err := s.canMoveWorktree(from, to); err != nil {
		return fmt.Errorf("checking %s out: %w", branch, err)
	}
	w, err := s.Repo.Worktree()
	if err != nil {
		return err
	}
	return w.Checkout(&git.CheckoutOptions{Branch: name})
}
