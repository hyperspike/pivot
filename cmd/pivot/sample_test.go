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
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"hyperspike.io/pivot/internal/git"
	"hyperspike.io/pivot/internal/kubernetes"
)

// teamRead is the permission of a team that only reads.
const teamRead = "read"

// sampleForge is a forge's file as pivot run --actions leaves it, cut down
// to what --sample reads; runner false leaves out the Runner.
func sampleForge(runner bool) string {
	s := `apiVersion: hyperspike.io/v1
kind: Forge
metadata:
  name: forgejo
spec:
  image: codeberg.org/forgejo/forgejo:17.0.4
  ingress:
    host: git.local.net
---
apiVersion: hyperspike.io/v1
kind: Org
metadata:
  name: infra
spec:
  teams:
  - name: readers
    permission: read
    includeAllRepos: true
    members:
    - argocd-reader
`
	if runner {
		s += "---\napiVersion: hyperspike.io/v1\nkind: Runner\nmetadata:\n  name: runner\nspec:\n  org:\n    name: infra\n"
	}
	return s
}

// sampleRepo is appRepo with a forge's directory.
func sampleRepo(t *testing.T, runner bool) (string, *git.Spool) {
	t.Helper()
	dir, repo := appRepo(t, false)
	if err := repo.Commit("the forge", map[string][]byte{
		"forgejo/forgejo.yaml":       []byte(sampleForge(runner)),
		"forgejo/kustomization.yaml": []byte("namespace: pivot\nresources:\n- forgejo.yaml\n"),
	}); err != nil {
		t.Fatal(err)
	}
	return dir, repo
}

// shopBranch is the branch the sample tests add shop on.
const shopBranch = "app-" + shop

func TestAddSampleApp(t *testing.T) {
	dir, repo := sampleRepo(t, true)
	source := filepath.Join(t.TempDir(), shop)
	var pulls []string
	o := appOptions{dir: dir, branch: shopBranch, sample: true, sourceDir: source,
		app:        git.App{Name: shop, Namespace: shop},
		repoSecret: func(string) error { return nil },
		pullSecret: func(ns, remote string) error { pulls = append(pulls, ns+" "+remote); return nil }}
	var out bytes.Buffer
	if err := addApp(context.Background(), zap.NewNop().Sugar(), &out, o); err != nil {
		t.Fatal(err)
	}
	if strings.Join(pulls, ",") != "shop git.local.net" {
		t.Errorf("pull Secrets made for %v, want shop git.local.net", pulls)
	}
	if !strings.Contains(out.String(), "git -C "+source+" push local main") {
		t.Errorf("report:\n%s", out.String())
	}
	head, err := repo.Repo.Reference("refs/heads/app-shop", true)
	if err != nil {
		t.Fatal(err)
	}
	commit, err := repo.Repo.CommitObject(head.Hash())
	if err != nil {
		t.Fatal(err)
	}
	read := func(file string) string {
		t.Helper()
		f, err := commit.File(file)
		if err != nil {
			t.Fatalf("%s on app-shop: %v", file, err)
		}
		s, err := f.Contents()
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	// The bot is a packager, and nothing else; the readers are as
	// they were.
	org := objectNamed(t, read("forgejo/forgejo.yaml"), "Org", "infra")
	teams, _, _ := unstructured.NestedSlice(org.Object, "spec", "teams")
	if len(teams) != 2 {
		t.Fatalf("teams = %v, want readers and %s", teams, kubernetes.PackagersTeam)
	}
	packagers := teams[1].(map[string]interface{})
	if packagers["name"] != kubernetes.PackagersTeam || packagers["includeAllRepos"] != false ||
		packagers["permission"] != teamRead {
		t.Errorf("packagers team = %v", packagers)
	}
	if m := packagers["members"].([]interface{}); len(m) != 1 || m[0] != "shop-ci" {
		t.Errorf("packagers = %v, want [shop-ci]", m)
	}
	if !strings.Contains(read("forgejo/kustomization.yaml"), "- shop-repo.yaml") {
		t.Errorf("forgejo/kustomization.yaml doesn't list shop-repo.yaml:\n%s", read("forgejo/kustomization.yaml"))
	}
	bot := objectNamed(t, read("forgejo/shop-repo.yaml"), "User", "shop-ci")
	if b, _, _ := unstructured.NestedBool(bot.Object, "spec", "bot"); !b {
		t.Error("shop-ci isn't a bot")
	}
	srcRepo := objectNamed(t, read("forgejo/shop-repo.yaml"), "Repo", shop)
	if org, _, _ := unstructured.NestedString(srcRepo.Object, "spec", "org", "name"); org != "infra" {
		t.Errorf("source repo's org = %q", org)
	}
	deploy := objectNamed(t, read("shop/deployment.yaml"), "Deployment", shop)
	containers, _, _ := unstructured.NestedSlice(deploy.Object, "spec", "template", "spec", "containers")
	if img := containers[0].(map[string]interface{})["image"]; img != "git.local.net/infra/shop:main" {
		t.Errorf("image = %v", img)
	}
	for _, f := range []string{"deployment.yaml", "service.yaml"} {
		if !strings.Contains(read("shop/kustomization.yaml"), "- "+f) {
			t.Errorf("shop/kustomization.yaml doesn't list %s", f)
		}
	}
	// The source, with Forgejo's workflows directory, ready to push.
	if _, err := os.Stat(filepath.Join(source, ".forgejo/workflows/build.yaml")); err != nil {
		t.Error(err)
	}
	src, err := git.OpenRepo(context.Background(), zap.NewNop().Sugar(), source)
	if err != nil {
		t.Fatal(err)
	}
	r, err := src.Repo.Remote("local")
	if err != nil || r.Config().URLs[0] != "https://localhost:3000/infra/shop.git" {
		t.Errorf("remote local = %v, %v", r, err)
	}
}

// --sample needs runners, and leaves the repo alone without them.
func TestAddSampleAppNeedsRunner(t *testing.T) {
	dir, repo := sampleRepo(t, false)
	o := appOptions{dir: dir, branch: shopBranch, sample: true, sourceDir: filepath.Join(t.TempDir(), shop),
		app: git.App{Name: shop, Namespace: shop}}
	err := addApp(context.Background(), zap.NewNop().Sugar(), &bytes.Buffer{}, o)
	if err == nil || !strings.Contains(err.Error(), "pivot run --actions") {
		t.Fatalf("err = %v, want one about --actions", err)
	}
	if err := repo.CanBranch("app-shop"); err != nil {
		t.Errorf("branch app-shop made: %v", err)
	}
}

func TestAddSampleAppNamedInfra(t *testing.T) {
	dir, _ := sampleRepo(t, true)
	o := appOptions{dir: dir, branch: "app-infra", sample: true, sourceDir: filepath.Join(t.TempDir(), "infra"),
		app: git.App{Name: "infra", Namespace: "infra"}}
	if err := addApp(context.Background(), zap.NewNop().Sugar(), &bytes.Buffer{}, o); !errors.Is(err, git.ErrNotApp) {
		t.Fatalf("err = %v, want ErrNotApp", err)
	}
}

// objectNamed returns the object of kind and name in the YAML documents.
func objectNamed(t *testing.T, docs, kind, name string) unstructured.Unstructured {
	t.Helper()
	objs, err := manifestObjects([]byte(docs))
	if err != nil {
		t.Fatal(err)
	}
	for _, o := range objs {
		if o.GetKind() == kind && o.GetName() == name {
			return o
		}
	}
	t.Fatalf("no %s %s in:\n%s", kind, name, docs)
	return unstructured.Unstructured{}
}
