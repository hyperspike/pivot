package main

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/spf13/viper"
	"go.uber.org/zap"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"hyperspike.io/pivot/internal/git"
	"hyperspike.io/pivot/internal/kubernetes"
)

// layouts are the infra repos pivot workload add and pivot upgrade must
// work with: the Forge pivot run makes now, forgejo or gitea, and the one
// pivot v0.6.0 made, named gitea whatever ran and without ForgeLabel. The
// last is testdata/v0.6.0/gitea.yaml, from pivot v0.6.0's
// pivot run --dry-run --crucible, whose workload host is workloads.local.net.
var layouts = []string{kubernetes.Forgejo.Name(), kubernetes.Gitea.Name(), layoutV060}

// layoutV060 is the layout of an infra repo pivot v0.6.0 made.
const layoutV060 = "v0.6.0"

// legacyForgeFile is the Forge pivot v0.6.0 committed.
const legacyForgeFile = "testdata/v0.6.0/gitea.yaml"

// hubRepo makes an infra repo as pivot run does for a hub, as far as
// pivot workload add reads it, with the Forge of layout, and returns its
// directory.
func hubRepo(t *testing.T, host, layout string) string {
	t.Helper()
	ctx, log := context.Background(), zap.NewNop().Sugar()
	dir := filepath.Join(t.TempDir(), "infra")
	repo, err := git.CreateRepo(ctx, log, dir, git.DefaultVersions)
	if err != nil {
		t.Fatal(err)
	}
	if layout == layoutV060 {
		if host != "workloads.local.net" {
			t.Fatalf("pivot v0.6.0's repo serves workloads.local.net, not %s", host)
		}
		ns := []byte("---\napiVersion: v1\nkind: Namespace\nmetadata:\n  name: workloads\n")
		if err := repo.AddDirectory(kubernetes.Workloads, kubernetes.Workloads, "workloads.yaml", ns); err != nil {
			t.Fatal(err)
		}
		commitFile(t, repo, kubernetes.ForgeFile(kubernetes.GITEA), readFile(t, legacyForgeFile))
		return dir
	}
	forge, err := kubernetes.ParseForge(layout)
	if err != nil {
		t.Fatal(err)
	}
	k8s, err := kubernetes.NewK8s(ctx, log, "", "", true)
	if err != nil {
		t.Fatal(err)
	}
	if err := k8s.UseForge(forge.Name()); err != nil {
		t.Fatal(err)
	}
	if err := k8s.CreateGitea(forge, "dan", "p", "r", "git.example.com", false); err != nil {
		t.Fatal(err)
	}
	if host != "" {
		if err := k8s.CreateWorkloadGit(kubernetes.WorkloadGit{Host: host}, "dan", "r", []byte("CA")); err != nil {
			t.Fatal(err)
		}
		y, err := k8s.WorkloadsYAML()
		if err != nil {
			t.Fatal(err)
		}
		if err := repo.AddDirectory(kubernetes.Workloads, kubernetes.Workloads, "workloads.yaml", y); err != nil {
			t.Fatal(err)
		}
	}
	file := kubernetes.ForgeFile(forge.Name())
	if err := k8s.WriteGiteaToFile(filepath.Join(dir, file)); err != nil {
		t.Fatal(err)
	}
	if err := repo.AddExisting(file); err != nil {
		t.Fatal(err)
	}
	return dir
}

func readFile(t *testing.T, file string) []byte {
	t.Helper()
	data, err := os.ReadFile(filepath.Clean(file))
	if err != nil {
		t.Fatal(err)
	}
	return data
}

// commitFile writes data to file in repo and commits it.
func commitFile(t *testing.T, repo *git.Spool, file string, data []byte) {
	t.Helper()
	path := filepath.Join(repo.Path, file)
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := repo.AddExisting(file); err != nil {
		t.Fatal(err)
	}
}

func TestAddWorkload(t *testing.T) {
	for _, layout := range layouts {
		t.Run(layout, func(t *testing.T) { testAddWorkload(t, layout) })
	}
}

