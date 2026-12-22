// Package chart pulls Helm charts from their upstream OCI registries and
// checks them before pivot uses them: the chart archive's digest against the
// one this pivot release pins, and its provenance (.prov) signature against
// the upstream publisher's key, which pivot carries with it.
//
// This is where a new chart is let in (#164). Argo CD can't check a Helm
// chart's signature yet, so once a chart is pushed to the Forge it's pinned
// by digest in signed git, and what Argo CD syncs is what was checked here.
package chart

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/ProtonMail/go-crypto/openpgp"
	"github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"oras.land/oras-go/v2"
	"oras.land/oras-go/v2/content"
	"oras.land/oras-go/v2/registry/remote"
	"oras.land/oras-go/v2/registry/remote/auth"
	"sigs.k8s.io/yaml"
)

// The media types helm push writes.
const (
	ConfigMediaType     = "application/vnd.cncf.helm.config.v1+json"
	ChartMediaType      = "application/vnd.cncf.helm.chart.content.v1.tar+gzip"
	ProvenanceMediaType = "application/vnd.cncf.helm.chart.provenance.v1.prov"
)

// Size limits, checked against the registry's descriptors before anything
// is downloaded. The largest chart pivot installs, Argo CD's, is about
// 250 KiB.
const (
	maxManifestSize   = 4 << 20
	maxChartSize      = 16 << 20
	maxProvenanceSize = 1 << 20
)

// Source is where a chart is published, and who may sign it.
type Source struct {
	// Chart is the chart's name, as in its Chart.yaml.
	Chart string
	// Repository is the OCI repository the chart is pushed to, without a
	// scheme or tag, e.g. "ghcr.io/argoproj/argo-helm/argo-cd". For a
	// chart in a classic Helm repository, it's the archive's URL, with
	// VersionPlaceholder where the version goes, and Archive is set.
	Repository string
	// Archive is whether Repository is the URL of the chart's archive in a
	// classic Helm repository, served over HTTPS, and not an OCI
	// repository. Such a chart has no OCI manifest, and is checked only
	// against its pinned digest.
	Archive bool
	// Signers are the keys a chart's .prov may be signed with. When there
	// are any, a chart without a valid signature by one of them is refused.
	Signers openpgp.EntityList
}

// Pin is a chart version this pivot release was tested with.
type Pin struct {
	// Version is the chart's version.
	Version string
	// AppVersion is the chart's appVersion: the release of the component
	// it installs, which is what pivot's --*-version flags name.
	AppVersion string
	// Release is the component's release, if pivot's values install another
	// one than the chart's appVersion. Use ComponentRelease to read it.
	Release string
	// Digest is the chart archive's (.tgz) digest. It's what a .prov
	// signs, so it's the same wherever the chart is copied, unlike the
	// OCI manifest's digest.
	Digest digest.Digest
}

// ComponentRelease is the release of the component pivot installs with the
// chart.
func (p Pin) ComponentRelease() string {
	if p.Release != "" {
		return p.Release
	}
	return p.AppVersion
}

// Chart is a pulled and checked chart.
type Chart struct {
	Name       string
	Version    string
	AppVersion string
	// Archive is the chart's .tgz, and Provenance its .prov, if it has one.
	Archive    []byte
	Provenance []byte
	// Digest is Archive's digest.
	Digest digest.Digest
	// Signer is the fingerprint of the key that signed Provenance, in
	// upper-case hex, or empty if the chart wasn't checked against a
	// signature.
	Signer string
}

// upstream is src's upstream repository.
func upstream(src Source) (*remote.Repository, error) {
	repo, err := remote.NewRepository(src.Repository)
	if err != nil {
		return nil, fmt.Errorf("chart %s: %w", src.Chart, err)
	}
	// Anonymous: every chart pivot installs is public. auth.Client still
	// does the registry's token exchange, which ghcr.io and quay.io need
	// even for public repositories. Not retry.DefaultClient: pivot run
	// retries a failed pull itself, and the two would multiply.
	repo.Client = &auth.Client{Client: http.DefaultClient, Cache: auth.NewCache()}
	return repo, nil
}

// Pull pulls version of src's chart from its upstream registry and checks
// it: against want, if it isn't empty, and against src.Signers, if there
// are any. One of the two is required.
func Pull(ctx context.Context, src Source, version string, want digest.Digest) (*Chart, error) {
	if src.Archive {
		return pullArchive(ctx, http.DefaultClient, src, version, want)
	}
	repo, err := upstream(src)
	if err != nil {
		return nil, err
	}
	return pull(ctx, repo, src, version, want)
}

