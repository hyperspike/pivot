package chart

import (
	"bytes"
	"embed"
	"fmt"
	"strings"
	"sync"

	"github.com/ProtonMail/go-crypto/openpgp"
)

// keys holds each upstream publisher's chart signing key, as it publishes
// it. Where each came from, and how to check it, is in keys/README.md.
//
//go:embed keys/*.asc
var keys embed.FS

// The components, by the names pivot calls them.
const (
	ArgoCD         = "argo-cd"
	CertManager    = "cert-manager"
	CloudNativePG  = "cloudnative-pg"
	ValkeyOperator = "valkey-operator"
	ForgeOperator  = "forge-operator"
	// Crucible is crucible-operator, which a hub runs to bootstrap
	// workload clusters. pivot installs it only with --crucible.
	Crucible = "crucible"
	// ArgoCDAgent is argocd-agent's principal, which workload clusters'
	// agents connect to. It's installed with Crucible.
	ArgoCDAgent = "argocd-agent-principal"
	// ExternalDNS publishes the Ingresses' hosts with a DNS provider.
	// pivot installs it only with --external-dns.
	ExternalDNS = "external-dns"
	// VaultOperator is bank-vaults' vault-operator, which runs OpenBao.
	// pivot installs it, and ExternalSecrets, only with --secrets openbao.
	VaultOperator = "vault-operator"
	// ExternalSecrets is External Secrets Operator, which syncs secrets
	// from OpenBao into Secrets.
	ExternalSecrets = "external-secrets"
	// Gatekeeper is OPA Gatekeeper, which checks objects against policy.
	// pivot installs it only with --gatekeeper.
	Gatekeeper = "gatekeeper"
	// ImageUpdater is Argo CD Image Updater, which commits new image tags
	// from the forge's registry to the infra repo. pivot installs it only
	// with --image-updater.
	ImageUpdater = "argocd-image-updater"
	// RenovateOperator is mogenius's renovate-operator, which runs
	// Renovate as Jobs, on a schedule.
	RenovateOperator = "renovate-operator"
)

// source is a Source before its keys are loaded.
type source struct {
	chart, repository, keyFile string
	fingerprints               []string
}

// archive is whether s is a chart archive's URL in a classic Helm
// repository (Source.Archive): an OCI repository has no scheme.
func (s source) archive() bool { return strings.HasPrefix(s.repository, "https://") }

// The components' charts, by the name pivot calls the component. Each is
// pushed with helm push, so its .prov is a layer of the OCI artifact.
//
// argocd-agent, external-dns, vault-operator and renovate-operator sign their charts with
// cosign and publish no .prov, so pivot checks their charts only against the
// pinned digest. External Secrets Operator publishes a .prov, but not the
// key that signs it, so its chart is checked the same way.
// Check the signature by hand before pinning a new one: see keys/README.md.
//
// Gatekeeper publishes its chart only in a classic Helm repository, and
// doesn't sign it, so pivot downloads the archive and checks it against the
// pinned digest. Compare it with the chart in Gatekeeper's git tag before
// pinning a new one: see keys/README.md.
var sources = map[string]source{
	ArgoCD: {ArgoCD, "ghcr.io/argoproj/argo-helm/argo-cd",
		"argo-helm.asc", []string{"2B8F22F57260EFA67BE1C5824B11F800CD9D2252"}},
	CertManager: {CertManager, "quay.io/jetstack/charts/cert-manager",
		"cert-manager.asc", []string{"1020CF3C033D4F35BAE1C19E1226061C665DF13E"}},
	CloudNativePG: {CloudNativePG, "ghcr.io/cloudnative-pg/charts/cloudnative-pg",
		"cloudnative-pg.asc", []string{"699875E68BBFC9800CBD86AEE3C68F93B50C5EC0"}},
	ValkeyOperator: {ValkeyOperator, "ghcr.io/hyperspike/charts/valkey-operator",
		"hyperspike.asc", []string{"55BFF4B5AB35D4F36BE2AB6A5B950B7F0061721A"}},
	ForgeOperator: {ForgeOperator, "ghcr.io/hyperspike/charts/forge-operator",
		"hyperspike.asc", []string{"55BFF4B5AB35D4F36BE2AB6A5B950B7F0061721A"}},
	Crucible: {Crucible, "ghcr.io/hyperspike/charts/crucible",
		"hyperspike.asc", []string{"55BFF4B5AB35D4F36BE2AB6A5B950B7F0061721A"}},
	ImageUpdater: {ImageUpdater, "ghcr.io/argoproj/argo-helm/argocd-image-updater",
		"argo-helm.asc", []string{"2B8F22F57260EFA67BE1C5824B11F800CD9D2252"}},
	ArgoCDAgent:   {chart: ArgoCDAgent, repository: "ghcr.io/argoproj-labs/argocd-agent/argocd-agent-principal"},
	ExternalDNS:   {chart: ExternalDNS, repository: "registry.k8s.io/external-dns/charts/external-dns"},
	VaultOperator: {chart: VaultOperator, repository: "ghcr.io/bank-vaults/helm-charts/vault-operator"},
	ExternalSecrets: {chart: ExternalSecrets,
		repository: "ghcr.io/external-secrets/charts/external-secrets"},
	RenovateOperator: {chart: RenovateOperator, repository: "ghcr.io/mogenius/helm-charts/renovate-operator"},
	Gatekeeper: {chart: Gatekeeper,
		repository: "https://open-policy-agent.github.io/gatekeeper/charts/gatekeeper-" + VersionPlaceholder + ".tgz"},
}

