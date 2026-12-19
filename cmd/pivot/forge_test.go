package main

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"go.uber.org/zap"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"hyperspike.io/pivot/internal/git"
	"hyperspike.io/pivot/internal/kubernetes"
)

// legacyFile is where pivot v0.6.0 committed the Forge, as pivot run
// --forge gitea still does.
const legacyFile = "gitea/gitea.yaml"

// pivot finds the Forge in an infra repo of each layout: forgejo/ or gitea/
// as pivot run makes them now, and gitea/ as pivot v0.6.0 made it.
func TestFindRepoForge(t *testing.T) {
	for layout, want := range map[string]struct{ file, name, image string }{
		layouts[0]: {"forgejo/forgejo.yaml", "forgejo", kubernetes.ForgejoImage},
		layouts[1]: {legacyFile, kubernetes.GITEA, ""},
		// v0.6.0 ran Forgejo by default, in a Forge named gitea.
		layoutV060: {legacyFile, kubernetes.GITEA, "codeberg.org/forgejo/forgejo:17.0.3"},
	} {
		host := ""
		if layout == layoutV060 {
			host = "workloads.local.net"
		}
		dir := hubRepo(t, host, layout)
		repo, err := git.OpenRepo(context.Background(), zap.NewNop().Sugar(), dir)
		if err != nil {
			t.Fatal(err)
		}
		rf, err := findRepoForge(repo)
		if err != nil {
			t.Fatalf("%s: %v", layout, err)
		}
		image, _, _ := unstructured.NestedString(rf.forge.Object, "spec", "image")
		if rf.file != want.file || rf.forge.GetName() != want.name || image != want.image {
			t.Errorf("%s: %s, Forge %s, image %q; want %s, %s, %q", layout, rf.file, rf.forge.GetName(), image,
				want.file, want.name, want.image)
		}
		if layout == layoutV060 && rf.forge.GetLabels()[kubernetes.ForgeLabel] != "" {
			t.Errorf("v0.6.0's Forge has %s", kubernetes.ForgeLabel)
		}
	}
}

func TestFindRepoForgeRefuses(t *testing.T) {
	forge := readFile(t, legacyForgeFile)
	for name, tc := range map[string]struct {
		files map[string]string
		err   string
	}{
		"none": {err: "has no forgejo/forgejo.yaml or gitea/gitea.yaml"},
		"both": {files: map[string]string{"forgejo/forgejo.yaml": string(forge), legacyFile: string(forge)},
			err: "both"},
		"no Forge": {files: map[string]string{legacyFile: "---\nkind: Repo\nmetadata:\n  name: infra\n"},
			err: "has no Forge"},
		"two Forges": {files: map[string]string{"forgejo/forgejo.yaml": "---\nkind: Forge\nmetadata:\n  name: a\n" +
			"---\nkind: Forge\nmetadata:\n  name: b\n"}, err: "more than one Forge"},
	} {
		dir := filepath.Join(t.TempDir(), "infra")
		repo, err := git.CreateRepo(context.Background(), zap.NewNop().Sugar(), dir, git.DefaultVersions)
		if err != nil {
			t.Fatal(err)
		}
		for file, data := range tc.files {
			commitFile(t, repo, file, []byte(data))
		}
		if _, err := findRepoForge(repo); err == nil || !strings.Contains(err.Error(), tc.err) {
			t.Errorf("%s: got %v, want an error containing %q", name, err, tc.err)
		}
	}
}

// pivot check --pre renders Argo CD's chart for the host pivot run would
// give it.
func TestPreviewArgoSettingsHost(t *testing.T) {
	for forge, want := range map[kubernetes.Forge]string{
		kubernetes.Forgejo: "forgejo.ns.svc", kubernetes.Gitea: "gitea.ns.svc",
	} {
		if got := previewArgoSettings("a", "r", "ns", forge); got.InClusterHost != want || got.Forge != forge {
			t.Errorf("%s: host %q, forge %q; want %q", forge, got.InClusterHost, got.Forge, want)
		}
	}
}
