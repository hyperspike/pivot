package main

import (
	"fmt"
	"io"
	"reflect"
	"strings"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"hyperspike.io/pivot/internal/chart"
	"hyperspike.io/pivot/internal/git"
	"hyperspike.io/pivot/internal/kubernetes"
)

// forgejoComponent is what pivot upgrade calls the Forge's Forgejo image,
// as a component on its command line and in its report.
const forgejoComponent = "forgejo"

// forgeUpgrade is a move of the Forge's spec.image to the Forgejo release
// this pivot pins.
type forgeUpgrade struct {
	// file is the Forge's file in the repo, and data the file with the
	// new image.
	file string
	data []byte
	from string
	to   string
}

// splitForgejo takes forgejoComponent and webhookComponent out of the
// components named on the command line, and reports whether the Forge's
// image and its webhook allow list are to be upgraded: each when it's
// named, or nothing is.
func splitForgejo(names []string) (charts []string, image, webhook bool) {
	image, webhook = len(names) == 0, len(names) == 0
	for _, n := range names {
		switch n {
		case forgejoComponent:
			image = true
		case webhookComponent:
			webhook = true
		default:
			charts = append(charts, n)
		}
	}
	return charts, image, webhook
}

// planForgeUpgrade returns the move of the Forge's image to this pivot's
// Forgejo release, if pivot upgrade makes one, and reports why not if it
// doesn't; see kubernetes.ForgejoUpgrade. operatorCurrent says whether the
// repo pins the forge-operator chart this pivot does: ForgejoImage is the
// release that forge-operator is tested with, so the image only moves once
// it's there. named says whether forgejo was named on the command line:
// then a repo pivot can't find the Forge in is an error, not a note.
func planForgeUpgrade(out io.Writer, repo *git.Spool, operatorCurrent, named bool) (*forgeUpgrade, error) {
	rf, err := findRepoForge(repo)
	if err != nil {
		if named {
			return nil, err
		}
		printf(out, "%s: %v; not upgraded\n", forgejoComponent, err)
		return nil, nil
	}
	from, _, _ := unstructured.NestedString(rf.forge.Object, "spec", "image")
	to, why := kubernetes.ForgejoUpgrade(from)
	if to == "" {
		printf(out, "%s: %s\n", forgejoComponent, why)
		return nil, nil
	}
	if !operatorCurrent {
		printf(out, "%s: %s waits for forge-operator: this pivot's Forgejo, %s, is the release its forge-operator, "+
			"%s, is tested with. Upgrade forge-operator first (pivot upgrade forge-operator), merge it, wait for it to sync, "+
			"then run pivot upgrade again\n",
			forgejoComponent, from, to, git.DefaultVersions.ForgeOperator)
		return nil, nil
	}
	data, err := setForgeImage(rf, from, to)
	if err != nil {
		if named {
			return nil, err
		}
		printf(out, "%s: %v; not upgraded\n", forgejoComponent, err)
		return nil, nil
	}
	return &forgeUpgrade{file: rf.file, data: data, from: from, to: to}, nil
}

// setForgeImage returns rf's file with the Forge's spec.image moved from
// from to to. It edits the text, then checks that the Forge's image is all
// that changed.
func setForgeImage(rf repoForge, from, to string) ([]byte, error) {
	data, err := git.SetImage(rf.data, rf.file, from, to)
	if err != nil {
		return nil, fmt.Errorf("%w; change spec.image on the Forge yourself", err)
	}
	before, err := manifestObjects(rf.data)
	if err != nil {
		return nil, err
	}
	after, err := manifestObjects(data)
	if err != nil {
		return nil, fmt.Errorf("%s with the new image: %w", rf.file, err)
	}
	for i := range before {
		if before[i].GetKind() == kindForge {
			if err := unstructured.SetNestedField(before[i].Object, to, "spec", "image"); err != nil {
				return nil, err
			}
		}
	}
	if !reflect.DeepEqual(before, after) {
		return nil, fmt.Errorf("%s: the image %s isn't only the Forge's spec.image; change it yourself", rf.file, from)
	}
	return data, nil
}

// describe is how pivot upgrade reports f.
func (f *forgeUpgrade) describe() string {
	return fmt.Sprintf("%s: %s → %s (spec.image of the Forge in %s)", forgejoComponent,
		forgejoRelease(f.from), forgejoRelease(f.to), f.file)
}

// forgejoRelease is the tag of a Forgejo image.
func forgejoRelease(image string) string {
	if i := strings.LastIndexByte(image, ':'); i >= 0 {
		return image[i+1:]
	}
	return image
}

// commit commits f to the branch that's checked out.
func (f *forgeUpgrade) commit(repo *git.Spool) error {
	msg := fmt.Sprintf("Upgrade Forgejo to %s\n\nThe Forge's spec.image in %s, from\n%s\nto %s,\n"+
		"the release forge-operator %s is tested with.",
		forgejoRelease(f.to), f.file, f.from, f.to, git.DefaultVersions.ForgeOperator)
	return repo.Commit(msg, map[string][]byte{f.file: f.data})
}

// operatorCurrent reports whether the repo pins the forge-operator chart
// this pivot does, by the charts ApplicationSet's elements, byPath.
func operatorCurrent(charts map[string]*chart.Chart, byPath map[string]git.ChartElement) (bool, error) {
	c := charts[chart.ForgeOperator]
	from, ok := byPath[chart.Releases[chart.ForgeOperator].Name]
	if c == nil || !ok {
		return false, nil
	}
	a, err := c.Artifact()
	if err != nil {
		return false, err
	}
	return from.Digest == a.Digest.String(), nil
}
