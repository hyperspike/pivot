package chart

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"

	"github.com/opencontainers/go-digest"
)

// VersionPlaceholder is where an Archive source's URL takes the chart's
// version.
const VersionPlaceholder = "{version}"

// archiveURL is the URL of version of src's chart: src.Repository with
// version in place of VersionPlaceholder. It must be HTTPS, and version
// may only change the URL's path.
func archiveURL(src Source, version string) (string, error) {
	if !strings.Contains(src.Repository, VersionPlaceholder) {
		return "", fmt.Errorf("chart %s: archive URL %q has no %s", src.Chart, src.Repository, VersionPlaceholder)
	}
	if version == "" || strings.ContainsAny(version, "/?#%\\") || strings.Contains(version, "..") {
		return "", fmt.Errorf("chart %s: version %q can't go in a URL", src.Chart, version)
	}
	raw := strings.ReplaceAll(src.Repository, VersionPlaceholder, version)
	u, err := url.Parse(raw)
	if err != nil {
		return "", fmt.Errorf("chart %s: archive URL: %w", src.Chart, err)
	}
	if u.Scheme != "https" || u.Host == "" {
		return "", fmt.Errorf("chart %s: archive URL %q isn't https", src.Chart, raw)
	}
	return raw, nil
}

// pullArchive downloads version of src's chart from its classic Helm
// repository with client and checks it against want, which is required:
// such a repository serves no signature pivot can check. Only the archive
// is fetched, not the repository's index.yaml, so the pin is all that
// says which archive is the right one.
func pullArchive(ctx context.Context, client *http.Client, src Source, version string, want digest.Digest) (*Chart, error) {
	name := src.Chart + " " + version
	if want == "" {
		return nil, fmt.Errorf("chart %s: no digest pinned, and a chart from a Helm repository has no signature to check", name)
	}
	if err := want.Validate(); err != nil {
		return nil, fmt.Errorf("chart %s: pinned digest: %w", name, err)
	}
	if len(src.Signers) > 0 {
		return nil, fmt.Errorf("chart %s: %w", name, ErrUnsigned)
	}
	u, err := archiveURL(src, version)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, fmt.Errorf("chart %s: %w", name, err)
	}
	res, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("chart %s: fetching %s: %w", name, u, &FetchError{Err: err})
	}
	defer func() { _ = res.Body.Close() }()
	if res.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("chart %s: fetching %s: %w", name, u,
			&FetchError{Err: fmt.Errorf("HTTP %s", res.Status)})
	}
	archive, err := io.ReadAll(io.LimitReader(res.Body, maxChartSize+1))
	if err != nil {
		return nil, fmt.Errorf("chart %s: fetching %s: %w", name, u, &FetchError{Err: err})
	}
	if len(archive) > maxChartSize {
		return nil, fmt.Errorf("chart %s: %s is more than the %d bytes allowed", name, u, maxChartSize)
	}
	got := want.Algorithm().FromBytes(archive)
	if got != want {
		return nil, fmt.Errorf("chart %s: digest is %s, pinned %s", name, got, want)
	}
	meta, err := chartYAML(archive)
	if err != nil {
		return nil, fmt.Errorf("chart %s: %w", name, err)
	}
	if meta.Name != src.Chart || meta.Version != version {
		return nil, fmt.Errorf("chart %s: the archive is %s %s", name, meta.Name, meta.Version)
	}
	return &Chart{
		Name: meta.Name, Version: meta.Version, AppVersion: meta.AppVersion,
		Archive: archive, Digest: got,
	}, nil
}
