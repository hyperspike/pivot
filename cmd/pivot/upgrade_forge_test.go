package main

import (
	"bytes"
	"context"
	"strings"
	"testing"

	"github.com/go-git/go-git/v5/plumbing"
	"go.uber.org/zap"

	"hyperspike.io/pivot/internal/chart"
	"hyperspike.io/pivot/internal/git"
	"hyperspike.io/pivot/internal/kubernetes"
)

// oldForgejo is a Forgejo release older than the one pivot pins.
const oldForgejo = "codeberg.org/forgejo/forgejo:11.0.1"

// pinnedImage is the release pivot pins.
const pinnedImage = "image: " + kubernetes.ForgejoImage

// v060Image is the release pivot v0.6.0 committed, in testdata.
const v060Image = "image: codeberg.org/forgejo/forgejo:17.0.3"

// forgeFile returns the Forge's file in a repo of layout, as pivot run
// writes it, with its spec.image set to image, or none if image is empty.
func forgeFile(t *testing.T, layout, image string) (string, []byte) {
	t.Helper()
	var data []byte
	if layout == layoutV060 {
		// Start from this pivot's release, as the other layouts do.
		data = bytes.Replace(readFile(t, legacyForgeFile), []byte(v060Image), []byte(pinnedImage), 1)
	} else {
		forge, err := kubernetes.ParseForge(layout)
		if err != nil {
			t.Fatal(err)
		}
		k8s, err := kubernetes.NewK8s(context.Background(), zap.NewNop().Sugar(), "", "", true)
		if err != nil {
			t.Fatal(err)
		}
		if err := k8s.UseForge(forge.Name()); err != nil {
			t.Fatal(err)
		}
		if err := k8s.CreateGitea(forge, "dan", "p", "r", "git.example.com", false); err != nil {
			t.Fatal(err)
		}
		path := t.TempDir() + "/forge.yaml"
		if err := k8s.WriteGiteaToFile(path); err != nil {
			t.Fatal(err)
		}
		data = readFile(t, path)
		if forge == kubernetes.Gitea && image != "" {
			t.Fatal("a Gitea Forge has no image")
		}
	}
	switch {
	case image == "":
		data = bytes.Replace(data, []byte("  "+pinnedImage+"\n"), nil, 1)
	case image != kubernetes.ForgejoImage:
		data = bytes.Replace(data, []byte(pinnedImage), []byte("image: "+image), 1)
	}
	file := kubernetes.ForgeFile(kubernetes.GITEA)
	if layout == kubernetes.Forgejo.Name() {
		file = kubernetes.ForgeFile(layout)
	}
	return file, data
}

// forgeRepo is upgradeRepo with the Forge of layout, its image image, and
// forge-operator's chart this pivot's, or not if staleOperator.
func forgeRepo(t *testing.T, layout, image string, staleOperator bool) (string, *git.Spool) {
	t.Helper()
	dir := upgradeRepo(t)
	repo, err := git.OpenRepo(context.Background(), zap.NewNop().Sugar(), dir)
	if err != nil {
		t.Fatal(err)
	}
	file, data := forgeFile(t, layout, image)
	files := map[string][]byte{file: data}
	if staleOperator {
		initYAML, err := repo.ReadFile(git.InitFile)
		if err != nil {
			t.Fatal(err)
		}
		els, err := git.ChartElements(initYAML, kubernetes.ChartsAppSet)
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range els {
			if e.Path == chart.Releases[chart.ForgeOperator].Name {
				const older = "sha256:00000000000000000000000000000000000000000000000000000000000000ff"
				if initYAML, err = git.SetDigest(initYAML, e.Digest, older); err != nil {
					t.Fatal(err)
				}
			}
		}
		files[git.InitFile] = initYAML
	}
	if err := repo.Commit("the Forge, as pivot run leaves it", files); err != nil {
		t.Fatal(err)
	}
	return dir, repo
}

func upgradeOut(t *testing.T, dir string, dryRun bool, components ...string) string {
	t.Helper()
	var out bytes.Buffer
	if err := upgrade(context.Background(), zap.NewNop().Sugar(), &out, upgradeOptions{
		dir: dir, branch: "pivot-upgrade", dryRun: dryRun, namespace: kubernetes.DefaultNamespace,
		components: components,
	}); err != nil {
		t.Fatal(err)
	}
	return out.String()
}

