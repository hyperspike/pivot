package chart

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/ProtonMail/go-crypto/openpgp"
	"github.com/ProtonMail/go-crypto/openpgp/clearsign"
	"github.com/ProtonMail/go-crypto/openpgp/packet"
	"github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"oras.land/oras-go/v2/content/memory"
	"oras.land/oras-go/v2/errdef"

	"hyperspike.io/pivot/internal/git"
)

func newKey(t *testing.T) *openpgp.Entity {
	t.Helper()
	e, err := openpgp.NewEntity("test", "", "test@example.invalid", nil)
	if err != nil {
		t.Fatal(err)
	}
	return e
}

// demo is the name of the test chart.
const demo = "demo"

// appVersion is the test chart's appVersion.
const appVersion = "v1.2.3"

// archive is the demo chart's .tgz at version.
func archive(t *testing.T, version string) []byte {
	t.Helper()
	return tgzOf(t, map[string]string{
		demo + "/Chart.yaml":               fmt.Sprintf("apiVersion: v2\nname: %s\nversion: %s\nappVersion: %s\n", demo, version, appVersion),
		demo + "/charts/sub/Chart.yaml":    "apiVersion: v2\nname: sub\nversion: 0.0.1\n",
		demo + "/templates/configmap.yaml": "kind: ConfigMap\n",
	})
}

