package chart

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"helm.sh/helm/v4/pkg/chart/v2/loader"
	"oras.land/oras-go/v2"
	"oras.land/oras-go/v2/content"
	"oras.land/oras-go/v2/registry/remote"
	"oras.land/oras-go/v2/registry/remote/auth"
)

// The annotations helm push sets on a chart's manifest. pivot leaves out
// the others, org.opencontainers.image.created above all, so that a chart's
// manifest, and so its digest, is the same every time it's pushed.
const (
	titleAnnotation   = "org.opencontainers.image.title"
	versionAnnotation = "org.opencontainers.image.version"
)

// Artifact is a chart laid out the way helm push lays it out: a config blob
// holding the chart's metadata, the chart archive, and its provenance file
// if it has one.
type Artifact struct {
	Config   []byte
	Manifest []byte
	// Digest is Manifest's digest: what a chart pushed as this artifact is
	// pinned by.
	Digest digest.Digest
	blobs  []blob
}

type blob struct {
	desc ocispec.Descriptor
	data []byte
}

// Artifact returns the OCI artifact c is pushed as. Everything in it comes
// from c's archive and provenance file, so it's covered by the pin and the
// signature c was checked against, and it's the same wherever and
// whenever c is pushed: its digest can be pinned before it's pushed.
func (c *Chart) Artifact() (*Artifact, error) {
	ch, err := loader.LoadArchive(bytes.NewReader(c.Archive))
	if err != nil {
		return nil, fmt.Errorf("chart %s %s: %w", c.Name, c.Version, err)
	}
	// What helm push writes as the config: the chart's Chart.yaml, as
	// JSON. The registry's copy, which Pull checks but nothing signs, is
	// left behind.
	config, err := json.Marshal(ch.Metadata)
	if err != nil {
		return nil, fmt.Errorf("chart %s %s: %w", c.Name, c.Version, err)
	}
	a := &Artifact{Config: config}
	add := func(mediaType string, b []byte) ocispec.Descriptor {
		d := ocispec.Descriptor{MediaType: mediaType, Digest: digest.FromBytes(b), Size: int64(len(b))}
		a.blobs = append(a.blobs, blob{d, b})
		return d
	}
	m := ocispec.Manifest{
		MediaType: ocispec.MediaTypeImageManifest,
		Config:    add(ConfigMediaType, config),
		Layers:    []ocispec.Descriptor{add(ChartMediaType, c.Archive)},
		Annotations: map[string]string{
			titleAnnotation:   c.Name,
			versionAnnotation: c.Version,
		},
	}
	m.SchemaVersion = 2
	if c.Provenance != nil {
		m.Layers = append(m.Layers, add(ProvenanceMediaType, c.Provenance))
	}
	if a.Manifest, err = json.Marshal(m); err != nil {
		return nil, fmt.Errorf("chart %s %s: %w", c.Name, c.Version, err)
	}
	a.Digest = digest.FromBytes(a.Manifest)
	return a, nil
}

// Tag is the tag a chart's version is pushed as. Helm replaces "+", which
// a tag can't hold, with "_".
func Tag(version string) string { return strings.ReplaceAll(version, "+", "_") }

// Push pushes c to target, tagged with its version, and reads it back. It
// returns the manifest's descriptor, whose digest is c's Artifact().Digest.
func Push(ctx context.Context, target oras.Target, c *Chart) (ocispec.Descriptor, error) {
	a, err := c.Artifact()
	if err != nil {
		return ocispec.Descriptor{}, err
	}
	name := c.Name + " " + c.Version
	for _, b := range a.blobs {
		exists, err := target.Exists(ctx, b.desc)
		if err != nil {
			return ocispec.Descriptor{}, fmt.Errorf("chart %s: checking for %s: %w", name, b.desc.Digest, err)
		}
		if exists {
			continue
		}
		if err := target.Push(ctx, b.desc, bytes.NewReader(b.data)); err != nil {
			return ocispec.Descriptor{}, fmt.Errorf("chart %s: pushing %s: %w", name, b.desc.Digest, err)
		}
	}
	desc, err := oras.TagBytes(ctx, target, ocispec.MediaTypeImageManifest, a.Manifest, Tag(c.Version))
	if err != nil {
		return ocispec.Descriptor{}, fmt.Errorf("chart %s: pushing the manifest: %w", name, err)
	}
	// Read it back by tag, as Argo CD will by digest: the registry must
	// serve the manifest pivot pushed, and the chart and provenance in it
	// must still check out.
	got, err := oras.Resolve(ctx, target, Tag(c.Version), oras.DefaultResolveOptions)
	if err != nil {
		return ocispec.Descriptor{}, fmt.Errorf("chart %s: reading back the tag: %w", name, err)
	}
	if got.Digest != a.Digest {
		return ocispec.Descriptor{}, fmt.Errorf("chart %s: the registry tags %s, pushed %s", name, got.Digest, a.Digest)
	}
	raw, err := content.FetchAll(ctx, target, got)
	if err != nil {
		return ocispec.Descriptor{}, fmt.Errorf("chart %s: reading back the manifest: %w", name, err)
	}
	if !bytes.Equal(raw, a.Manifest) {
		return ocispec.Descriptor{}, fmt.Errorf("chart %s: the registry serves a different manifest than was pushed", name)
	}
	return desc, nil
}