// PullPinned pulls the chart p pins and checks it against p.
func PullPinned(ctx context.Context, src Source, p Pin) (*Chart, error) {
	if src.Archive {
		c, err := pullArchive(ctx, http.DefaultClient, src, p.Version, p.Digest)
		if err != nil {
			return nil, err
		}
		return checkAppVersion(c, p)
	}
	repo, err := upstream(src)
	if err != nil {
		return nil, err
	}
	return pullPinned(ctx, repo, src, p)
}

func pullPinned(ctx context.Context, target oras.ReadOnlyTarget, src Source, p Pin) (*Chart, error) {
	c, err := pull(ctx, target, src, p.Version, p.Digest)
	if err != nil {
		return nil, err
	}
	return checkAppVersion(c, p)
}

// checkAppVersion returns c if its appVersion is the one p pins.
func checkAppVersion(c *Chart, p Pin) (*Chart, error) {
	if p.AppVersion != "" && c.AppVersion != p.AppVersion {
		return nil, fmt.Errorf("chart %s %s: appVersion is %q, pinned %q", c.Name, c.Version, c.AppVersion, p.AppVersion)
	}
	return c, nil
}

func pull(ctx context.Context, target oras.ReadOnlyTarget, src Source, version string, want digest.Digest) (*Chart, error) {
	name := src.Chart + " " + version
	if want == "" && len(src.Signers) == 0 {
		return nil, fmt.Errorf("chart %s: no digest pinned and no signing key, so there's nothing to check it against", name)
	}
	if want != "" {
		if err := want.Validate(); err != nil {
			return nil, fmt.Errorf("chart %s: pinned digest: %w", name, err)
		}
	}

	desc, raw, err := oras.FetchBytes(ctx, target, Tag(version), oras.FetchBytesOptions{MaxBytes: maxManifestSize})
	if err != nil {
		return nil, fmt.Errorf("chart %s: fetching the manifest: %w", name, &FetchError{Err: err})
	}
	if desc.MediaType != ocispec.MediaTypeImageManifest {
		return nil, fmt.Errorf("chart %s: manifest media type is %q, not an OCI image manifest", name, desc.MediaType)
	}
	var m ocispec.Manifest
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, fmt.Errorf("chart %s: reading the manifest: %w", name, err)
	}
	if m.Config.MediaType != ConfigMediaType {
		return nil, fmt.Errorf("chart %s: config media type is %q, so it isn't a Helm chart", name, m.Config.MediaType)
	}
	var chartLayer, provLayer *ocispec.Descriptor
	for i := range m.Layers {
		l := &m.Layers[i]
		switch l.MediaType {
		case ChartMediaType:
			if chartLayer != nil {
				return nil, fmt.Errorf("chart %s: the manifest has more than one chart layer", name)
			}
			chartLayer = l
		case ProvenanceMediaType:
			if provLayer != nil {
				return nil, fmt.Errorf("chart %s: the manifest has more than one provenance layer", name)
			}
			provLayer = l
		}
	}
	if chartLayer == nil {
		return nil, fmt.Errorf("chart %s: the manifest has no chart layer", name)
	}
	// Checking the layer's digest here, before fetching it, fails early.
	// content.FetchAll checks the bytes against it too.
	if want != "" && chartLayer.Digest != want {
		return nil, fmt.Errorf("chart %s: digest is %s, pinned %s", name, chartLayer.Digest, want)
	}

	archive, err := fetch(ctx, target, *chartLayer, maxChartSize)
	if err != nil {
		return nil, fmt.Errorf("chart %s: fetching the chart: %w", name, err)
	}
	c := &Chart{Archive: archive, Digest: chartLayer.Digest}

	if provLayer != nil {
		if c.Provenance, err = fetch(ctx, target, *provLayer, maxProvenanceSize); err != nil {
			return nil, fmt.Errorf("chart %s: fetching the provenance file: %w", name, err)
		}
	}
	if len(src.Signers) > 0 {
		if c.Provenance == nil {
			return nil, fmt.Errorf("chart %s: %w", name, ErrUnsigned)
		}
		if c.Signer, err = verifyProvenance(c.Provenance, src.Chart, version, c.Archive, src.Signers); err != nil {
			return nil, fmt.Errorf("chart %s: %w", name, err)
		}
	}

	// The chart's metadata comes from the Chart.yaml in the archive, which
	// the pin and the signature cover. The config blob is a copy of it
	// that neither covers, so it's only checked against it.
	meta, err := chartYAML(archive)
	if err != nil {
		return nil, fmt.Errorf("chart %s: %w", name, err)
	}
	if meta.Name != src.Chart || meta.Version != version {
		return nil, fmt.Errorf("chart %s: the archive is %s %s", name, meta.Name, meta.Version)
	}
	raw, err = fetch(ctx, target, m.Config, maxManifestSize)
	if err != nil {
		return nil, fmt.Errorf("chart %s: fetching the config: %w", name, err)
	}
	var config metadata
	if err := json.Unmarshal(raw, &config); err != nil {
		return nil, fmt.Errorf("chart %s: reading the config: %w", name, err)
	}
	if config != meta {
		return nil, fmt.Errorf("chart %s: the registry's config (%s %s, appVersion %q) doesn't match the archive's Chart.yaml (%s %s, appVersion %q)",
			name, config.Name, config.Version, config.AppVersion, meta.Name, meta.Version, meta.AppVersion)
	}
	c.Name, c.Version, c.AppVersion = meta.Name, meta.Version, meta.AppVersion
	return c, nil
}