// pivot upgrade --dry-run reports the Forgejo it moves, or why it doesn't,
// for each layout, and changes nothing.
func TestUpgradeForgejoDryRun(t *testing.T) {
	for _, tc := range []struct {
		name, layout, image string
		stale               bool
		want                string
	}{
		{name: "v0.6.0, older", layout: layoutV060, image: oldForgejo,
			want: "forgejo: 11.0.1 → 17.0.4 (spec.image of the Forge in gitea/gitea.yaml)"},
		{name: "forgejo, older rootless", layout: forgejoComponent, image: oldForgejo + "-rootless",
			want: "forgejo: 11.0.1-rootless → 17.0.4-rootless (spec.image of the Forge in forgejo/forgejo.yaml)"},
		{name: "v0.6.0, as it pinned", layout: layoutV060, image: kubernetes.ForgejoImage,
			want: "forgejo: up to date, " + kubernetes.ForgejoImage},
		{name: "forgejo, newer", layout: forgejoComponent, image: "codeberg.org/forgejo/forgejo:18.0.0",
			want: "forgejo: codeberg.org/forgejo/forgejo:18.0.0 is newer than this pivot's 17.0.4; not downgraded"},
		{name: "gitea", layout: kubernetes.GITEA, want: "forgejo: the Forge has no spec.image, so it runs Gitea"},
		{name: "v0.6.0 with Gitea", layout: layoutV060, want: "forgejo: the Forge has no spec.image, so it runs Gitea"},
		{name: "mirror", layout: forgejoComponent, image: "registry.example.com/forgejo/forgejo:11.0.1",
			want: "forgejo: registry.example.com/forgejo/forgejo:11.0.1 isn't the official image"},
		{name: "a floating tag", layout: forgejoComponent, image: "codeberg.org/forgejo/forgejo:11",
			want: "isn't a whole release"},
		{name: "stale forge-operator", layout: layoutV060, image: oldForgejo, stale: true,
			want: "forgejo: " + oldForgejo + " waits for forge-operator"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir, repo := forgeRepo(t, tc.layout, tc.image, tc.stale)
			out := upgradeOut(t, dir, true)
			if !strings.Contains(out, tc.want) {
				t.Errorf("output lacks %q:\n%s", tc.want, out)
			}
			if err := repo.Clean(); err != nil {
				t.Errorf("a dry run changed the repo: %v", err)
			}
			if _, err := repo.Repo.Reference(plumbing.NewBranchReferenceName("pivot-upgrade"), true); err == nil {
				t.Error("a dry run made the branch")
			}
		})
	}
}

// Naming components: forgejo alone moves only the image; others leave it.
func TestUpgradeForgejoNamed(t *testing.T) {
	dir, _ := forgeRepo(t, layoutV060, oldForgejo, false)
	out := upgradeOut(t, dir, true, forgejoComponent)
	if !strings.Contains(out, "forgejo: 11.0.1 → 17.0.4") || strings.Contains(out, "argo-cd") {
		t.Errorf("forgejo alone:\n%s", out)
	}
	out = upgradeOut(t, dir, true, chart.CertManager)
	if strings.Contains(out, "forgejo") || !strings.Contains(out, "Nothing to upgrade.") {
		t.Errorf("cert-manager alone:\n%s", out)
	}
	// Named, a repo without a Forge is an error; unnamed, a note.
	bare := upgradeRepo(t)
	if err := upgrade(context.Background(), zap.NewNop().Sugar(), &bytes.Buffer{}, upgradeOptions{
		dir: bare, dryRun: true, components: []string{forgejoComponent},
	}); err == nil || !strings.Contains(err.Error(), "holds no Forge") {
		t.Errorf("forgejo named, no Forge: %v", err)
	}
	if out := upgradeOut(t, bare, true); !strings.Contains(out, "forgejo: the infra repo has no") {
		t.Errorf("no Forge, unnamed:\n%s", out)
	}
}

// pivot upgrade forgejo commits the new image alone, on the branch, and
// needs no cluster: there's no chart to push.
func TestUpgradeForgejoCommits(t *testing.T) {
	for _, layout := range []string{layoutV060, forgejoComponent} {
		t.Run(layout, func(t *testing.T) {
			dir, repo := forgeRepo(t, layout, oldForgejo+"-rootless", false)
			file, _ := forgeFile(t, layout, "")
			before, err := repo.ReadFile(file)
			if err != nil {
				t.Fatal(err)
			}
			out := upgradeOut(t, dir, false, forgejoComponent)
			if !strings.Contains(out, "Committed to branch pivot-upgrade") {
				t.Fatalf("output:\n%s", out)
			}
			head, err := repo.Repo.Head()
			if err != nil || head.Name().Short() != "main" {
				t.Fatalf("HEAD %v %v, want main", head, err)
			}
			ref, err := repo.Repo.Reference(plumbing.NewBranchReferenceName("pivot-upgrade"), true)
			if err != nil {
				t.Fatal(err)
			}
			c, err := repo.Repo.CommitObject(ref.Hash())
			if err != nil {
				t.Fatal(err)
			}
			if !strings.HasPrefix(c.Message, "Upgrade Forgejo to 17.0.4-rootless\n") || !strings.Contains(c.Message, file) {
				t.Errorf("commit message:\n%s", c.Message)
			}
			f, err := c.File(file)
			if err != nil {
				t.Fatal(err)
			}
			after, err := f.Contents()
			if err != nil {
				t.Fatal(err)
			}
			// The image line, and nothing else.
			want := strings.Replace(string(before), oldForgejo+"-rootless", kubernetes.ForgejoImage+"-rootless", 1)
			if after != want {
				t.Errorf("%s after:\n%s\nwant:\n%s", file, after, want)
			}
			stats, err := c.Stats()
			if err != nil {
				t.Fatal(err)
			}
			if len(stats) != 1 || stats[0].Name != file || stats[0].Addition != 1 || stats[0].Deletion != 1 {
				t.Errorf("the commit changes %v, want one line of %s", stats, file)
			}
		})
	}
}