func testAddWorkload(t *testing.T, layout string) {
	ctx, log := context.Background(), zap.NewNop().Sugar()
	host := "workloads.example.com"
	if layout == layoutV060 {
		host = "workloads.local.net"
	}
	dir := hubRepo(t, host, layout)
	var out bytes.Buffer
	if err := addWorkload(ctx, log, &out, "prod-use1", dir, ""); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"https://" + host + "/workloads/prod-use1.git", "workloads/prod-use1-git"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("the output doesn't name %s:\n%s", want, out.String())
		}
	}
	// On a branch: main is as it was.
	file := filepath.Join(dir, "workloads", "prod-use1", "git.yaml")
	if _, err := os.Stat(file); !os.IsNotExist(err) {
		t.Errorf("main has the workload already: %v", err)
	}
	repo, err := git.OpenRepo(ctx, log, dir)
	if err != nil {
		t.Fatal(err)
	}
	ref, err := repo.Repo.Reference("refs/heads/pivot-workload-prod-use1", true)
	if err != nil {
		t.Fatal(err)
	}
	commit, err := repo.Repo.CommitObject(ref.Hash())
	if err != nil {
		t.Fatal(err)
	}
	k, err := commit.File("workloads/kustomization.yaml")
	if err != nil {
		t.Fatal(err)
	}
	if body, err := k.Contents(); err != nil || !strings.Contains(body, "prod-use1/git.yaml") {
		t.Errorf("kustomization (%v):\n%s", err, body)
	}
	f, err := commit.File("workloads/prod-use1/git.yaml")
	if err != nil {
		t.Fatal(err)
	}
	body, err := f.Contents()
	if err != nil {
		t.Fatal(err)
	}
	// The user and the repo are the Forge's: forgejo, or gitea as before.
	wantForge := layout
	if layout == layoutV060 {
		wantForge = kubernetes.GITEA
	}
	objs, err := manifestObjects([]byte(body))
	if err != nil {
		t.Fatal(err)
	}
	for _, o := range objs {
		ref := "spec.instance"
		instance, _, _ := unstructured.NestedString(o.Object, "spec", "instance", "name")
		if o.GetKind() == "Repo" {
			ref = "spec.org"
			instance, _, _ = unstructured.NestedString(o.Object, "spec", "org", "name")
			if instance != kubernetes.Workloads {
				t.Errorf("%s %s: %s = %q", o.GetKind(), o.GetName(), ref, instance)
			}
			continue
		}
		if instance != wantForge {
			t.Errorf("%s %s: %s = %q, want %q", o.GetKind(), o.GetName(), ref, instance, wantForge)
		}
	}
	// Once more: the branch is there.
	if err := addWorkload(ctx, log, &out, "prod-use1", dir, ""); !errors.Is(err, git.ErrBranchExists) {
		t.Errorf("got %v, want ErrBranchExists", err)
	}
}

func TestAddWorkloadNotAHub(t *testing.T) {
	for _, layout := range layouts[:2] {
		dir := hubRepo(t, "", layout)
		err := addWorkload(context.Background(), zap.NewNop().Sugar(), &bytes.Buffer{}, "prod-use1", dir, "")
		if !errors.Is(err, errNoWorkloadGit) {
			t.Errorf("%s: got %v, want errNoWorkloadGit", layout, err)
		}
	}
}

func TestWorkloadGitFlags(t *testing.T) {
	t.Cleanup(viper.Reset)
	viper.Set("PIVOT_WORKLOAD_GIT_HOST", "w.example.com")
	viper.Set("PIVOT_WORKLOAD_ALLOW_FROM", " 192.0.2.0/24, ,198.51.100.7")
	want := kubernetes.WorkloadGit{Host: "w.example.com", AllowFrom: []string{"192.0.2.0/24", "198.51.100.7"}}
	if got := workloadGit(); !reflect.DeepEqual(got, want) {
		t.Errorf("got %+v", got)
	}
}
