package main

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"go.uber.org/zap"

	"hyperspike.io/pivot/internal/git"
)

// shop is the app the tests add.
const shop = "shop"

// appRepo is an infra repo as pivot run leaves it, from
// internal/git/testdata/init.yaml, with OpenBao's Vault if vault.
func appRepo(t *testing.T, vault bool) (string, *git.Spool) {
	t.Helper()
	log := zap.NewNop().Sugar()
	dir := filepath.Join(t.TempDir(), "infra")
	if _, err := git.CreateRepo(context.Background(), log, dir, git.DefaultVersions); err != nil {
		t.Fatal(err)
	}
	initYAML, err := os.ReadFile("../../internal/git/testdata/init.yaml")
	if err != nil {
		t.Fatal(err)
	}
	files := map[string][]byte{git.InitFile: initYAML}
	if vault {
		files[git.OpenBaoFile] = []byte("apiVersion: vault.banzaicloud.com/v1alpha1\nkind: Vault\n" +
			"metadata:\n  name: openbao\n  namespace: openbao\nspec:\n  caNamespaces:\n  - cert-manager\n")
	}
	repo, err := git.OpenRepo(context.Background(), log, dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := repo.Commit("as pivot run leaves it", files); err != nil {
		t.Fatal(err)
	}
	return dir, repo
}

func TestAddApp(t *testing.T) {
	dir, repo := appRepo(t, true)
	var projects []string
	o := appOptions{dir: dir, branch: "app-shop", secrets: true, app: git.App{Name: shop, Namespace: shop},
		repoSecret: func(p string) error { projects = append(projects, p); return nil }}
	var out bytes.Buffer
	if err := addApp(context.Background(), zap.NewNop().Sugar(), &out, o); err != nil {
		t.Fatal(err)
	}
	if strings.Join(projects, " ") != git.AppsProject {
		t.Errorf("repo credentials made for %v, want %s", projects, git.AppsProject)
	}
	if !strings.Contains(out.String(), "git -C "+dir+" push local app-shop") {
		t.Errorf("report:\n%s", out.String())
	}
	// main is checked out again, unchanged; the branch has the app.
	if _, err := os.Stat(filepath.Join(dir, shop)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("shop/ is on main: %v", err)
	}
	if err := repo.CanBranch("app-shop"); !errors.Is(err, git.ErrBranchExists) {
		t.Fatalf("no branch app-shop: %v", err)
	}
	head, err := repo.Repo.Reference("refs/heads/app-shop", true)
	if err != nil {
		t.Fatal(err)
	}
	commit, err := repo.Repo.CommitObject(head.Hash())
	if err != nil {
		t.Fatal(err)
	}
	stats, err := commit.Stats()
	if err != nil {
		t.Fatal(err)
	}
	changed := make([]string, 0, len(stats))
	for _, s := range stats {
		changed = append(changed, s.Name)
	}
	want := []string{git.InitFile, git.OpenBaoFile, "shop/kustomization.yaml", "shop/namespace.yaml", "shop/secrets.yaml"}
	if strings.Join(changed, " ") != strings.Join(want, " ") {
		t.Errorf("committed %v, want %v", changed, want)
	}
}

func TestAddAppDryRun(t *testing.T) {
	dir, repo := appRepo(t, false)
	var out bytes.Buffer
	o := appOptions{dir: dir, branch: "app-shop", dryRun: true, app: git.App{Name: shop, Namespace: shop}}
	if err := addApp(context.Background(), zap.NewNop().Sugar(), &out, o); err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{"# init/init.yaml", "# shop/kustomization.yaml", "# shop/namespace.yaml"} {
		if !strings.Contains(out.String(), f) {
			t.Errorf("no %s in:\n%s", f, out.String())
		}
	}
	if err := repo.CanBranch("app-shop"); err != nil {
		t.Errorf("a dry run made a branch: %v", err)
	}
}

func TestAddAppRefuses(t *testing.T) {
	dir, _ := appRepo(t, false)
	log := zap.NewNop().Sugar()
	for name, o := range map[string]appOptions{
		"secrets without OpenBao": {secrets: true, app: git.App{Name: shop, Namespace: shop}},
		"pivot's namespace":       {app: git.App{Name: shop, Namespace: "argocd"}},
		"an Application already":  {app: git.App{Name: "gitea", Namespace: "gitea-2"}},
		"a bad name":              {app: git.App{Name: "Shop", Namespace: shop}},
		"a component's directory": {app: git.App{Name: "gatekeeper", Namespace: "gk-app"}},
	} {
		o.dir, o.branch = dir, "app-"+strings.ToLower(o.app.Name)
		if err := addApp(context.Background(), log, &bytes.Buffer{}, o); err == nil {
			t.Errorf("%s: want an error", name)
		}
	}
	// A directory that's there already, though no Application syncs it.
	if err := os.Mkdir(filepath.Join(dir, "notes"), 0o750); err != nil {
		t.Fatal(err)
	}
	o := appOptions{dir: dir, branch: "app-notes", app: git.App{Name: "notes", Namespace: "notes"}}
	if err := addApp(context.Background(), log, &bytes.Buffer{}, o); !errors.Is(err, git.ErrNotApp) {
		t.Errorf("existing directory: %v, want ErrNotApp", err)
	}
}

// If the apps AppProject can't be given the repo's credentials, nothing is
// committed: its Applications couldn't pull the app.
func TestAddAppNoCredentials(t *testing.T) {
	dir, repo := appRepo(t, false)
	o := appOptions{dir: dir, branch: "app-shop", app: git.App{Name: shop, Namespace: shop},
		repoSecret: func(string) error { return errors.New("no cluster") }}
	if err := addApp(context.Background(), zap.NewNop().Sugar(), &bytes.Buffer{}, o); err == nil ||
		!strings.Contains(err.Error(), "no cluster") {
		t.Errorf("addApp = %v, want the credentials' error", err)
	}
	if err := repo.CanBranch("app-shop"); err != nil {
		t.Errorf("a branch was made: %v", err)
	}
}
