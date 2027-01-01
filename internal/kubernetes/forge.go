package kubernetes

import (
	"fmt"
	"regexp"
	"sort"
	"strings"

	"github.com/Masterminds/semver/v3"
	"github.com/pkg/errors"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/util/validation"
)

// Forge is which forge pivot runs: Forgejo, Gitea or Hagane. forge-operator
// runs Forgejo and Gitea from the same Forge kind, and tells them apart by
// spec.image; Hagane has a kind of its own (see docs/design/hagane.md).
type Forge string

const (
	// Forgejo is pivot's default forge.
	Forgejo Forge = "forgejo"
	// Gitea is the forge pivot ran before Forgejo was its default.
	Gitea Forge = "gitea"
	// Hagane is Hyperspike's forge, on gitdb.
	Hagane Forge = "hagane"

	// ForgejoImage is the Forgejo release the pinned forge-operator is
	// tested with. Unlike Gitea, forge-operator doesn't run Forgejo without
	// an image, so pivot pins it; upgrading the operator leaves it alone.
	ForgejoImage = "codeberg.org/forgejo/forgejo:17.0.5"
)

// HaganeVersion is the Hagane release pivot runs, and GitdbVersion the
// gitdb release it runs on. gitdb v0.2.4 is the first that keeps an OpenPGP
// file key's fingerprint across restarts, which signing in a Cell needs.
const (
	HaganeVersion = "0.1.1"
	GitdbVersion  = "0.2.4"
)

// Forges are the forges pivot can run, its default first.
var Forges = []Forge{Forgejo, Gitea, Hagane}

// ParseForge returns the forge s names.
func ParseForge(s string) (Forge, error) {
	for _, f := range Forges {
		if string(f) == s {
			return f, nil
		}
	}
	return "", fmt.Errorf("unknown forge %q: use %s, %s or %s", s, Forgejo, Gitea, Hagane)
}

// Title is the forge's name as people read it, such as on Argo CD's
// sign-in button.
func (f Forge) Title() string {
	switch f {
	case Gitea:
		return "Gitea"
	case Hagane:
		return "Hagane"
	}
	return "Forgejo"
}

// SSO is whether Argo CD signs people in through f. Hagane has no OAuth2
// provider yet, so in Hagane mode only Argo CD's local admin signs in.
func (f Forge) SSO() bool {
	return f != Hagane
}

// Kind is forge-operator's kind for f: Forge, or Hagane.
func (f Forge) Kind() string {
	if f == Hagane {
		return KindHagane
	}
	return KindForge
}

// forge-operator's kinds for a forge.
const (
	KindForge  = "Forge"
	KindHagane = "Hagane"
)

// image is the Forge's spec.image: Forgejo's pinned release, or none for
// Gitea, which runs the release forge-operator ships with, as it always has.
func (f Forge) image() string {
	if f == Forgejo {
		return ForgejoImage
	}
	return ""
}

// Name is the name pivot run gives the Forge it creates for f, and the
// infra repo directory its manifests are committed to: forgejo or gitea.
// pivot v0.6.0 and earlier named it gitea whichever forge ran; see FindForge.
func (f Forge) Name() string {
	return string(f)
}

// ForgeLabel marks the Forge pivot run created, so pivot's other commands
// can tell it from any other Forge in the namespace. Forges made by pivot
// v0.6.0 and earlier don't have it; they're named gitea.
const ForgeLabel = "pivot.hyperspike.io/forge"

// forgeLabelValue is ForgeLabel's value.
const forgeLabelValue = "true"

// ForgeFile is the file in the infra repo that holds the Forge named name
// and the objects that go with it, such as gitea/gitea.yaml.
func ForgeFile(name string) string {
	return name + "/" + name + ".yaml"
}

// ForgeName is the name of the Forge the K8s works with: the one pivot run
// creates, or the one FindForge found. It's gitea until either sets it,
// which is what pivot v0.6.0 and earlier named it.
func (k *K8s) ForgeName() string {
	return k.forge
}

// UseForge sets the name of the Forge the K8s works with, as pivot run does
// for the Forge it creates.
func (k *K8s) UseForge(name string) error {
	if errs := validation.IsDNS1123Label(name); len(errs) > 0 {
		return fmt.Errorf("forge name %q: %s", name, strings.Join(errs, "; "))
	}
	k.forge = name
	return nil
}

// ForgePod is the pod the Forge's forge runs in: forge-operator names its
// StatefulSet after the Forge.
func (k *K8s) ForgePod() string {
	return k.forge + "-0"
}

