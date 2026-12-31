package chart

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/ProtonMail/go-crypto/openpgp"
	"github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
)

// pulled is the demo chart at 1.2.3, signed by key, as Pull returns it.
func pulled(t *testing.T, key *openpgp.Entity) (*Chart, Source) {
	t.Helper()
	tgz := archive(t, "1.2.3")
	r := newRegistry(t)
	r.push("1.2.3", config("1.2.3", appVersion), r.blob(ChartMediaType, tgz),
		r.blob(ProvenanceMediaType, provenance(t, key, demo, "1.2.3", tgz)))
	src := Source{Chart: demo, Signers: openpgp.EntityList{key}}
	c, err := pull(context.Background(), r, src, "1.2.3", digest.FromBytes(tgz))
	if err != nil {
		t.Fatal(err)
	}
	return c, src
}

func TestArtifact(t *testing.T) {
	c, _ := pulled(t, newKey(t))
	a, err := c.Artifact()
	if err != nil {
		t.Fatal(err)
	}
	b, err := c.Artifact()
	if err != nil {
		t.Fatal(err)
	}
	if a.Digest != b.Digest || !bytes.Equal(a.Manifest, b.Manifest) {
		t.Error("the artifact differs from one call to the next, so its digest can't be pinned")
	}
	var m ocispec.Manifest
	if err := json.Unmarshal(a.Manifest, &m); err != nil {
		t.Fatal(err)
	}
	if m.Config.MediaType != ConfigMediaType || len(m.Layers) != 2 ||
		m.Layers[0].MediaType != ChartMediaType || m.Layers[0].Digest != c.Digest ||
		m.Layers[1].MediaType != ProvenanceMediaType {
		t.Errorf("manifest isn't laid out like helm push's: %s", a.Manifest)
	}
	if _, ok := m.Annotations["org.opencontainers.image.created"]; ok {
		t.Error("the manifest has a creation time")
	}
	var meta metadata
	if err := json.Unmarshal(a.Config, &meta); err != nil {
		t.Fatal(err)
	}
	if meta != (metadata{Name: demo, Version: "1.2.3", AppVersion: appVersion}) {
		t.Errorf("config is %+v", meta)
	}

	c.Provenance = nil
	if a, err = c.Artifact(); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(a.Manifest, &m); err != nil {
		t.Fatal(err)
	}
	if len(m.Layers) != 1 {
		t.Errorf("%d layers for a chart without a provenance file", len(m.Layers))
	}
}

func TestPush(t *testing.T) {
	ctx := context.Background()
	key := newKey(t)
	c, src := pulled(t, key)
	a, err := c.Artifact()
	if err != nil {
		t.Fatal(err)
	}
	forge := newRegistry(t)
	for range 2 { // pushing again is a no-op
		desc, err := Push(ctx, forge, c)
		if err != nil {
			t.Fatal(err)
		}
		if desc.Digest != a.Digest {
			t.Errorf("pushed %s, Artifact says %s", desc.Digest, a.Digest)
		}
	}
	// What was pushed pulls, and checks, like the upstream chart.
	got, err := pull(ctx, forge, src, "1.2.3", c.Digest)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got.Archive, c.Archive) || !bytes.Equal(got.Provenance, c.Provenance) || got.Signer != c.Signer {
		t.Error("the pushed chart differs from the pulled one")
	}
	// And by the digest Artifact gave.
	desc := ocispec.Descriptor{MediaType: ocispec.MediaTypeImageManifest, Digest: a.Digest, Size: int64(len(a.Manifest))}
	if ok, err := forge.Exists(ctx, desc); err != nil || !ok {
		t.Errorf("no manifest %s: %v", a.Digest, err)
	}
}

// tagMismatch tags whatever it's given as something else.
type tagMismatch struct{ *registry }

func (r tagMismatch) Tag(ctx context.Context, _ ocispec.Descriptor, ref string) error {
	other := r.blob(ocispec.MediaTypeImageManifest, []byte(`{"schemaVersion":2}`))
	return r.registry.Tag(ctx, other, ref)
}

func TestPushReadsBack(t *testing.T) {
	c, _ := pulled(t, newKey(t))
	_, err := Push(context.Background(), tagMismatch{newRegistry(t)}, c)
	if err == nil || !strings.Contains(err.Error(), "the registry tags") {
		t.Errorf("got %v", err)
	}
}

func TestRewriteRealmHagane(t *testing.T) {
	// Hagane's realm keeps its path, and the port-forward is plain HTTP.
	got, err := rewriteRealm(`Bearer realm="https://git.example.com/api/registry/token",service="hagane-registry"`,
		"http", "localhost:8080")
	want := `Bearer realm="http://localhost:8080/api/registry/token",service="hagane-registry"`
	if err != nil || got != want {
		t.Errorf("got %q, %v; want %q", got, err, want)
	}
}

