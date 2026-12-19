package kubernetes

import "fmt"

// Forge is which forge pivot runs: Forgejo or Gitea. forge-operator runs
// either from the same Forge kind, and tells them apart by spec.image.
type Forge string

const (
	// Forgejo is pivot's default forge.
	Forgejo Forge = "forgejo"
	// Gitea is the forge pivot ran before Forgejo was its default.
	Gitea Forge = "gitea"

	// ForgejoImage is the Forgejo release the pinned forge-operator is
	// tested with. Unlike Gitea, forge-operator doesn't run Forgejo without
	// an image, so pivot pins it; upgrading the operator leaves it alone.
	ForgejoImage = "codeberg.org/forgejo/forgejo:17.0.3"
)

// Forges are the forges pivot can run, its default first.
var Forges = []Forge{Forgejo, Gitea}

// ParseForge returns the forge s names.
func ParseForge(s string) (Forge, error) {
	for _, f := range Forges {
		if string(f) == s {
			return f, nil
		}
	}
	return "", fmt.Errorf("unknown forge %q: use %s or %s", s, Forgejo, Gitea)
}

// Title is the forge's name as people read it, such as on Argo CD's
// sign-in button.
func (f Forge) Title() string {
	if f == Gitea {
		return "Gitea"
	}
	return "Forgejo"
}

// image is the Forge's spec.image: Forgejo's pinned release, or none for
// Gitea, which runs the release forge-operator ships with, as it always has.
func (f Forge) image() string {
	if f == Forgejo {
		return ForgejoImage
	}
	return ""
}