// With charts to upgrade too, the image is the branch's last commit.
func TestCommitUpgradesForgeLast(t *testing.T) {
	_, repo := forgeRepo(t, layoutV060, oldForgejo, false)
	f, err := planForgeUpgrade(&bytes.Buffer{}, repo, true, false)
	if err != nil || f == nil {
		t.Fatalf("plan %v, %v", f, err)
	}
	initYAML, err := repo.ReadFile(git.InitFile)
	if err != nil {
		t.Fatal(err)
	}
	els, err := git.ChartElements(initYAML, kubernetes.ChartsAppSet)
	if err != nil {
		t.Fatal(err)
	}
	plan := []*plannedUpgrade{{
		component: chart.ArgoCD, release: chart.Releases[chart.ArgoCD], from: els[0],
		chart:  &chart.Chart{Name: chart.ArgoCD, Version: "2.0.0"},
		digest: "sha256:00000000000000000000000000000000000000000000000000000000000000aa", tag: "v3.7.0",
	}}
	if err := commitUpgrades(repo, "pivot-upgrade", plan, f, nil, false); err != nil {
		t.Fatal(err)
	}
	ref, err := repo.Repo.Reference(plumbing.NewBranchReferenceName("pivot-upgrade"), true)
	if err != nil {
		t.Fatal(err)
	}
	last, err := repo.Repo.CommitObject(ref.Hash())
	if err != nil {
		t.Fatal(err)
	}
	parent, err := last.Parent(0)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(last.Message, "Upgrade Forgejo") || !strings.HasPrefix(parent.Message, "Upgrade argo-cd") {
		t.Errorf("commits: %q, then %q", parent.Message, last.Message)
	}
}

// An image that's in the file somewhere besides the Forge's spec.image
// isn't edited.
func TestSetForgeImageOnlyTheForge(t *testing.T) {
	_, data := forgeFile(t, layoutV060, oldForgejo)
	pod := "---\napiVersion: v1\nkind: Pod\nmetadata:\n  name: x\nspec:\n  image: " + oldForgejo + "\n"
	data = append(data, []byte(pod)...)
	objs, err := manifestObjects(data)
	if err != nil {
		t.Fatal(err)
	}
	rf := repoForge{file: legacyFile, data: data, forge: &objs[0]}
	if _, err := setForgeImage(rf, oldForgejo, kubernetes.ForgejoImage); err == nil {
		t.Error("edited a file with the image twice")
	}
	rf.data = bytes.Replace(data, []byte("  image: "+oldForgejo+"\n  ingress"), []byte("  ingress"), 1)
	if _, err := setForgeImage(rf, oldForgejo, kubernetes.ForgejoImage); err == nil ||
		!strings.Contains(err.Error(), "isn't only the Forge's") {
		t.Errorf("the Pod's image: %v", err)
	}
}

func TestSplitForgejo(t *testing.T) {
	for _, tc := range []struct {
		in             []string
		charts         []string
		forge, webhook bool
	}{
		{nil, nil, true, true},
		{[]string{forgejoComponent}, nil, true, false},
		{[]string{webhookComponent}, nil, false, true},
		{[]string{chart.CertManager, forgejoComponent}, []string{chart.CertManager}, true, false},
		{[]string{chart.CertManager}, []string{chart.CertManager}, false, false},
	} {
		charts, forge, webhook := splitForgejo(tc.in)
		if strings.Join(charts, ",") != strings.Join(tc.charts, ",") || forge != tc.forge || webhook != tc.webhook {
			t.Errorf("splitForgejo(%v) = %v, %v, %v", tc.in, charts, forge, webhook)
		}
	}
}

// A Forge whose image pivot can't edit by itself, here because another
// object in its file has the same image, is a note when forgejo isn't
// named, so the charts still upgrade, and an error when it is.
func TestPlanForgeUpgradeUneditable(t *testing.T) {
	_, repo := forgeRepo(t, kubernetes.Forgejo.Name(), oldForgejo, false)
	file := kubernetes.ForgeFile(kubernetes.Forgejo.Name())
	data, err := repo.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	pod := "---\napiVersion: v1\nkind: Pod\nmetadata:\n  name: x\nspec:\n  image: " + oldForgejo + "\n"
	if err := repo.Commit("a Pod with the Forge's image", map[string][]byte{file: append(data, pod...)}); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	f, err := planForgeUpgrade(&out, repo, true, false)
	if err != nil || f != nil {
		t.Fatalf("not named: got %v, %v; want a note", f, err)
	}
	if !strings.Contains(out.String(), "not upgraded") {
		t.Errorf("not named: no note in %q", out.String())
	}
	if _, err := planForgeUpgrade(&bytes.Buffer{}, repo, true, true); err == nil {
		t.Error("named: no error")
	}
}