// metadata is the part of a Chart.yaml pivot checks.
type metadata struct {
	Name       string `json:"name"`
	Version    string `json:"version"`
	AppVersion string `json:"appVersion"`
}

// Limits on reading a chart archive. maxUnpackedSize bounds the whole
// decompressed stream, which has to be read past every file before
// Chart.yaml.
const (
	maxUnpackedSize  = 64 << 20
	maxChartYAMLSize = 1 << 20
)

// chartYAML reads the chart's Chart.yaml from archive, a chart .tgz:
// <dir>/Chart.yaml, not a subchart's.
func chartYAML(archive []byte) (metadata, error) {
	var meta metadata
	gz, err := gzip.NewReader(bytes.NewReader(archive))
	if err != nil {
		return meta, fmt.Errorf("reading the archive: %w", err)
	}
	tr := tar.NewReader(io.LimitReader(gz, maxUnpackedSize))
	var found []byte
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return meta, fmt.Errorf("reading the archive: %w", err)
		}
		dir, file, ok := strings.Cut(strings.TrimPrefix(h.Name, "./"), "/")
		if !ok || dir == "" || file != "Chart.yaml" || h.Typeflag != tar.TypeReg {
			continue
		}
		if found != nil {
			return meta, errors.New("the archive has more than one Chart.yaml")
		}
		if h.Size > maxChartYAMLSize {
			return meta, fmt.Errorf("the archive's Chart.yaml is %d bytes, more than the %d allowed", h.Size, maxChartYAMLSize)
		}
		if found, err = io.ReadAll(tr); err != nil {
			return meta, fmt.Errorf("reading the archive's Chart.yaml: %w", err)
		}
	}
	if found == nil {
		return meta, errors.New("the archive has no Chart.yaml")
	}
	if err := yaml.Unmarshal(found, &meta); err != nil {
		return meta, fmt.Errorf("reading the archive's Chart.yaml: %w", err)
	}
	return meta, nil
}

// ErrUnsigned is returned for a chart that has no provenance file but
// must be signed.
var ErrUnsigned = errors.New("the chart has no provenance file, and it must be signed")

// FetchError is an error fetching from a chart's registry, such as a
// dropped connection or a 404, as opposed to an error checking what was
// fetched. Only a FetchError can mean the registry couldn't be reached.
type FetchError struct{ Err error }

func (e *FetchError) Error() string { return e.Err.Error() }
func (e *FetchError) Unwrap() error { return e.Err }

func fetch(ctx context.Context, f content.Fetcher, d ocispec.Descriptor, limit int64) ([]byte, error) {
	if d.Size < 0 || d.Size > limit {
		return nil, fmt.Errorf("%s is %d bytes, more than the %d allowed", d.Digest, d.Size, limit)
	}
	b, err := content.FetchAll(ctx, f, d)
	if err != nil {
		return nil, &FetchError{Err: err}
	}
	return bytes.Clone(b), nil
}
