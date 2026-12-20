package main

import (
	"strings"
	"testing"

	"github.com/go-git/go-git/v5/plumbing"

	"hyperspike.io/pivot/internal/git"
	"hyperspike.io/pivot/internal/kubernetes"
)

// pivot upgrade --dry-run reports the move of the Forge's webhook allow
// list, or why it doesn't make it, for each layout.
func TestUpgradeWebhookDryRun(t *testing.T) {
	for _, tc := range []struct {
		name, layout string
		stale        bool
		want         string
	}{
		{name: "v0.6.0", layout: layoutV060,
			want: "webhook: " + kubernetes.ArgoServerHost + " to spec.webhookHosts of the Forge in gitea/gitea.yaml, " +
				"in place of spec.config's [webhook] ALLOWED_HOST_LIST, which Gitea 28 ignores"},
		{name: "as pivot run makes it", layout: kubernetes.GITEA,
			want: "webhook: up to date, spec.webhookHosts of the Forge in gitea/gitea.yaml has " + kubernetes.ArgoServerHost},
		{name: "stale forge-operator", layout: layoutV060, stale: true,
			want: "webhook: the Forge in gitea/gitea.yaml waits for forge-operator: spec.webhookHosts needs forge-operator " +
				git.DefaultVersions.ForgeOperator},
	} {
		t.Run(tc.name, func(t *testing.T) {
			image := ""
			if tc.layout == layoutV060 {
				image = oldForgejo
			}
			dir, repo := forgeRepo(t, tc.layout, image, tc.stale)
			out := upgradeOut(t, dir, true, webhookComponent)
			if !strings.Contains(out, tc.want) {
				t.Errorf("output lacks %q:\n%s", tc.want, out)
			}
			if strings.Contains(out, "forgejo:") || strings.Contains(out, "argo-cd") {
				t.Errorf("webhook alone reported more:\n%s", out)
			}
			if err := repo.Clean(); err != nil {
				t.Errorf("a dry run changed the repo: %v", err)
			}
		})
	}
}

// A [webhook] ALLOWED_HOST_LIST that isn't pivot's is left, and reported.
func TestUpgradeWebhookKeepsEdited(t *testing.T) {
	dir, repo := forgeRepo(t, layoutV060, oldForgejo, false)
	data, err := repo.ReadFile(legacyFile)
	if err != nil {
		t.Fatal(err)
	}
	edited := strings.Replace(string(data), kubernetes.LegacyWebhookHosts,
		kubernetes.LegacyWebhookHosts+",hooks.internal", 1)
	if err := repo.Commit("another webhook host", map[string][]byte{legacyFile: []byte(edited)}); err != nil {
		t.Fatal(err)
	}
	out := upgradeOut(t, dir, true, webhookComponent)
	if !strings.Contains(out, "isn't the one pivot set, so it's left") || strings.Contains(out, "in place of") {
		t.Errorf("output:\n%s", out)
	}
}

// With the image to move too, the allow list is the branch's last commit,
// on top of the image's, and the file ends with both.
func TestUpgradeWebhookCommitsAfterImage(t *testing.T) {
	dir, repo := forgeRepo(t, layoutV060, oldForgejo, false)
	out := upgradeOut(t, dir, false, forgejoComponent, webhookComponent)
	if !strings.Contains(out, "Committed to branch pivot-upgrade") ||
		!strings.Contains(out, "rewrites the forge's webhook allow list") {
		t.Fatalf("output:\n%s", out)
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
	if !strings.HasPrefix(last.Message, "Let the forge's webhooks reach Argo CD") ||
		!strings.HasPrefix(parent.Message, "Upgrade Forgejo") {
		t.Errorf("commits: %q, then %q", parent.Message, last.Message)
	}
	f, err := last.File(legacyFile)
	if err != nil {
		t.Fatal(err)
	}
	after, err := f.Contents()
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"image: " + kubernetes.ForgejoImage + "\n",
		"webhookHosts:\n  - " + kubernetes.ArgoServerHost + "\n",
	} {
		if !strings.Contains(after, want) {
			t.Errorf("%s lacks %q:\n%s", legacyFile, want, after)
		}
	}
	if strings.Contains(after, "ALLOWED_HOST_LIST") {
		t.Errorf("%s keeps pivot's ALLOWED_HOST_LIST:\n%s", legacyFile, after)
	}
	stats, err := last.Stats()
	if err != nil {
		t.Fatal(err)
	}
	if len(stats) != 1 || stats[0].Name != legacyFile {
		t.Errorf("the webhook commit changes %v, want %s alone", stats, legacyFile)
	}
}
