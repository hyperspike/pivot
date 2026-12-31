package main

import (
	"strings"
	"testing"

	"hyperspike.io/pivot/internal/git"
	"hyperspike.io/pivot/internal/kubernetes"
)

func TestCheckHaganeRun(t *testing.T) {
	const owner = "admin"
	ok := git.Versions{ForgeOperator: minHaganeOperator}
	if err := checkHaganeRun(ok, false, false, false, testAdmin, owner); err != nil {
		t.Errorf("plain run: %v", err)
	}
	branch := git.Versions{ForgeOperator: "feat-hagane"}
	if err := checkHaganeRun(branch, false, false, false, testAdmin, owner); err != nil {
		t.Errorf("a branch's operator: %v", err)
	}
	old := git.Versions{ForgeOperator: "v0.11.1"}
	updater := git.Versions{ForgeOperator: minHaganeOperator, ImageUpdater: "1"}
	for name, tc := range map[string]struct {
		v                           git.Versions
		renovate, actions, crucible bool
		owner, want                 string
	}{
		"old operator":  {v: old, owner: owner, want: minHaganeOperator},
		"renovate":      {v: ok, renovate: true, owner: owner, want: "--renovate"},
		"image updater": {v: updater, owner: owner, want: "--image-updater"},
		"actions":       {v: ok, actions: true, owner: owner, want: "--actions"},
		"crucible":      {v: ok, crucible: true, owner: owner, want: "--crucible"},
		"no owner":      {v: ok, want: "--hagane-owner"},
		"owner is bot":  {v: ok, owner: strings.ToUpper(testAdmin), want: "share a login"},
		"owner argocd":  {v: ok, owner: kubernetes.ArgoReader, want: "Argo CD's bot"},
	} {
		err := checkHaganeRun(tc.v, tc.renovate, tc.actions, tc.crucible, testAdmin, tc.owner)
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: got %v, want %q", name, err, tc.want)
		}
	}
}
