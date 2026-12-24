package git

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"regexp"
	"strings"
	"time"
)

// Latest, given as a component version, resolves to the component's newest
// GitHub release when pivot runs. It makes the result depend on the day it
// runs, so it is opt-in.
const Latest = "latest"

// Versions are the release tags of the components CreateRepo installs.
type Versions struct {
	ArgoCD         string
	CertManager    string
	ValkeyOperator string
	CNPG           string
	ForgeOperator  string
	// Crucible is crucible-operator's release. It's optional: empty means
	// pivot doesn't install it, so Resolve leaves it empty.
	Crucible string
	// ArgoCDAgent is argocd-agent's release, for the principal. It's
	// installed with Crucible, and is optional in the same way.
	ArgoCDAgent string
	// ExternalDNS is external-dns's release. It's optional, like
	// Crucible.
	ExternalDNS string
	// VaultOperator is bank-vaults' vault-operator release, which runs
	// OpenBao, and ExternalSecrets External Secrets Operator's. Both are
	// installed with --secrets openbao, and are optional like Crucible.
	VaultOperator   string
	ExternalSecrets string
	// Gatekeeper is OPA Gatekeeper's release. It's optional, like
	// Crucible.
	Gatekeeper string
	// ImageUpdater is Argo CD Image Updater's release. It's optional, like
	// Crucible.
	ImageUpdater string
	// RenovateOperator is renovate-operator's release. It's optional,
	// like Crucible.
	RenovateOperator string
	// Pivot is the release of pivot itself that ran, which the README
	// lists if it's a release (see PivotRelease), so Renovate can say when
	// there's a newer one. It isn't a component: Resolve leaves it alone.
	Pivot string
}

// PivotRepo is the GitHub repo pivot is released from.
const PivotRepo = "hyperspike/pivot"

// releaseTag matches a release tag, such as v0.8.0, and not a build from a
// commit, which is named for its short ID.
var releaseTag = regexp.MustCompile(`^v[0-9]+\.[0-9]+\.[0-9]+(-[0-9A-Za-z.-]+)?$`)

// PivotRelease reports whether version, pivot's own, is a release's.
func PivotRelease(version string) bool {
	return releaseTag.MatchString(version)
}

// DefaultVersions are the releases this version of pivot installs and was
// tested with. Bump them together, in their own commit, along with their
// charts in chart.DefaultPins.
var DefaultVersions = Versions{
	ArgoCD:           "v3.6.4",
	CertManager:      "v1.21.3",
	ValkeyOperator:   "v0.6.0",
	CNPG:             "v1.31.0",
	ForgeOperator:    "v0.10.4",
	Crucible:         "v0.3.0",
	ArgoCDAgent:      "v0.11.1",
	ExternalDNS:      "v0.24.0",
	VaultOperator:    "v1.24.1",
	ExternalSecrets:  "v3.0.0",
	Gatekeeper:       "v3.24.0",
	ImageUpdater:     "v1.5.1",
	RenovateOperator: "7.2.0",
}

// component is one entry of Versions, with the GitHub repo it is released
// from. An optional one is installed only when its version is set.
type component struct {
	name     string
	repo     string
	version  *string
	optional bool
}

func (v *Versions) components() []component {
	return []component{
		{"Argo CD", "argoproj/argo-cd", &v.ArgoCD, false},
		{"cert-manager", "cert-manager/cert-manager", &v.CertManager, false},
		{"valkey-operator", "hyperspike/valkey-operator", &v.ValkeyOperator, false},
		{"cloudnative-pg", "cloudnative-pg/cloudnative-pg", &v.CNPG, false},
		{"forge-operator", "hyperspike/forge-operator", &v.ForgeOperator, false},
		{"crucible", "hyperspike/crucible", &v.Crucible, true},
		{"argocd-agent", "argoproj-labs/argocd-agent", &v.ArgoCDAgent, true},
		{"external-dns", "kubernetes-sigs/external-dns", &v.ExternalDNS, true},
		{"vault-operator", "bank-vaults/vault-operator", &v.VaultOperator, true},
		{"external-secrets", "external-secrets/external-secrets", &v.ExternalSecrets, true},
		{"gatekeeper", "open-policy-agent/gatekeeper", &v.Gatekeeper, true},
		{"argocd-image-updater", "argoproj-labs/argocd-image-updater", &v.ImageUpdater, true},
		{"renovate-operator", "mogenius/renovate-operator", &v.RenovateOperator, true},
	}
}

