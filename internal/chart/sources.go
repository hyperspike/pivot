package chart

import (
	"bytes"
	"embed"
	"fmt"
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
)

// source is a Source before its keys are loaded.
type source struct {
	chart, repository, keyFile string
	fingerprints               []string
}

// The components' charts, by the name pivot calls the component. Each is
// pushed with helm push, so its .prov is a layer of the OCI artifact.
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
}

// Sources returns the components' charts, by the name pivot calls the
// component, with their signing keys. The keys are loaded the first time
// it's called, so a bad key fails the commands that pull charts, not
// every command.
func Sources() (map[string]Source, error) { return loadSources() }

var loadSources = sync.OnceValues(func() (map[string]Source, error) {
	out := make(map[string]Source, len(sources))
	for name, s := range sources {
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
		Version:    "10.20.6",
		AppVersion: "v3.6.4",
		Digest:     "sha256:0dca68ac8ccf565d40c56cff2b9e6a2a6495f6ade3754baa4f94e5cf7cfa33ad",
	},
	CertManager: {
		Version:    "v1.21.3",
		AppVersion: "v1.21.3",
		Digest:     "sha256:9ec67938b2981d8b333af61b3fcf53e26b4f6f5deb7ccda3de4ea116bb373a17",
	},
	CloudNativePG: {
		Version:    "0.29.2",
		AppVersion: "1.30.2",
		Digest:     "sha256:9df3f074ecaa8af10277ad155899470618ea9a565d7c7c48187bdc7887655960",
	},
	ValkeyOperator: {
		Version:    "0.3.1",
		AppVersion: "v0.3.1",
		Digest:     "sha256:e0c28a3e27ea7271247d3f302c243ada7e4424925f1eb59cc9425552a7fb43b6",
	},
	ForgeOperator: {
		Version:    "0.7.0",
		AppVersion: "v0.7.0",
		Digest:     "sha256:4f0b6064e6aff92ff2d4a429cf27366d0f590ef8f9c48e43925aa6d8b42530f5",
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
