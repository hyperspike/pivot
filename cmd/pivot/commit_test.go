package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	gogit "github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/spf13/pflag"
	"go.uber.org/zap"

	"hyperspike.io/pivot/internal/git"
)

// mainBranch is the infra repo's main branch, and testAdmin and testPass
// the forge admin's credentials.
var mainBranch = plumbing.Main.Short()

const testAdmin, testPass = "pivot", "secret"

// fakeForge is the forge's infra repo, a bare repo, and its pull request
// API, which keeps the pull requests opened through it.
type fakeForge struct {
	bare  string
	srv   *httptest.Server
	mu    sync.Mutex
	pulls []pull
	posts int
	calls int
}

func newFakeForge(t *testing.T) *fakeForge {
	t.Helper()
	f := &fakeForge{bare: t.TempDir()}
	if _, err := gogit.PlainInit(f.bare, true); err != nil {
		t.Fatal(err)
	}
	f.srv = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.calls++
		if u, p, ok := r.BasicAuth(); !ok || u != testAdmin || p != testPass {
			http.Error(w, `{"message":"unauthorized"}`, http.StatusUnauthorized)
			return
		}
		if r.URL.Path != "/api/v1/repos/infra/infra/pulls" {
			http.NotFound(w, r)
			return
		}
		switch r.Method {
		case http.MethodGet:
			_ = json.NewEncoder(w).Encode(f.pulls)
		case http.MethodPost:
			f.posts++
			var req map[string]string
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req["base"] != mainBranch || req["title"] == "" {
				http.Error(w, `{"message":"bad request"}`, http.StatusUnprocessableEntity)
				return
			}
			var p pull
			p.Number = len(f.pulls) + 1
			p.HTMLURL = fmt.Sprintf("https://git.local.net/infra/infra/pulls/%d", p.Number)
			p.Head.Ref, p.Base.Ref = req["head"], req["base"]
			f.pulls = append(f.pulls, p)
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(p)
		}
	}))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeForge) connect() (*forgeRemote, func(), error) {
	return &forgeRemote{repoURL: f.bare, apiURL: f.srv.URL + "/api/v1", client: f.srv.Client(),
		user: testAdmin, pass: testPass}, func() {}, nil
}

// commitRepo is an infra repo as pivot run leaves it, with main pushed to
// forge.
func commitRepo(t *testing.T, forge *fakeForge) (string, *git.Spool) {
	t.Helper()
	isolateGit(t)
	dir, repo := appRepo(t, false)
	if err := repo.AddRemote(localRemote, "https://localhost:3000/infra/infra.git"); err != nil {
		t.Fatal(err)
	}
	if err := repo.PushBranch(localRemote, forge.bare, mainBranch, "", "", nil); err != nil {
		t.Fatal(err)
	}
	return dir, repo
}

// isolateGit keeps the user's own git config, commit.gpgsign say, and
// GnuPG home out of a test.
func isolateGit(t *testing.T) {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	t.Setenv("GIT_CONFIG_GLOBAL", filepath.Join(home, ".gitconfig"))
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("GNUPGHOME", filepath.Join(home, "gnupg"))
}

// useGPG sets gpg.program in dir's repo to a script that signs, or, if not
// ok, fails as gpg does without the key.
func useGPG(t *testing.T, repo *git.Spool, ok bool) {
	t.Helper()
	program := filepath.Join(t.TempDir(), "gpg")
	body := "#!/bin/sh\ncat > /dev/null\n"
	if ok {
		body += "echo '[GNUPG:] SIG_CREATED D 22 8 00 1 X' >&2\necho FAKE-SIGNATURE\n"
	} else {
		body += "echo 'gpg: No secret key' >&2\nexit 2\n"
	}
	if err := os.WriteFile(program, []byte(body), 0o700); err != nil { // #nosec G306 -- it's run
		t.Fatal(err)
	}
	cfg, err := repo.Repo.Config()
	if err != nil {
		t.Fatal(err)
	}
	cfg.Raw.Section("gpg").SetOption("program", program)
	cfg.Raw.Section("user").SetOption("signingkey", "ABCD")
	if err := repo.Repo.SetConfig(cfg); err != nil {
		t.Fatal(err)
	}
}