// Resolve fills in empty versions from DefaultVersions and replaces Latest
// with the newest GitHub release. An optional component left empty stays
// empty: it isn't installed. It returns the resolved copy.
func (v Versions) Resolve() (Versions, error) {
	defaults := DefaultVersions.components()
	for i, c := range v.components() {
		if c.optional && *c.version == "" {
			continue
		}
		switch *c.version {
		case "":
			*c.version = *defaults[i].version
		case Latest:
			tag, err := getLatest(githubAPI + "/repos/" + c.repo + "/releases/latest")
			if err != nil {
				return v, fmt.Errorf("resolving the latest %s release: %w", c.name, err)
			}
			*c.version = tag
		}
		if !validTag(*c.version) {
			return v, fmt.Errorf("invalid %s version %q: want a release tag such as v1.2.3", c.name, *c.version)
		}
	}
	return v, nil
}

// tagRE matches the characters a release tag may use. Tags go into
// download URLs, so anything that could change a URL's path, query or
// fragment is refused.
var tagRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._+-]*$`)

// validTag reports whether tag is safe to put in a download URL.
func validTag(tag string) bool {
	return tagRE.MatchString(tag) && !strings.Contains(tag, "..")
}

// Markdown lists the versions as a table, for the infra repo's README.
func (v Versions) Markdown() string {
	var b strings.Builder
	b.WriteString("| Component | Version |\n|---|---|\n")
	if PivotRelease(v.Pivot) {
		b.WriteString(PivotRow(v.Pivot))
	}
	for _, c := range v.components() {
		if *c.version == "" {
			continue
		}
		fmt.Fprintf(&b, "| [%s](https://github.com/%s) | [%s](https://github.com/%s/releases/tag/%s) |\n",
			c.name, c.repo, *c.version, c.repo, *c.version)
	}
	return b.String()
}

// PivotRow is the README's row for pivot itself at release tag, which
// ReadmeVersion and SetReadmeVersion read and write as they do a
// component's.
func PivotRow(tag string) string {
	return fmt.Sprintf("| [pivot](https://github.com/%s) | [%s](https://github.com/%s/releases/tag/%s) |\n",
		PivotRepo, tag, PivotRepo, tag)
}

type githubRelease struct {
	TagName string `json:"tag_name"`
}

var githubClient = &http.Client{Timeout: 30 * time.Second}

// githubAPI is the GitHub API base URL; tests point it at a fake.
var githubAPI = "https://api.github.com"

// getLatest returns the tag of the latest release at url, a GitHub
// releases/latest API URL. It authenticates with GITHUB_TOKEN when that is
// set, since anonymous calls are limited to 60 an hour per IP.
func getLatest(url string) (string, error) {
	req, err := http.NewRequest(http.MethodGet, url, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	if token := os.Getenv("GITHUB_TOKEN"); token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	res, err := githubClient.Do(req)
	if err != nil {
		return "", err
	}
	defer func() { _ = res.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(res.Body, 1<<20))
	if err != nil {
		return "", err
	}
	if res.StatusCode != http.StatusOK {
		return "", fmt.Errorf("GET %s: %s: %s", url, res.Status, strings.TrimSpace(string(body)))
	}
	latest := githubRelease{}
	if err := json.Unmarshal(body, &latest); err != nil {
		return "", err
	}
	if latest.TagName == "" {
		return "", fmt.Errorf("GET %s: no tag_name in response", url)
	}
	return latest.TagName, nil
}
