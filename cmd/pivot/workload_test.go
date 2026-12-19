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

	"hyperspike.io/pivot/internal/git"
	"hyperspike.io/pivot/internal/kubernetes"
)

// hubRepo makes an infra repo as pivot run does for a hub, as far as
// pivot workload add reads it.
func hubRepo(t *testing.T, host string) string {
	t.Helper()
	ctx, log := context.Background(), zap.NewNop().Sugar()
	dir := filepath.Join(t.TempDir(), "infra")
	repo, err := git.CreateRepo(ctx, log, dir, git.DefaultVersions)
	if err != nil {
		t.Fatal(err)
	}
	k8s, err := kubernetes.NewK8s(ctx, log, "", "", true)
	if err != nil {
		t.Fatal(err)
	}
	if err := k8s.CreateGitea(kubernetes.Gitea, "dan", "p", "r", "git.example.com", false); err != nil {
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
	if err := os.MkdirAll(filepath.Join(dir, "gitea"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := k8s.WriteGiteaToFile(filepath.Join(dir, giteaFile)); err != nil {
		t.Fatal(err)
	}
	if err := repo.AddExisting(giteaFile); err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestAddWorkload(t *testing.T) {
	ctx, log := context.Background(), zap.NewNop().Sugar()
	dir := hubRepo(t, "workloads.example.com")
	var out bytes.Buffer
	if err := addWorkload(ctx, log, &out, "prod-use1", dir, ""); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"https://workloads.example.com/workloads/prod-use1.git", "workloads/prod-use1-git"} {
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
	if body, err := k.Contents(); err != nil || !strings.Contains(body, "prod-use1/git.yaml") ||
		!strings.Contains(body, "workloads.yaml") {
		t.Errorf("kustomization (%v):\n%s", err, body)
	}
	if _, err := commit.File("workloads/prod-use1/git.yaml"); err != nil {
		t.Error(err)
	}
	// Once more: the branch is there.
	if err := addWorkload(ctx, log, &out, "prod-use1", dir, ""); !errors.Is(err, git.ErrBranchExists) {
		t.Errorf("got %v, want ErrBranchExists", err)
	}
}

func TestAddWorkloadNotAHub(t *testing.T) {
	err := addWorkload(context.Background(), zap.NewNop().Sugar(), &bytes.Buffer{}, "prod-use1", hubRepo(t, ""), "")
	if !errors.Is(err, errNoWorkloadGit) {
		t.Errorf("got %v, want errNoWorkloadGit", err)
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