// Forge is a forge's package registry that pivot pushes charts to: Gitea's
// or Forgejo's, or Hagane's.
type Forge struct {
	// Host is where pivot reaches the forge, e.g. "localhost:3000" through
	// a port-forward. It's HTTPS unless PlainHTTP.
	Host string
	// PlainHTTP is for a forge pivot reaches over plain HTTP: Hagane's pod,
	// whose Ingress terminates TLS.
	PlainHTTP bool
	// Owner is where the charts are pushed to: a user or organization on
	// Gitea, whose packages' readers and writers may pull and push them,
	// or an org's repo on Hagane, such as infra/charts, whose registry is
	// per repo.
	Owner string
	// Client trusts the forge's certificate.
	Client *http.Client
	// Username and Password are the account pivot pushes as.
	Username, Password string
}

// imageNameRE matches a name Gitea accepts for a container image.
var imageNameRE = regexp.MustCompile(`^[a-z0-9]+(?:[._-][a-z0-9]+)*$`)

// Repository is the repository chart is pushed to:
// <Host>/<Owner>/<chart>, the same path Argo CD pulls it from at the
// forge's in-cluster host.
func (f Forge) Repository(chart string) (*remote.Repository, error) {
	valid := imageNameRE.MatchString(chart)
	for _, part := range strings.Split(f.Owner, "/") {
		valid = valid && imageNameRE.MatchString(part)
	}
	if !valid {
		return nil, fmt.Errorf("chart %s: %q/%q isn't a repository name the forge accepts", chart, f.Owner, chart)
	}
	repo, err := remote.NewRepository(f.Host + "/" + f.Owner + "/" + chart)
	if err != nil {
		return nil, fmt.Errorf("chart %s: %w", chart, err)
	}
	repo.PlainHTTP = f.PlainHTTP
	scheme := "https"
	if f.PlainHTTP {
		scheme = "http"
	}
	var base http.RoundTripper
	if f.Client != nil {
		base = f.Client.Transport
	}
	if base == nil {
		base = http.DefaultTransport
	}
	host := f.Host
	repo.Client = &auth.Client{
		Client: &http.Client{
			// Not f.Client's timeout, which is for quick API calls: this
			// one bounds a whole blob upload. Not retry.NewTransport:
			// pivot run retries a failed push itself, and the two would
			// multiply.
			Timeout:   PushTimeout,
			Transport: &realmTransport{base: base, scheme: scheme, host: host},
		},
		Cache: auth.NewCache(),
		Credential: func(_ context.Context, h string) (auth.Credential, error) {
			// Only ever sent to the forge itself: realmTransport points
			// every token realm there.
			if h != host {
				return auth.EmptyCredential, nil
			}
			return auth.Credential{Username: f.Username, Password: f.Password}, nil
		},
	}
	return repo, nil
}

// PushTimeout bounds each request pivot sends the forge's registry, a
// whole chart upload included.
const PushTimeout = 5 * time.Minute

// realmTransport points the token realm in a registry's challenges at
// scheme://host, where pivot reaches the registry. Gitea names its ROOT_URL as the
// realm, the forge's public address, which needn't resolve from where
// pivot runs, and whose certificate the forge itself doesn't serve. It also
// keeps the credentials, which go to the realm, from going anywhere else.
type realmTransport struct {
	base         http.RoundTripper
	scheme, host string
}

func (t *realmTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	res, err := t.base.RoundTrip(req)
	if err != nil || res.StatusCode != http.StatusUnauthorized {
		return res, err
	}
	challenges := res.Header.Values("WWW-Authenticate")
	if len(challenges) == 0 {
		return res, nil
	}
	rewritten := make([]string, 0, len(challenges))
	for _, c := range challenges {
		r, err := rewriteRealm(c, t.scheme, t.host)
		if err != nil {
			_ = res.Body.Close()
			return nil, err
		}
		rewritten = append(rewritten, r)
	}
	res.Header = res.Header.Clone()
	res.Header.Del("WWW-Authenticate")
	for _, c := range rewritten {
		res.Header.Add("WWW-Authenticate", c)
	}
	return res, nil
}

// ErrBadRealm is returned for a registry whose token realm isn't a URL;
// trying again won't fix it.
var ErrBadRealm = errors.New("the registry's token realm isn't a URL")

// realmRE matches a challenge's realm parameter.
var realmRE = regexp.MustCompile(`(?i)\brealm="([^"]*)"`)

// bearerRE matches a Bearer challenge. Only a Bearer challenge's realm is
// where credentials go; a Basic challenge's is only a label.
var bearerRE = regexp.MustCompile(`(?i)^\s*bearer\b`)

// rewriteRealm returns a Bearer challenge with its realm's scheme and host
// replaced by scheme://host, and its path by the part from /v2/ on: the
// forge serves the registry at its root, whatever path its ROOT_URL
// names. A realm with no /v2/ in it, such as Hagane's /api/registry/token,
// keeps its path. Other challenges are returned as they are.
func rewriteRealm(challenge, scheme, host string) (string, error) {
	if !bearerRE.MatchString(challenge) {
		return challenge, nil
	}
	m := realmRE.FindStringSubmatchIndex(challenge)
	if m == nil {
		return challenge, nil
	}
	realm := challenge[m[2]:m[3]]
	u, err := url.Parse(realm)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return "", fmt.Errorf("%w: %q", ErrBadRealm, realm)
	}
	u.Scheme, u.Host = scheme, host
	// The last /v2/: ROOT_URL's own path may hold one too.
	if i := strings.LastIndex(u.Path, "/v2/"); i > 0 {
		u.Path, u.RawPath = u.Path[i:], ""
	}
	return challenge[:m[2]] + u.String() + challenge[m[3]:], nil
}