func writeFile(t *testing.T, dir, name, content string) {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func remoteHas(t *testing.T, bare, branch string, repo *git.Spool) {
	t.Helper()
	r, err := gogit.PlainOpen(bare)
	if err != nil {
		t.Fatal(err)
	}
	theirs, err := r.Reference(plumbing.NewBranchReferenceName(branch), true)
	if err != nil {
		t.Fatalf("the forge has no %s: %v", branch, err)
	}
	ours, err := repo.Repo.Reference(plumbing.NewBranchReferenceName(branch), true)
	if err != nil {
		t.Fatal(err)
	}
	if theirs.Hash() != ours.Hash() {
		t.Errorf("the forge's %s is %s, ours %s", branch, theirs.Hash(), ours.Hash())
	}
}

func TestCommitFromMain(t *testing.T) {
	forge := newFakeForge(t)
	dir, repo := commitRepo(t, forge)
	log := zap.NewNop().Sugar()
	writeFile(t, dir, "shop/deploy.yaml", "kind: Deployment\n")

	var out bytes.Buffer
	o := commitOptions{dir: dir, message: "Add the shop's Deployment!", connect: forge.connect}
	if err := commitInfra(context.Background(), log, &out, o); err != nil {
		t.Fatal(err)
	}
	const branch = "add-the-shop-s-deployment"
	if b, _ := repo.Branch(); b != branch {
		t.Errorf("checked out %s, want %s", b, branch)
	}
	remoteHas(t, forge.bare, branch, repo)
	if forge.posts != 1 || forge.pulls[0].Head.Ref != branch {
		t.Errorf("pull requests %+v after %d POSTs", forge.pulls, forge.posts)
	}
	for _, want := range []string{"Committed to " + branch + ": shop/deploy.yaml", "Opened pull request #1",
		"https://git.local.net/infra/infra/pulls/1"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("output lacks %q:\n%s", want, out.String())
		}
	}

	// Again, on the branch: one more commit, and the same pull request.
	writeFile(t, dir, "shop/svc.yaml", "kind: Service\n")
	out.Reset()
	o.message = "Add its Service"
	if err := commitInfra(context.Background(), log, &out, o); err != nil {
		t.Fatal(err)
	}
	remoteHas(t, forge.bare, branch, repo)
	if forge.posts != 1 || !strings.Contains(out.String(), "#1 was open already") {
		t.Errorf("%d POSTs, output:\n%s", forge.posts, out.String())
	}
}

func TestCommitExistingBranch(t *testing.T) {
	forge := newFakeForge(t)
	dir, repo := commitRepo(t, forge)
	// As pivot upgrade and pivot app add leave it: committed to a branch,
	// main checked out.
	if err := onBranch(repo, "app-shop", func() error {
		return repo.Commit("Add the shop", map[string][]byte{"shop/ns.yaml": []byte("kind: Namespace\n")})
	}); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	o := commitOptions{dir: dir, branch: "app-shop", title: "The shop", noPR: true, connect: forge.connect}
	if err := commitInfra(context.Background(), zap.NewNop().Sugar(), &out, o); err != nil {
		t.Fatal(err)
	}
	remoteHas(t, forge.bare, "app-shop", repo)
	if b, _ := repo.Branch(); b != mainBranch {
		t.Errorf("checked out %s, want main", b)
	}
	if forge.calls != 0 {
		t.Errorf("--no-pr called the API %d times", forge.calls)
	}
}

func TestCommitRefuses(t *testing.T) {
	forge := newFakeForge(t)
	dir, repo := commitRepo(t, forge)
	log := zap.NewNop().Sugar()
	run := func(o commitOptions) error {
		o.dir, o.connect = dir, forge.connect
		return commitInfra(context.Background(), log, &bytes.Buffer{}, o)
	}
	if err := run(commitOptions{message: "x"}); err == nil || !strings.Contains(err.Error(), "nothing to commit on main") {
		t.Errorf("clean main: %v", err)
	}
	if err := run(commitOptions{branch: "nope"}); err == nil || !strings.Contains(err.Error(), "no branch nope") {
		t.Errorf("missing branch: %v", err)
	}
	writeFile(t, dir, "shop/deploy.yaml", "kind: Deployment\n")
	if err := run(commitOptions{}); err == nil || !strings.Contains(err.Error(), "pass -m") {
		t.Errorf("no message: %v", err)
	}
	if err := run(commitOptions{message: "!!!"}); err == nil || !strings.Contains(err.Error(), "pass --branch") {
		t.Errorf("message without a branch name: %v", err)
	}
	if b, _ := repo.Branch(); b != mainBranch {
		t.Errorf("checked out %s after refusing, want main", b)
	}
	if changes, _ := repo.Changes(); len(changes) != 1 {
		t.Errorf("changes %v after refusing, want shop/deploy.yaml still there", changes)
	}
	if forge.calls != 0 {
		t.Errorf("refusals called the API %d times", forge.calls)
	}
}