// tgzOf is a .tgz of files, in name order.
func tgzOf(t *testing.T, files map[string]string) []byte {
	t.Helper()
	names := make([]string, 0, len(files))
	for n := range files {
		names = append(names, n)
	}
	sort.Strings(names)
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for _, n := range names {
		if err := tw.WriteHeader(&tar.Header{Name: n, Mode: 0o644, Size: int64(len(files[n])), Typeflag: tar.TypeReg}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write([]byte(files[n])); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// provenance writes a .prov the way helm package --sign does.
func provenance(t *testing.T, key *openpgp.Entity, name, version string, archive []byte) []byte {
	t.Helper()
	return clearsigned(t, key, nil, provenanceMessage(name, version, archive))
}

func provenanceMessage(name, version string, archive []byte) string {
	return fmt.Sprintf("apiVersion: v2\nname: %s\nversion: %s\n\n...\nfiles:\n  %s-%s.tgz: %s\n",
		name, version, name, version, digest.FromBytes(archive))
}

func clearsigned(t *testing.T, key *openpgp.Entity, cfg *packet.Config, msg string) []byte {
	t.Helper()
	var buf bytes.Buffer
	w, err := clearsign.Encode(&buf, key.PrivateKey, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write([]byte(msg)); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// registry is an in-memory OCI store holding one chart, laid out the way
// helm push lays it out.
type registry struct {
	*memory.Store
	t *testing.T
}

func newRegistry(t *testing.T) *registry { return &registry{memory.New(), t} }

func (r *registry) blob(mediaType string, b []byte) ocispec.Descriptor {
	d := ocispec.Descriptor{MediaType: mediaType, Digest: digest.FromBytes(b), Size: int64(len(b))}
	if exists, _ := r.Exists(context.Background(), d); !exists {
		if err := r.Push(context.Background(), d, bytes.NewReader(b)); err != nil {
			r.t.Fatal(err)
		}
	}
	return d
}

func (r *registry) push(tag string, config []byte, layers ...ocispec.Descriptor) {
	m := ocispec.Manifest{
		MediaType: ocispec.MediaTypeImageManifest,
		Config:    r.blob(ConfigMediaType, config),
		Layers:    layers,
	}
	m.SchemaVersion = 2
	raw, err := json.Marshal(m)
	if err != nil {
		r.t.Fatal(err)
	}
	d := r.blob(ocispec.MediaTypeImageManifest, raw)
	if err := r.Tag(context.Background(), d, tag); err != nil {
		r.t.Fatal(err)
	}
}

func config(version, appVersion string) []byte {
	return []byte(fmt.Sprintf(`{"apiVersion":"v2","name":%q,"version":%q,"appVersion":%q}`, demo, version, appVersion))
}

func TestPull(t *testing.T) {
	ctx := context.Background()
	key, other := newKey(t), newKey(t)
	src := Source{Chart: demo, Signers: openpgp.EntityList{key}}
	tgz := archive(t, "1.2.3")
	signed := provenance(t, key, demo, "1.2.3", tgz)

	t.Run("signed and pinned", func(t *testing.T) {
		r := newRegistry(t)
		r.push("1.2.3", config("1.2.3", appVersion), r.blob(ChartMediaType, tgz), r.blob(ProvenanceMediaType, signed))
		c, err := pull(ctx, r, src, "1.2.3", digest.FromBytes(tgz))
		if err != nil {
			t.Fatal(err)
		}
		if c.Name != demo || c.Version != "1.2.3" || c.AppVersion != appVersion || c.Digest != digest.FromBytes(tgz) {
			t.Errorf("got %s %s (app %s) %s", c.Name, c.Version, c.AppVersion, c.Digest)
		}
		if !bytes.Equal(c.Archive, tgz) || !bytes.Equal(c.Provenance, signed) {
			t.Error("archive or provenance differs from what was pushed")
		}
		if c.Signer != fingerprint(key) {
			t.Errorf("signer %q, want %q", c.Signer, fingerprint(key))
		}
	})

	t.Run("a + in the version is _ in the tag", func(t *testing.T) {
		tgz := archive(t, "1.2.3+build")
		r := newRegistry(t)
		r.push("1.2.3_build", config("1.2.3+build", appVersion), r.blob(ChartMediaType, tgz),
			r.blob(ProvenanceMediaType, provenance(t, key, demo, "1.2.3+build", tgz)))
		if _, err := pull(ctx, r, src, "1.2.3+build", ""); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("pinned and unsigned, with no signers", func(t *testing.T) {
		r := newRegistry(t)
		r.push("1.2.3", config("1.2.3", appVersion), r.blob(ChartMediaType, tgz))
		c, err := pull(ctx, r, Source{Chart: demo}, "1.2.3", digest.FromBytes(tgz))
		if err != nil {
			t.Fatal(err)
		}
		if c.Signer != "" {
			t.Errorf("signer %q for an unchecked chart", c.Signer)
		}
	})

	for _, tc := range []struct {
		name    string
		src     Source
		want    digest.Digest
		layers  func(r *registry) []ocispec.Descriptor
		config  []byte
		wantErr string
	}{
		{
			name:    "nothing to check against",
			src:     Source{Chart: demo},
			wantErr: "nothing to check it against",
		},
		{
			name:    "digest differs from the pin",
			want:    digest.FromString("something else"),
			wantErr: "pinned sha256:",
		},
		{
			name: "unsigned when signers are set",
			layers: func(r *registry) []ocispec.Descriptor {
				return []ocispec.Descriptor{r.blob(ChartMediaType, tgz)}
			},
			wantErr: ErrUnsigned.Error(),
		},
		{
			name: "signed by a key that isn't trusted",
			layers: func(r *registry) []ocispec.Descriptor {
				return []ocispec.Descriptor{r.blob(ChartMediaType, tgz), r.blob(ProvenanceMediaType, provenance(t, other, demo, "1.2.3", tgz))}
			},
			wantErr: "signature",
		},
		{
			name: "signature for another archive",
			layers: func(r *registry) []ocispec.Descriptor {
				return []ocispec.Descriptor{r.blob(ChartMediaType, archive(t, "1.2.3-tampered")), r.blob(ProvenanceMediaType, signed)}
			},
			wantErr: "signed sha256:",
		},
		{
			name: "signature for another version",
			layers: func(r *registry) []ocispec.Descriptor {
				return []ocispec.Descriptor{r.blob(ChartMediaType, tgz), r.blob(ProvenanceMediaType, provenance(t, key, demo, "1.2.2", tgz))}
			},
			wantErr: "signed for demo 1.2.2",
		},
		{
			name: "signature for another chart",
			layers: func(r *registry) []ocispec.Descriptor {
				return []ocispec.Descriptor{r.blob(ChartMediaType, tgz), r.blob(ProvenanceMediaType, provenance(t, key, "other", "1.2.3", tgz))}
			},
			wantErr: "signed for other 1.2.3",
		},
		{
			name: "provenance edited after signing",
			layers: func(r *registry) []ocispec.Descriptor {
				edited := bytes.Replace(signed, []byte("name: demo"), []byte("name: demx"), 1)
				return []ocispec.Descriptor{r.blob(ChartMediaType, tgz), r.blob(ProvenanceMediaType, edited)}
			},
			wantErr: "signature",
		},
		{
			name: "two chart layers",
			layers: func(r *registry) []ocispec.Descriptor {
				return []ocispec.Descriptor{r.blob(ChartMediaType, tgz), r.blob(ChartMediaType, archive(t, "9.9.9"))}
			},
			wantErr: "more than one chart layer",
		},
		{
			name: "no chart layer",
			layers: func(r *registry) []ocispec.Descriptor {
				return []ocispec.Descriptor{r.blob(ProvenanceMediaType, signed)}
			},
			wantErr: "no chart layer",
		},
		{
			name: "chart layer over the size limit",
			layers: func(r *registry) []ocispec.Descriptor {
				d := r.blob(ChartMediaType, tgz)
				d.Size = maxChartSize + 1
				return []ocispec.Descriptor{d, r.blob(ProvenanceMediaType, signed)}
			},
			wantErr: "more than the",
		},
		{
			name:    "registry config names another version",
			config:  config("1.2.4", appVersion),
			wantErr: "doesn't match the archive's Chart.yaml",
		},
		{
			// The config isn't covered by the pin or the signature.
			name:    "registry config gives another appVersion",
			config:  config("1.2.3", "v9.9.9"),
			wantErr: "doesn't match the archive's Chart.yaml",
		},
		{
			name: "pinned archive of another version",
			src:  Source{Chart: demo},
			want: digest.FromBytes(archive(t, "1.2.2")),
			layers: func(r *registry) []ocispec.Descriptor {
				return []ocispec.Descriptor{r.blob(ChartMediaType, archive(t, "1.2.2"))}
			},
			wantErr: "the archive is demo 1.2.2",
		},
		{
			name: "archive with only a subchart's Chart.yaml",
			src:  Source{Chart: demo},
			want: digest.FromBytes(subchartOnly(t)),
			layers: func(r *registry) []ocispec.Descriptor {
				return []ocispec.Descriptor{r.blob(ChartMediaType, subchartOnly(t))}
			},
			wantErr: "no Chart.yaml",
		},
		{
			name: "unsigned text before the signed message",
			layers: func(r *registry) []ocispec.Descriptor {
				return []ocispec.Descriptor{r.blob(ChartMediaType, tgz), r.blob(ProvenanceMediaType, append([]byte("not signed\n"), signed...))}
			},
			wantErr: "data before its signed message",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newRegistry(t)
			layers := []ocispec.Descriptor{r.blob(ChartMediaType, tgz), r.blob(ProvenanceMediaType, signed)}
			if tc.layers != nil {
				layers = tc.layers(r)
			}
			cfg := config("1.2.3", appVersion)
			if tc.config != nil {
				cfg = tc.config
			}
			r.push("1.2.3", cfg, layers...)
			s := src
			if tc.src.Chart != "" {
				s = tc.src
			}
			_, err := pull(ctx, r, s, "1.2.3", tc.want)
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("got error %v, want one containing %q", err, tc.wantErr)
			}
			// A chart that fails its check must not pass for a registry
			// that couldn't be reached.
			var fe *FetchError
			if errors.As(err, &fe) {
				t.Errorf("a failed check is a FetchError: %v", err)
			}
		})
	}

	t.Run("not a Helm chart", func(t *testing.T) {
		r := newRegistry(t)
		m := ocispec.Manifest{MediaType: ocispec.MediaTypeImageManifest, Config: r.blob("application/vnd.oci.image.config.v1+json", []byte("{}")), Layers: []ocispec.Descriptor{r.blob(ChartMediaType, tgz)}}
		m.SchemaVersion = 2
		raw, _ := json.Marshal(m)
		if err := r.Tag(ctx, r.blob(ocispec.MediaTypeImageManifest, raw), "1.2.3"); err != nil {
			t.Fatal(err)
		}
		if _, err := pull(ctx, r, src, "1.2.3", ""); err == nil || !strings.Contains(err.Error(), "isn't a Helm chart") {
			t.Fatalf("got %v", err)
		}
	})

	t.Run("missing tag", func(t *testing.T) {
		_, err := pull(ctx, newRegistry(t), src, "1.2.3", "")
		var fe *FetchError
		if !errors.As(err, &fe) || !errors.Is(err, errdef.ErrNotFound) {
			t.Fatalf("got %v, want a FetchError wrapping errdef.ErrNotFound", err)
		}
	})
}

func subchartOnly(t *testing.T) []byte {
	return tgzOf(t, map[string]string{demo + "/charts/sub/Chart.yaml": "name: demo\nversion: 1.2.3\n"})
}

func TestVerifyProvenance(t *testing.T) {
	key := newKey(t)
	tgz := archive(t, "1.2.3")

	t.Run("a section after the files section is ignored, as Helm ignores it", func(t *testing.T) {
		prov := clearsigned(t, key, nil, provenanceMessage(demo, "1.2.3", tgz)+"\n...\nextra: section\n")
		if _, err := verifyProvenance(prov, demo, "1.2.3", tgz, openpgp.EntityList{key}); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("expired key", func(t *testing.T) {
		then := time.Now().AddDate(-2, 0, 0)
		cfg := &packet.Config{Time: func() time.Time { return then }, KeyLifetimeSecs: 24 * 60 * 60}
		old, err := openpgp.NewEntity("old", "", "old@example.invalid", cfg)
		if err != nil {
			t.Fatal(err)
		}
		prov := clearsigned(t, old, cfg, provenanceMessage(demo, "1.2.3", tgz))
		_, err = verifyProvenance(prov, demo, "1.2.3", tgz, openpgp.EntityList{old})
		if err == nil || !strings.Contains(err.Error(), "signing key has expired") {
			t.Fatalf("got %v, want an expired key error", err)
		}
	})
}

func TestPullPinned(t *testing.T) {
	key := newKey(t)
	tgz := archive(t, "1.2.3")
	r := newRegistry(t)
	r.push("1.2.3", config("1.2.3", appVersion), r.blob(ChartMediaType, tgz),
		r.blob(ProvenanceMediaType, provenance(t, key, demo, "1.2.3", tgz)))
	src := Source{Chart: demo, Signers: openpgp.EntityList{key}}
	p := Pin{Version: "1.2.3", AppVersion: appVersion, Digest: digest.FromBytes(tgz)}
	if _, err := pullPinned(context.Background(), r, src, p); err != nil {
		t.Fatal(err)
	}
	p.AppVersion = "v1.2.4"
	if _, err := pullPinned(context.Background(), r, src, p); err == nil || !strings.Contains(err.Error(), `pinned "v1.2.4"`) {
		t.Fatalf("got %v, want an appVersion mismatch", err)
	}
}

func TestUnsignedIsDistinguishable(t *testing.T) {
	key := newKey(t)
	tgz := archive(t, "1.2.3")
	r := newRegistry(t)
	r.push("1.2.3", config("1.2.3", appVersion), r.blob(ChartMediaType, tgz))
	_, err := pull(context.Background(), r, Source{Chart: demo, Signers: openpgp.EntityList{key}}, "1.2.3", "")
	if !errors.Is(err, ErrUnsigned) {
		t.Fatalf("got %v, want ErrUnsigned", err)
	}
}

// cosignOnly are the charts pivot checks only against their pinned
// digest, having no key to check a .prov with.
// Gatekeeper's is checked against its git tag instead.
var cosignOnly = map[string]bool{ArgoCDAgent: true, ExternalDNS: true, VaultOperator: true, ExternalSecrets: true,
	Gatekeeper: true, RenovateOperator: true}

// Every component has a source and a pin, and the pins are for the
// releases pivot installs by default.
func TestDefaultPins(t *testing.T) {
	v := git.DefaultVersions
	apps := map[string]string{
		"argo-cd":         v.ArgoCD,
		"cert-manager":    v.CertManager,
		"cloudnative-pg":  v.CNPG,
		"valkey-operator": v.ValkeyOperator,
		"forge-operator":  v.ForgeOperator,
		"crucible":        v.Crucible,
		ArgoCDAgent:       v.ArgoCDAgent,
		ExternalDNS:       v.ExternalDNS,
		VaultOperator:     v.VaultOperator,
		ExternalSecrets:   v.ExternalSecrets,
		Gatekeeper:        v.Gatekeeper,
		ImageUpdater:      v.ImageUpdater,
		RenovateOperator:  v.RenovateOperator,
	}
	sources, err := Sources()
	if err != nil {
		t.Fatal(err)
	}
	if len(sources) != len(apps) || len(DefaultPins) != len(apps) {
		t.Errorf("%d sources and %d pins for %d components", len(sources), len(DefaultPins), len(apps))
	}
	// A key that expires stops verifying every chart it signed, so this
	// fails a year ahead, while there's time to get the publisher's new
	// key.
	soon := time.Now().AddDate(1, 0, 0)
	for name, app := range apps {
		src, ok := sources[name]
		if !ok {
			t.Errorf("%s: no source", name)
			continue
		}
		if src.Chart != name {
			t.Errorf("%s: source is for chart %s", name, src.Chart)
		}
		// These are checked against their cosign signatures by hand;
		// see sources.
		if len(src.Signers) == 0 && !cosignOnly[name] {
			t.Errorf("%s: no signing key", name)
		}
		for _, e := range src.Signers {
			if _, ok := e.SigningKey(soon); !ok {
				t.Errorf("%s: signing key %s has no signing key valid on %s; replace it in keys/", name, fingerprint(e), soon.Format(time.DateOnly))
			}
		}
		p, ok := DefaultPins[name]
		if !ok {
			t.Errorf("%s: no pin", name)
			continue
		}
		// CloudNativePG's appVersion has no "v".
		if strings.TrimPrefix(p.ComponentRelease(), "v") != strings.TrimPrefix(app, "v") {
			t.Errorf("%s: pinned chart %s is for %s, but pivot installs %s", name, p.Version, p.AppVersion, app)
		}
		if err := p.Digest.Validate(); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// Pulls every pinned chart from upstream and checks it. It needs the
// network, so it only runs with PIVOT_TEST_UPSTREAM=1; run it when bumping
// a pin.
func TestDefaultPinsUpstream(t *testing.T) {
	if os.Getenv("PIVOT_TEST_UPSTREAM") == "" {
		t.Skip("set PIVOT_TEST_UPSTREAM=1 to pull the pinned charts from upstream")
	}
	sources, err := Sources()
	if err != nil {
		t.Fatal(err)
	}
	for name, p := range DefaultPins {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			c, err := PullPinned(context.Background(), sources[name], p)
			if err != nil {
				t.Fatal(err)
			}
			t.Logf("%s %s (app %s) %s signed by %s", c.Name, c.Version, c.AppVersion, c.Digest, c.Signer)
			// What pivot pushes to the forge pulls, and checks, the
			// same as the upstream chart.
			forge := newRegistry(t)
			desc, err := Push(context.Background(), forge, c)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := pullPinned(context.Background(), forge, sources[name], p); err != nil {
				t.Fatal(err)
			}
			t.Logf("forge manifest %s", desc.Digest)
		})
	}
}