// Sources returns the components' charts, by the name pivot calls the
// component, with their signing keys. The keys are loaded the first time
// it's called, so a bad key fails the commands that pull charts, not
// every command.
func Sources() (map[string]Source, error) { return loadSources() }

var loadSources = sync.OnceValues(func() (map[string]Source, error) {
	out := make(map[string]Source, len(sources))
	for name, s := range sources {
		if s.keyFile == "" {
			out[name] = Source{Chart: s.chart, Repository: s.repository, Archive: s.archive()}
			continue
		}
		signers, err := loadSigners(s.keyFile, s.fingerprints...)
		if err != nil {
			return nil, err
		}
		out[name] = Source{Chart: s.chart, Repository: s.repository, Signers: signers}
	}
	return out, nil
})

// DefaultPins are the charts of the releases in git.DefaultVersions: the
// ones this pivot release installs and was tested with. Bump them with
// git.DefaultVersions, in the same commit, and check each against its
// signature first (go test ./internal/chart -run Upstream, with
// PIVOT_TEST_UPSTREAM=1).
var DefaultPins = map[string]Pin{
	ArgoCD: {
		Version:    "10.20.14",
		AppVersion: "v3.6.7",
		Digest:     "sha256:7968492da54e6185dfcdb87d51b15cea29b8a07025e263111d20bc77a2e5fb43",
	},
	CertManager: {
		Version:    "v1.22.0",
		AppVersion: "v1.22.0",
		Digest:     "sha256:32282a777ad6a5719960dc9792877520bfa209dd5344e27f642860f28bd19301",
	},
	CloudNativePG: {
		Version:    "0.30.0",
		AppVersion: "1.31.0",
		Digest:     "sha256:993da831f6ef8dd38b8d22da88a4c21fc4d5a520c02a1ceee4cde4f593e77c3c",
	},
	ValkeyOperator: {
		Version:    "0.7.1",
		AppVersion: "v0.7.1",
		Digest:     "sha256:9de8b57b9c8e845212b146763e28a5b8670f5853c5c54d6cb091ca67b525ce2c",
	},
	ForgeOperator: {
		Version:    "0.11.1",
		AppVersion: "v0.11.1",
		Digest:     "sha256:82e0b0a27ecfeb1be2849b4bc558bda1a41db90414a363719fd68b739906a340",
	},
	Crucible: {
		Version:    "0.3.0",
		AppVersion: "v0.3.0",
		Digest:     "sha256:fce721d3ddd796cb53ac4d87f95f7338dab40c360746761f522e10c4d2dde29f",
	},
	// Release is the version crucible's workload clusters run: bump it, and
	// image.tag in values/argocd-agent-principal.yaml, with crucible.
	ArgoCDAgent: {
		Version:    "0.3.9",
		AppVersion: "v0.10.0",
		Release:    "v0.11.1",
		Digest:     "sha256:1dbd93a8de90f336a5862efc49d7841165d5b1a45e41309877cd66b041bb8c2e",
	},
	ExternalDNS: {
		Version:    "1.24.0",
		AppVersion: "0.24.0",
		Digest:     "sha256:5bd5e88c90ff1cbf60317f09c81e4e5f5d399078318f5fd9719568d7ee3ff607",
	},
	VaultOperator: {
		Version:    "1.25.0",
		AppVersion: "v1.25.0",
		Digest:     "sha256:fef2f2f8577980fe0143bde7f13f0277d36e459d494ae5833eeaf750cdd9e1a0",
	},
	ExternalSecrets: {
		Version:    "3.0.0",
		AppVersion: "v3.0.0",
		Digest:     "sha256:94fd12937d82a2c26b809b1bf4b1d1425f89ee10d9e9ff420d45891f3cbed56a",
	},
	ImageUpdater: {
		Version:    "1.5.4",
		AppVersion: "v1.5.1",
		Digest:     "sha256:9bfbe0975975798ee9e78ceb19c9e8f0682acf2c5c69b7e7e4eca1d53cd40fe0",
	},
	RenovateOperator: {
		Version:    "7.2.0",
		AppVersion: "7.2.0",
		Digest:     "sha256:d6d2fcbd24cbf4c458262f4c71ed5bc4d3892dc14e12ba1f8222332a3192e6ca",
	},
	Gatekeeper: {
		Version:    "3.24.0",
		AppVersion: "v3.24.0",
		Digest:     "sha256:f27fd9b217c8f6743418acbd9f6d5e9940c8f4d56791370b627e7cc71966c28b",
	},
}

// loadSigners returns the keys in keys/file with the given fingerprints.
// A file can hold more keys than a chart may be signed with, so only the
// ones named are trusted, and a fingerprint that isn't there is a bug.
func loadSigners(file string, fingerprints ...string) (openpgp.EntityList, error) {
	b, err := keys.ReadFile("keys/" + file)
	if err != nil {
		return nil, err
	}
	all, err := openpgp.ReadArmoredKeyRing(bytes.NewReader(b))
	if err != nil {
		return nil, fmt.Errorf("chart signing keys %s: %w", file, err)
	}
	var out openpgp.EntityList
	for _, fp := range fingerprints {
		found := false
		for _, e := range all {
			if fingerprint(e) == fp {
				out = append(out, e)
				found = true
				break
			}
		}
		if !found {
			return nil, fmt.Errorf("chart signing keys %s: no key %s", file, fp)
		}
	}
	return out, nil
}
