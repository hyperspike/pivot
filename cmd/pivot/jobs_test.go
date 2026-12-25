package main

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	gogit "github.com/go-git/go-git/v5"
	"go.uber.org/zap"

	"hyperspike.io/pivot/internal/chart"
	"hyperspike.io/pivot/internal/git"
	"hyperspike.io/pivot/internal/kubernetes"
)

// jobInstaller is a dry-run installer, with its repo in dir, whose jobs
// run apply.
func jobInstaller(t *testing.T, dir string, apply func(name string) error) *installer {
	t.Helper()
	ctx := context.Background()
	log := zap.NewNop().Sugar()
	repo, err := git.CreateRepo(ctx, log, dir, git.DefaultVersions)
	if err != nil {
		t.Fatal(err)
	}
	k8s, err := kubernetes.NewK8s(ctx, log, "", "", true)
	if err != nil {
		t.Fatal(err)
	}
	return &installer{log: log, k8s: k8s, repo: repo, charts: map[string]*chart.Chart{}, dryRun: true,
		watch: newStopwatch(log),
		applyJob: func(_ context.Context, name string, _ chart.Release, _ []byte) error {
			return apply(name)
		}}
}

func TestJobsRunAtOnceAndCommitInOrder(t *testing.T) {
	ctx := context.Background()
	started := make(chan string, 3)
	release := make(chan struct{})
	dir := filepath.Join(t.TempDir(), "infra")
	in := jobInstaller(t, dir, func(name string) error {
		started <- name
		<-release
		return nil
	})
	names := []string{chart.CertManager, chart.ValkeyOperator, chart.CloudNativePG}
	jobs := make([]*job, 0, len(names))
	for _, name := range names {
		j, err := startRelease(ctx, in, name)
		if err != nil {
			t.Fatal(err)
		}
		jobs = append(jobs, j)
	}
	// All three are applying before any finishes.
	for range names {
		select {
		case <-started:
		case <-time.After(5 * time.Second):
			t.Fatal("the jobs didn't all start at once")
		}
	}
	close(release)
	for _, j := range jobs {
		if err := j.wait(); err != nil {
			t.Errorf("%s: %v", j.name, err)
		}
	}
	if err := in.waitAll(); err != nil {
		t.Error(err)
	}
	// The repo was written as they started, in that order.
	r, err := gogit.PlainOpen(dir)
	if err != nil {
		t.Fatal(err)
	}
	log, err := r.Log(&gogit.LogOptions{})
	if err != nil {
		t.Fatal(err)
	}
	var msgs []string
	for {
		c, err := log.Next()
		if err != nil {
			break
		}
		msgs = append([]string{strings.TrimSpace(c.Message)}, msgs...)
	}
	got := strings.Join(msgs, "\n")
	for i, name := range names[:len(names)-1] {
		if strings.Index(got, "adding "+name) > strings.Index(got, "adding "+names[i+1]) {
			t.Errorf("%s committed after %s:\n%s", name, names[i+1], got)
		}
	}
}

func TestJobWaitsForAfter(t *testing.T) {
	ctx := context.Background()
	first := make(chan struct{})
	done := make(chan string, 2)
	in := jobInstaller(t, filepath.Join(t.TempDir(), "infra"), func(name string) error {
		if name == chart.CertManager {
			<-first
		}
		done <- name
		return nil
	})
	cm, err := startRelease(ctx, in, chart.CertManager)
	if err != nil {
		t.Fatal(err)
	}
	values, err := chart.Releases[chart.CloudNativePG].Values()
	if err != nil {
		t.Fatal(err)
	}
	cnpg, err := in.start(ctx, chart.CloudNativePG, values, cm)
	if err != nil {
		t.Fatal(err)
	}
	select {
	case name := <-done:
		t.Fatalf("%s applied before cert-manager was done", name)
	case <-time.After(50 * time.Millisecond):
	}
	close(first)
	if err := cnpg.wait(); err != nil {
		t.Fatal(err)
	}
	order := []string{<-done, <-done}
	if order[0] != chart.CertManager || order[1] != chart.CloudNativePG {
		t.Errorf("applied in order %v", order)
	}
}

func TestJobFailureStopsWaits(t *testing.T) {
	ctx := context.Background()
	boom := errors.New("boom")
	in := jobInstaller(t, filepath.Join(t.TempDir(), "infra"), func(name string) error {
		switch name {
		case chart.CertManager:
			return boom
		case chart.ValkeyOperator:
			select {} // never done
		}
		return nil
	})
	vk, err := startRelease(ctx, in, chart.ValkeyOperator)
	if err != nil {
		t.Fatal(err)
	}
	cm, err := startRelease(ctx, in, chart.CertManager)
	if err != nil {
		t.Fatal(err)
	}
	values, err := chart.Releases[chart.CloudNativePG].Values()
	if err != nil {
		t.Fatal(err)
	}
	after, err := in.start(ctx, chart.CloudNativePG, values, cm)
	if err != nil {
		t.Fatal(err)
	}
	// Waiting on a job that never finishes returns another's failure.
	waited := make(chan error, 1)
	go func() { waited <- vk.wait() }()
	select {
	case err := <-waited:
		if !errors.Is(err, boom) || !strings.Contains(err.Error(), chart.CertManager) {
			t.Errorf("wait = %v, want cert-manager's failure", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("wait didn't return when another job failed")
	}
	// What was waiting for the failed job isn't installed.
	<-after.done
	if !errors.Is(after.err, boom) || !strings.Contains(after.err.Error(), "not installed") {
		t.Errorf("job after cert-manager: %v", after.err)
	}
	if err := (*job)(nil).wait(); err != nil {
		t.Errorf("nil job: %v", err)
	}
}