func TestRepositoryOwnerPath(t *testing.T) {
	if _, err := (Forge{Host: "localhost:8080", Owner: "infra/charts", PlainHTTP: true}).Repository("argo-cd"); err != nil {
		t.Errorf("infra/charts: %v", err)
	}
	for _, owner := range []string{"infra/", "/charts", "infra//charts", "Infra/charts"} {
		if _, err := (Forge{Host: "localhost:8080", Owner: owner}).Repository("argo-cd"); err == nil {
			t.Errorf("%q: no error", owner)
		}
	}
}

func TestRewriteRealm(t *testing.T) {
	for _, tc := range []struct{ in, want, wantErr string }{
		{`Bearer realm="https://git.example.com/v2/token",service="container_registry",scope="*"`,
			`Bearer realm="https://localhost:3000/v2/token",service="container_registry",scope="*"`, ""},
		{`Bearer realm="http://git.example.com:8080/v2/token?a=b"`, `Bearer realm="https://localhost:3000/v2/token?a=b"`, ""},
		{`Bearer realm="https://example.com/git/v2/token"`, `Bearer realm="https://localhost:3000/v2/token"`, ""},
		{`Bearer realm="https://example.com/v2/git/v2/token"`, `Bearer realm="https://localhost:3000/v2/token"`, ""},
		{`Basic realm="https://git.example.com/v2/token"`, `Basic realm="https://git.example.com/v2/token"`, ""},
		{`Basic realm="Gitea Registry"`, `Basic realm="Gitea Registry"`, ""},
		{`Bearer service="x"`, `Bearer service="x"`, ""},
		{`Bearer realm="/v2/token"`, "", "isn't a URL"},
	} {
		got, err := rewriteRealm(tc.in, "https", "localhost:3000")
		if tc.wantErr != "" {
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Errorf("%s: got %v, want %q", tc.in, err, tc.wantErr)
			}
			continue
		}
		if err != nil || got != tc.want {
			t.Errorf("%s: got %q, %v; want %q", tc.in, got, err, tc.want)
		}
	}
}

// TestForgeTokenRealm checks pivot gets a token from the forge it reaches,
// though Gitea names its public address as the realm.
func TestForgeTokenRealm(t *testing.T) {
	manifest := []byte(`{"schemaVersion":2,"mediaType":"application/vnd.oci.image.manifest.v1+json","config":{"mediaType":"application/vnd.cncf.helm.config.v1+json","digest":"sha256:44136fa355b3678a1146ad16f7e8649e94fb4fc21fe77e8310c060f61caaff8a","size":2},"layers":[]}`)
	var tokenAuth string
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/v2/token":
			tokenAuth = r.Header.Get("Authorization")
			user, pass, ok := r.BasicAuth()
			if !ok || user != "pivot" || pass != "secret" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			_, _ = w.Write([]byte(`{"token":"t0k"}`))
		case r.Header.Get("Authorization") != "Bearer t0k":
			w.Header().Set("WWW-Authenticate",
				`Bearer realm="https://git.example.invalid/v2/token",service="container_registry",scope="*"`)
			w.WriteHeader(http.StatusUnauthorized)
		case r.URL.Path == "/v2/infra/demo/manifests/1.2.3":
			w.Header().Set("Content-Type", ocispec.MediaTypeImageManifest)
			w.Header().Set("Docker-Content-Digest", digest.FromBytes(manifest).String())
			_, _ = w.Write(manifest)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	host := strings.TrimPrefix(srv.URL, "https://")
	f := Forge{Host: host, Owner: "infra", Client: srv.Client(), Username: "pivot", Password: "secret"}
	repo, err := f.Repository(demo)
	if err != nil {
		t.Fatal(err)
	}
	desc, err := repo.Resolve(context.Background(), "1.2.3")
	if err != nil {
		t.Fatal(err)
	}
	if desc.Digest != digest.FromBytes(manifest) {
		t.Errorf("resolved %s", desc.Digest)
	}
	if !strings.HasPrefix(tokenAuth, "Basic ") {
		t.Errorf("the token request's Authorization is %q", tokenAuth)
	}
}

func TestForgeRepositoryName(t *testing.T) {
	f := Forge{Host: "localhost:3000", Owner: "infra", Client: http.DefaultClient}
	if _, err := f.Repository("Bad/Name"); err == nil {
		t.Error("no error for a bad chart name")
	}
	f.Owner = "../x"
	if _, err := f.Repository(demo); err == nil {
		t.Error("no error for a bad owner")
	}
}
