package chart

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/ProtonMail/go-crypto/openpgp"
	"github.com/opencontainers/go-digest"
)

// testVersion is the demo chart's version in a Helm repository.
const testVersion = "1.2.3"

// helmRepo serves archives by path, like a classic Helm repository.
func helmRepo(t *testing.T, archives map[string][]byte) (*httptest.Server, Source) {
	t.Helper()
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, ok := archives[r.URL.Path]
		if !ok {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write(b)
	}))
	t.Cleanup(srv.Close)
	return srv, Source{Chart: demo, Repository: srv.URL + "/charts/demo-" + VersionPlaceholder + ".tgz", Archive: true}
}

func TestPullArchive(t *testing.T) {
	tgz := archive(t, testVersion)
	srv, src := helmRepo(t, map[string][]byte{
		"/charts/demo-" + testVersion + ".tgz": tgz,
		// Another chart's archive, at this version's URL.
		"/charts/demo-1.2.4.tgz": tgz,
		"/charts/demo-9.9.9.tgz": bytes.Repeat([]byte{0}, maxChartSize+1),
	})
	ctx := context.Background()
	c, err := pullArchive(ctx, srv.Client(), src, testVersion, digest.FromBytes(tgz))
	if err != nil {
		t.Fatal(err)
	}
	if c.Name != demo || c.Version != testVersion || c.AppVersion != appVersion || c.Digest != digest.FromBytes(tgz) {
		t.Errorf("got %s %s %s %s", c.Name, c.Version, c.AppVersion, c.Digest)
	}
	if c.Provenance != nil || c.Signer != "" {
		t.Error("a chart from a Helm repository claims a signature")
	}
	if p, err := checkAppVersion(c, Pin{Version: testVersion, AppVersion: "v9"}); err == nil {
		t.Errorf("got %v, want an appVersion mismatch", p)
	}

	for _, tc := range []struct {
		name    string
		src     Source
		version string
		want    digest.Digest
		wantErr string
	}{
		{name: "no pin", src: src, version: testVersion, wantErr: "no digest pinned"},
		{name: "wrong digest", src: src, version: testVersion, want: digest.FromString("x"), wantErr: "digest is"},
		{name: "another version's archive", src: src, version: "1.2.4", want: digest.FromBytes(tgz), wantErr: "the archive is demo 1.2.3"},
		{name: "not there", src: src, version: "2.0.0", want: digest.FromBytes(tgz), wantErr: "404"},
		{name: "too large", src: src, version: "9.9.9", want: digest.FromBytes(tgz), wantErr: "more than"},
		{name: "a path in the version", src: src, version: "1.2.3/../x", want: digest.FromBytes(tgz), wantErr: "can't go in a URL"},
		{name: "http", src: Source{Chart: demo, Repository: "http://h/demo-" + VersionPlaceholder + ".tgz", Archive: true},
			version: testVersion, want: digest.FromBytes(tgz), wantErr: "isn't https"},
		{name: "no placeholder", src: Source{Chart: demo, Repository: srv.URL + "/demo.tgz", Archive: true},
			version: testVersion, want: digest.FromBytes(tgz), wantErr: "has no {version}"},
		{name: "signers", src: Source{Chart: demo, Repository: src.Repository, Archive: true, Signers: openpgp.EntityList{newKey(t)}},
			version: testVersion, want: digest.FromBytes(tgz), wantErr: "must be signed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := pullArchive(ctx, srv.Client(), tc.src, tc.version, tc.want)
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("err = %v, want %q", err, tc.wantErr)
			}
		})
	}

	// Only a failure to fetch is a FetchError, so pivot can tell an
	// unreachable repository from a chart that failed its check.
	_, err = pullArchive(ctx, srv.Client(), src, "2.0.0", digest.FromBytes(tgz))
	var fe *FetchError
	if !errors.As(err, &fe) {
		t.Errorf("a 404 isn't a FetchError: %v", err)
	}
	_, err = pullArchive(ctx, srv.Client(), src, testVersion, digest.FromString("x"))
	if errors.As(err, &fe) {
		t.Errorf("a wrong digest is a FetchError: %v", err)
	}
}