func TestBranchName(t *testing.T) {
	for msg, want := range map[string]string{
		"Add the shop\n\nbody":    "add-the-shop",
		"  Bump Argo CD to v3.7 ": "bump-argo-cd-to-v3-7",
		"!!!":                     "",
		strings.Repeat("ab ", 30): strings.TrimRight(strings.Repeat("ab-", 17), "-"),
	} {
		if got := branchName(msg); got != want {
			t.Errorf("branchName(%q) = %q, want %q", msg, got, want)
		}
	}
}

func TestCommitSigned(t *testing.T) {
	forge := newFakeForge(t)
	dir, repo := commitRepo(t, forge)
	log := zap.NewNop().Sugar()
	yes := true

	// Signing fails: nothing's committed, and main and the changes are
	// as they were.
	useGPG(t, repo, false)
	writeFile(t, dir, "shop/deploy.yaml", "kind: Deployment\n")
	o := commitOptions{dir: dir, message: "Add the shop", noPR: true, sign: git.SignOptions{Sign: &yes},
		connect: forge.connect}
	err := commitInfra(context.Background(), log, &bytes.Buffer{}, o)
	if err == nil || !strings.Contains(err.Error(), "No secret key") {
		t.Fatalf("failed signing: %v", err)
	}
	if b, _ := repo.Branch(); b != mainBranch {
		t.Errorf("checked out %s after failing, want main", b)
	}
	if ok, _ := repo.HasBranch("add-the-shop"); ok {
		t.Error("the branch is left after failing")
	}
	if changes, _ := repo.Changes(); strings.Join(changes, " ") != "shop/deploy.yaml" {
		t.Errorf("changes %v after failing", changes)
	}

	useGPG(t, repo, true)
	var out bytes.Buffer
	if err := commitInfra(context.Background(), log, &out, o); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "Committed to add-the-shop, signed:") {
		t.Errorf("output:\n%s", out.String())
	}
	head, _ := repo.Repo.Head()
	c, err := repo.Repo.CommitObject(head.Hash())
	if err != nil || strings.TrimSpace(c.PGPSignature) != "FAKE-SIGNATURE" {
		t.Errorf("signature %q, %v", c.PGPSignature, err)
	}
	remoteHas(t, forge.bare, "add-the-shop", repo)
}

func TestSignOptions(t *testing.T) {
	for _, tc := range []struct {
		args      []string
		sign, err bool
		set       bool
		key       string
	}{
		{args: nil},
		{args: []string{"-S"}, set: true, sign: true},
		{args: []string{"--gpg-sign=ABCD"}, set: true, sign: true, key: "ABCD"},
		{args: []string{"-S=ABCD"}, set: true, sign: true, key: "ABCD"},
		{args: []string{"--no-gpg-sign"}, set: true},
		{args: []string{"-S", "--no-gpg-sign"}, err: true},
	} {
		cmd := *commitCmd
		cmd.ResetFlags()
		cmd.Flags().AddFlagSet(commitCmd.Flags())
		cmd.Flags().VisitAll(func(f *pflag.Flag) { f.Changed = false; _ = f.Value.Set(f.DefValue) })
		if err := cmd.ParseFlags(tc.args); err != nil {
			t.Fatalf("%v: %v", tc.args, err)
		}
		o, err := signOptions(&cmd)
		if (err != nil) != tc.err {
			t.Errorf("%v: error %v", tc.args, err)
			continue
		}
		if tc.err {
			continue
		}
		if (o.Sign != nil) != tc.set || (o.Sign != nil && *o.Sign != tc.sign) || o.Key != tc.key {
			t.Errorf("%v: %+v", tc.args, o)
		}
	}
}
