package git

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// isolate keeps the user's own git config and GnuPG home out of a test.
func isolate(t *testing.T) {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	t.Setenv("GIT_CONFIG_GLOBAL", filepath.Join(home, ".gitconfig"))
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("GNUPGHOME", filepath.Join(home, "gnupg"))
}

// setConfig sets git config options, section.option or
// section.subsection.option, in s's local config.
func setConfig(t *testing.T, s *Spool, kv ...string) {
	t.Helper()
	cfg, err := s.Repo.Config()
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < len(kv); i += 2 {
		parts := strings.Split(kv[i], ".")
		sec := cfg.Raw.Section(parts[0])
		if len(parts) == 3 {
			sec.Subsection(parts[1]).SetOption(parts[2], kv[i+1])
		} else {
			sec.SetOption(parts[1], kv[i+1])
		}
	}
	if err := s.Repo.SetConfig(cfg); err != nil {
		t.Fatal(err)
	}
}

// fakeGPG is a gpg.program that records its arguments in args and, if ok,
// signs with a fixed signature, as gpg would report.
func fakeGPG(t *testing.T, ok bool) (program, args string) {
	t.Helper()
	dir := t.TempDir()
	program, args = filepath.Join(dir, "gpg"), filepath.Join(dir, "args")
	body := "#!/bin/sh\necho \"$@\" > " + args + "\ncat > /dev/null\n"
	if ok {
		body += "echo '[GNUPG:] SIG_CREATED D 22 8 00 1 X' >&2\necho FAKE-SIGNATURE\n"
	} else {
		body += "echo 'gpg: skipped \"nokey\": No secret key' >&2\nexit 2\n"
	}
	if err := os.WriteFile(program, []byte(body), 0o700); err != nil { // #nosec G306 -- it's run
		t.Fatal(err)
	}
	return program, args
}

func headSignature(t *testing.T, s *Spool) string {
	t.Helper()
	head, err := s.Repo.Head()
	if err != nil {
		t.Fatal(err)
	}
	c, err := s.Repo.CommitObject(head.Hash())
	if err != nil {
		t.Fatal(err)
	}
	return c.PGPSignature
}

func TestSignerFollowsConfig(t *testing.T) {
	for _, withGit := range []bool{true, false} {
		name := "git"
		if !withGit {
			name = "go-git"
		}
		t.Run(name, func(t *testing.T) {
			isolate(t)
			if _, err := exec.LookPath("git"); err != nil && withGit {
				t.Skip("no git")
			}
			if !withGit {
				// Without git on PATH, Signer reads the config files itself.
				t.Setenv("PATH", t.TempDir())
			}
			s := commitRepo(t)
			if signer, err := s.Signer(SignOptions{}); err != nil || signer != nil {
				t.Fatalf("no commit.gpgsign: %v, %v; want no signer", signer, err)
			}
			program, args := fakeGPG(t, true)
			setConfig(t, s, "commit.gpgsign", "yes", "gpg.program", program, "user.name", "Someone",
				"user.email", "someone@example.com")
			signer, err := s.Signer(SignOptions{})
			if err != nil || signer == nil {
				t.Fatalf("commit.gpgsign: %v, %v; want a signer", signer, err)
			}
			write(t, s, "README.md", "signed\n")
			if _, err := s.CommitAll("Signed", signer); err != nil {
				t.Fatal(err)
			}
			if sig := headSignature(t, s); strings.TrimSpace(sig) != "FAKE-SIGNATURE" {
				t.Errorf("signature %q", sig)
			}
			// No user.signingkey: the author's identity, as git does.
			if got, _ := os.ReadFile(args); strings.TrimSpace(string(got)) != "--status-fd=2 -bsau Someone <someone@example.com>" {
				t.Errorf("gpg args %q", got)
			}

			setConfig(t, s, "user.signingkey", "ABCD1234")
			if _, err := s.Signer(SignOptions{}); err != nil {
				t.Fatal(err)
			}
			write(t, s, "README.md", "again\n")
			signer, _ = s.Signer(SignOptions{Key: "EEEE"})
			if _, err := s.CommitAll("Signed with -S's key", signer); err != nil {
				t.Fatal(err)
			}
			if got, _ := os.ReadFile(args); !strings.HasSuffix(strings.TrimSpace(string(got)), "-bsau EEEE") {
				t.Errorf("gpg args %q, want -S's key", got)
			}
			no := false
			if signer, err := s.Signer(SignOptions{Sign: &no}); err != nil || signer != nil {
				t.Errorf("--no-gpg-sign: %v, %v; want no signer", signer, err)
			}
		})
	}
}

func TestSignerRefuses(t *testing.T) {
	isolate(t)
	s := commitRepo(t)
	yes := true
	setConfig(t, s, "gpg.format", "ssh")
	if _, err := s.Signer(SignOptions{Sign: &yes}); err == nil || !strings.Contains(err.Error(), "only signs with openpgp") {
		t.Errorf("gpg.format ssh: %v", err)
	}
	setConfig(t, s, "gpg.format", "openpgp", "gpg.program", filepath.Join(t.TempDir(), "nope"))
	if _, err := s.Signer(SignOptions{Sign: &yes}); err == nil || !strings.Contains(err.Error(), "--no-gpg-sign") {
		t.Errorf("missing gpg.program: %v", err)
	}
	// gpg.openpgp.program wins over gpg.program, as in git.
	program, _ := fakeGPG(t, false)
	setConfig(t, s, "gpg.openpgp.program", program, "user.signingkey", "nokey")
	signer, err := s.Signer(SignOptions{Sign: &yes})
	if err != nil {
		t.Fatal(err)
	}
	write(t, s, "README.md", "unsigned\n")
	_, err = s.CommitAll("Can't sign", signer)
	if err == nil || !strings.Contains(err.Error(), `No secret key`) || strings.Contains(err.Error(), "[GNUPG:]") {
		t.Errorf("failed signing: %v", err)
	}
	if sig := headSignature(t, s); sig != "" {
		t.Error("HEAD moved to a commit when signing failed")
	}
}

// TestSignerWithGPG signs with a real gpg and key, and checks the signature.
func TestSignerWithGPG(t *testing.T) {
	isolate(t)
	gpg, err := exec.LookPath("gpg")
	if err != nil {
		t.Skip("no gpg")
	}
	// A short GNUPGHOME: gpg-agent's socket path has a length limit.
	home, err := os.MkdirTemp("", "gpg")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(home, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GNUPGHOME", home)
	t.Cleanup(func() {
		_ = exec.Command("gpgconf", "--kill", "gpg-agent").Run()
		_ = os.RemoveAll(home)
	})
	if out, err := exec.Command(gpg, "--batch", "--passphrase", "", "--quick-gen-key",
		"Signer <signer@example.com>", "ed25519", "sign", "never").CombinedOutput(); err != nil {
		t.Skipf("gpg can't make a key here: %v: %s", err, out)
	}
	public, err := exec.Command(gpg, "--armor", "--export", "signer@example.com").Output()
	if err != nil {
		t.Fatal(err)
	}
	s := commitRepo(t)
	setConfig(t, s, "commit.gpgsign", "true", "user.signingkey", "signer@example.com")
	signer, err := s.Signer(SignOptions{})
	if err != nil {
		t.Fatal(err)
	}
	write(t, s, "README.md", "really signed\n")
	if _, err := s.CommitAll("Really signed", signer); err != nil {
		t.Fatal(err)
	}
	head, _ := s.Repo.Head()
	c, err := s.Repo.CommitObject(head.Hash())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.Verify(string(public)); err != nil {
		t.Errorf("the signature doesn't verify: %v", err)
	}
}