// FindForge finds the Forge pivot run created in the namespace, and works
// with it from then on. That's the Forge with ForgeLabel, or, on a cluster
// bootstrapped by pivot v0.6.0 or earlier, which didn't set it, the one
// named gitea. Failing both, a namespace with a single Forge has it. It
// returns an error if there's none, or more than one it can't choose from.
func (k *K8s) FindForge() (string, error) {
	if k.dryRun {
		return "", errors.New("a dry run has no cluster to find the Forge in")
	}
	list, err := k.client.Resource(forgesGVR).Namespace(k.namespace).List(k.ctx, metav1.ListOptions{})
	if apierrors.IsNotFound(err) {
		return "", fmt.Errorf("the cluster has no Forge API: forge-operator isn't installed, " +
			"or pivot run hasn't run here")
	}
	if err != nil {
		return "", errors.Wrapf(err, "listing the Forges in namespace %s", k.namespace)
	}
	if len(list.Items) == 0 {
		return "", fmt.Errorf("no Forge in namespace %s; pass the --namespace pivot run was given", k.namespace)
	}
	name, err := chooseForge(list.Items)
	if err != nil {
		return "", fmt.Errorf("namespace %s: %w", k.namespace, err)
	}
	k.forge = name
	return name, nil
}

// chooseForge picks pivot's Forge from forges; see FindForge.
func chooseForge(forges []unstructured.Unstructured) (string, error) {
	var labeled []string
	all := make([]string, 0, len(forges))
	legacy := false
	for i := range forges {
		f := &forges[i]
		all = append(all, f.GetName())
		if f.GetLabels()[ForgeLabel] == forgeLabelValue {
			labeled = append(labeled, f.GetName())
		}
		if f.GetName() == GITEA {
			legacy = true
		}
	}
	sort.Strings(labeled)
	sort.Strings(all)
	switch {
	case len(labeled) == 1:
		return labeled[0], nil
	case len(labeled) > 1:
		return "", fmt.Errorf("more than one Forge has the label %s: %s, so pivot can't tell which is its own",
			ForgeLabel, strings.Join(labeled, ", "))
	case legacy:
		return GITEA, nil
	case len(all) == 1:
		return all[0], nil
	case len(all) == 0:
		return "", errors.New("no Forge")
	}
	return "", fmt.Errorf("more than one Forge, %s, and none has the label %s, so pivot can't tell which is its own",
		strings.Join(all, ", "), ForgeLabel)
}

// forgejoRepository is the official Forgejo image's repository, which
// ForgejoImage is a release of.
const forgejoRepository = "codeberg.org/forgejo/forgejo"

// rootless is the tag suffix of Forgejo's rootless variant.
const rootless = "-rootless"

// forgejoTag matches the tag of a Forgejo release: its version, with all of
// major, minor and patch, and the variant, if it's the rootless one.
var forgejoTag = regexp.MustCompile(`^(\d+\.\d+\.\d+)(` + rootless + `)?$`)

// ForgejoUpgrade returns the image pivot upgrade moves a Forge's spec.image
// to: ForgejoImage's release, in image's variant, rootless or not. It only
// moves the official image, codeberg.org/forgejo/forgejo, tagged with a
// release older than ForgejoImage's. Otherwise it returns "" and why it
// leaves image as it is: no image, which is Gitea; another registry, a
// mirror or a digest; a tag that isn't a whole release; or a release that's
// already ForgejoImage's or newer. It never switches forges: only a Forgejo
// image is moved, and only to Forgejo.
func ForgejoUpgrade(image string) (string, string) {
	if image == "" {
		return "", "the Forge has no spec.image, so it runs Gitea, which forge-operator picks the release of; " +
			"it's upgraded with forge-operator"
	}
	pinned := strings.TrimPrefix(ForgejoImage, forgejoRepository+":")
	tag, official := strings.CutPrefix(image, forgejoRepository+":")
	if !official || strings.Contains(tag, "@") {
		return "", fmt.Sprintf("%s isn't the official image, %s:<release>, so it's left as it is; "+
			"move it to %s yourself", image, forgejoRepository, pinned)
	}
	m := forgejoTag.FindStringSubmatch(tag)
	if m == nil {
		return "", fmt.Sprintf("%s's tag isn't a whole release, such as %s or %s%s, so pivot can't tell "+
			"whether it's older than %s; it's left as it is", image, pinned, pinned, rootless, pinned)
	}
	have, err := semver.StrictNewVersion(m[1])
	if err != nil {
		return "", fmt.Sprintf("%s: %v; it's left as it is", image, err)
	}
	want := semver.MustParse(pinned)
	switch {
	case have.Equal(want):
		return "", "up to date, " + image
	case have.GreaterThan(want):
		return "", fmt.Sprintf("%s is newer than this pivot's %s; not downgraded", image, pinned)
	}
	return forgejoRepository + ":" + pinned + m[2], ""
}
