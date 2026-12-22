package git

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"strconv"
	"strings"

	"github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/config"
)

// SignOptions says whether CommitAll's commit is signed. Sign nil follows
// git's config, commit.gpgsign; Key, if set, is the key to sign with, in
// place of user.signingkey.
type SignOptions struct {
	Sign *bool
	Key  string
}

// Signer returns the signer o and git's config call for, or nil if the
// commit isn't to be signed. It signs as git does: with gpg.program, by
// default gpg, and the key user.signingkey names, or else the author's
// identity. Only gpg.format openpgp is supported.
func (s *Spool) Signer(o SignOptions) (git.Signer, error) {
	sign := o.Sign != nil && *o.Sign
	if o.Sign == nil {
		v, err := s.gitConfig("commit.gpgsign")
		if err != nil {
			return nil, err
		}
		if v != "" {
			if sign, err = gitBool(v); err != nil {
				return nil, err
			}
		}
	}
	if !sign {
		return nil, nil
	}
	format, err := s.gitConfig("gpg.format")
	if err != nil {
		return nil, err
	}
	if format != "" && format != "openpgp" {
		return nil, fmt.Errorf("gpg.format is %s, and pivot only signs with openpgp; "+
			"pass --no-gpg-sign to commit without signing", format)
	}
	program, err := s.gitConfig("gpg.openpgp.program")
	if err != nil {
		return nil, err
	}
	if program == "" {
		if program, err = s.gitConfig("gpg.program"); err != nil {
			return nil, err
		}
	}
	if program == "" {
		program = "gpg"
	}
	key := o.Key
	if key == "" {
		if key, err = s.gitConfig("user.signingkey"); err != nil {
			return nil, err
		}
	}
	if key == "" {
		author, err := s.author()
		if err != nil {
			return nil, err
		}
		key = fmt.Sprintf("%s <%s>", author.Name, author.Email)
	}
	path, err := exec.LookPath(program)
	if err != nil {
		return nil, fmt.Errorf("signing the commit needs %s: %w; pass --no-gpg-sign to commit without signing",
			program, err)
	}
	return &gpgSigner{program: path, key: key}, nil
}

// gitBool parses a boolean in git's config, as git does.
func gitBool(v string) (bool, error) {
	switch strings.ToLower(v) {
	case "true", "yes", "on":
		return true, nil
	case "false", "no", "off":
		return false, nil
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		return false, fmt.Errorf("commit.gpgsign %q isn't a boolean", v)
	}
	return n != 0, nil
}

// gitConfig returns key's value in the repo's git config, or "" if it
// isn't set. It asks git, which reads every file git does, includes among
// them, and else reads the local, global and system files itself.
func (s *Spool) gitConfig(key string) (string, error) {
	if gitBin, err := exec.LookPath("git"); err == nil {
		args := []string{"-C", s.Path, "config", "--get"}
		if key == "commit.gpgsign" {
			args = append(args, "--type=bool")
		}
		var stderr bytes.Buffer
		cmd := exec.Command(gitBin, append(args, key)...) // #nosec G204 -- fixed args, and key is pivot's
		cmd.Stderr = &stderr
		out, err := cmd.Output()
		var exit *exec.ExitError
		switch {
		case err == nil:
			return strings.TrimSpace(string(out)), nil
		case errors.As(err, &exit) && exit.ExitCode() == 1:
			// Unset.
			return "", nil
		default:
			return "", fmt.Errorf("reading %s from git's config: %w: %s", key, err, strings.TrimSpace(stderr.String()))
		}
	}
	section, rest, _ := strings.Cut(key, ".")
	subsection, option := "", rest
	if i := strings.LastIndex(rest, "."); i >= 0 {
		subsection, option = rest[:i], rest[i+1:]
	}
	local, err := s.Repo.Config()
	if err != nil {
		return "", err
	}
	cfgs := []*config.Config{local}
	for _, scope := range []config.Scope{config.GlobalScope, config.SystemScope} {
		cfg, err := config.LoadConfig(scope)
		if err != nil {
			return "", err
		}
		cfgs = append(cfgs, cfg)
	}
	for _, cfg := range cfgs {
		if cfg.Raw == nil || !cfg.Raw.HasSection(section) {
			continue
		}
		sec := cfg.Raw.Section(section)
		opts := sec.Options
		if subsection != "" {
			if !sec.HasSubsection(subsection) {
				continue
			}
			opts = sec.Subsection(subsection).Options
		}
		if opts.Has(option) {
			return opts.Get(option), nil
		}
	}
	return "", nil
}

// gpgSigner signs a commit as git does, with program, which takes gpg's
// arguments, and key.
type gpgSigner struct {
	program, key string
}

func (g *gpgSigner) Sign(message io.Reader) ([]byte, error) {
	var stdout, stderr bytes.Buffer
	// git's own arguments: a detached, armored signature by key, and the
	// status lines on stderr, to check one was made.
	cmd := exec.Command(g.program, "--status-fd=2", "-bsau", g.key) // #nosec G204 -- the user's own gpg.program and key
	cmd.Stdin = message
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	if err == nil && !strings.Contains("\n"+stderr.String(), "\n[GNUPG:] SIG_CREATED ") {
		err = errors.New("it made no signature")
	}
	if err != nil {
		return nil, fmt.Errorf("signing the commit with %s, key %s: %w: %s",
			g.program, g.key, err, gpgMessages(stderr.String()))
	}
	return stdout.Bytes(), nil
}

// gpgMessages is gpg's stderr without its status lines.
func gpgMessages(stderr string) string {
	var lines []string
	for _, l := range strings.Split(stderr, "\n") {
		if l = strings.TrimSpace(l); l != "" && !strings.HasPrefix(l, "[GNUPG:]") {
			lines = append(lines, l)
		}
	}
	return strings.Join(lines, "; ")
}
