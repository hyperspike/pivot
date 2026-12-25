package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"go.uber.org/zap"
	"oras.land/oras-go/v2/errdef"
	"oras.land/oras-go/v2/registry/remote/errcode"

	"hyperspike.io/pivot/internal/chart"
	"hyperspike.io/pivot/internal/git"
)

func TestPinnedCharts(t *testing.T) {
	pins, unpinned := pinnedCharts(git.DefaultVersions)
	if len(unpinned) != 0 || !reflect.DeepEqual(pins, chart.DefaultPins) {
		t.Errorf("the default versions don't all have their pinned charts: unpinned %v", unpinned)
	}

	v := git.DefaultVersions
	v.CNPG = "v1.99.0"
	v.ArgoCD = "v9.9.9"
	pins, unpinned = pinnedCharts(v)
	if !reflect.DeepEqual(unpinned, []string{chart.ArgoCD, chart.CloudNativePG}) {
		t.Errorf("unpinned %v", unpinned)
	}
	if len(pins) != len(chart.DefaultPins)-2 {
		t.Errorf("%d pins", len(pins))
	}
}

func TestSameRelease(t *testing.T) {
	for _, tc := range []struct {
		tag, app string
		want     bool
	}{
		{"v1.30.2", "1.30.2", true},
		{"v0.3.1", "v0.3.1", true},
		{"v1.30.2", "1.30.20", false},
	} {
		if got := sameRelease(tc.tag, tc.app); got != tc.want {
			t.Errorf("sameRelease(%q, %q) = %v", tc.tag, tc.app, got)
		}
	}
}

func TestRetryForge(t *testing.T) {
	fastRetries(t)
	log := zap.NewNop().Sugar()
	status := func(code int) error { return &errcode.ErrorResponse{StatusCode: code, URL: &url.URL{}} }
	for _, tc := range []struct {
		name  string
		err   error
		calls int
	}{
		{"a 404 is retried a while", status(http.StatusNotFound), notFoundRetries},
		{"a 502 is retried", status(http.StatusBadGateway), retries},
		{"a 401 is retried a while", status(http.StatusUnauthorized), authRetries},
		{"a 400 isn't", status(http.StatusBadRequest), 1},
		{"a refused connection is retried",
			&url.Error{Op: http.MethodGet, Err: &net.OpError{Op: "dial", Err: errors.New("refused")}}, retries},
		{"a dropped connection is retried", &url.Error{Op: "Put", Err: io.ErrUnexpectedEOF}, retries},
		{"a bad certificate isn't", &url.Error{Op: http.MethodGet, Err: x509.UnknownAuthorityError{}}, 1},
		{"a cancellation isn't", &url.Error{Op: http.MethodGet, Err: context.Canceled}, 1},
		{"a closed idle connection is retried",
			&url.Error{Op: "Put", Err: errors.New("http: server closed idle connection")}, retries},
		{"a client timeout isn't", &url.Error{Op: "Put", Err: timeoutErr{}}, 1},
		{"a bad token realm isn't",
			&url.Error{Op: http.MethodGet, Err: fmt.Errorf("%w: %q", chart.ErrBadRealm, "x")}, 1},
		{"anything else isn't", errors.New("the registry tags something else"), 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			err := retryForge(context.Background(), log, "c", func() error { calls++; return tc.err })
			if err == nil || calls != tc.calls {
				t.Errorf("%d calls, want %d; error %v", calls, tc.calls, err)
			}
		})
	}
	calls := 0
	if err := retryForge(context.Background(), log, "c", func() error {
		if calls++; calls < 3 {
			return status(http.StatusServiceUnavailable)
		}
		return nil
	}); err != nil || calls != 3 {
		t.Errorf("%d calls, %v", calls, err)
	}

	if err := retryForge(context.Background(), log, "c", func() error {
		return status(http.StatusNotFound)
	}); !errors.Is(err, errNoRegistry) {
		t.Errorf("404s until they run out: %v, want errNoRegistry", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	calls = 0
	err := retryForge(ctx, log, "c", func() error {
		calls++
		cancel()
		return status(http.StatusServiceUnavailable)
	})
	if calls != 1 || !errors.Is(err, context.Canceled) {
		t.Errorf("after ctx is done: %d calls, %v", calls, err)
	}
}

func TestPushChartsStopsWithoutRegistry(t *testing.T) {
	fastRetries(t)
	log := zap.NewNop().Sugar()
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.NotFound(w, r)
	}))
	defer srv.Close()
	forge := chart.Forge{Host: strings.TrimPrefix(srv.URL, "https://"), Owner: "infra",
		Client: srv.Client(), Username: "pivot", Password: "secret"}
	charts := []*chart.Chart{testChart(t, "a"), testChart(t, "b")}
	err := pushCharts(context.Background(), log, forge, charts)
	if !errors.Is(err, errNoRegistry) || !strings.Contains(err.Error(), "chart b: not pushed") {
		t.Errorf("error %v, want chart b skipped once the registry is missing", err)
	}
}

// testChart returns chart name 1.0.0 with an archive holding only its
// Chart.yaml.
func testChart(t *testing.T, name string) *chart.Chart {
	t.Helper()
	yaml := "apiVersion: v2\nname: " + name + "\nversion: 1.0.0\n"
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	if err := tw.WriteHeader(&tar.Header{Name: name + "/Chart.yaml", Mode: 0o644, Size: int64(len(yaml))}); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write([]byte(yaml)); err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return &chart.Chart{Name: name, Version: "1.0.0", Archive: buf.Bytes()}
}

type timeoutErr struct{}

func (timeoutErr) Error() string   { return "timeout" }
func (timeoutErr) Timeout() bool   { return true }
func (timeoutErr) Temporary() bool { return true }

func TestPullWithRetry(t *testing.T) {
	fastRetries(t)
	log := zap.NewNop().Sugar()
	ctx := context.Background()
	status := func(code int) error {
		return &chart.FetchError{Err: &errcode.ErrorResponse{StatusCode: code, URL: &url.URL{}}}
	}
	for _, tc := range []struct {
		name        string
		err         error
		calls       int
		unreachable bool
		notFetch    bool
	}{
		{"a 503 is retried", status(http.StatusServiceUnavailable), pullTries, true, false},
		{"a 429 is retried", status(http.StatusTooManyRequests), pullTries, true, false},
		{"a 404 is skipped without a retry", status(http.StatusNotFound), 1, true, false},
		{"a missing tag is skipped without a retry", fmt.Errorf("v1: %w", errdef.ErrNotFound), 1, true, false},
		{"a 401 is retried", status(http.StatusUnauthorized), pullTries, true, false},
		{"a 403 is retried", status(http.StatusForbidden), pullTries, true, false},
		{"a proxy refusing the CONNECT is retried",
			&url.Error{Op: http.MethodGet, Err: errors.New("Forbidden")}, pullTries, true, false},
		{"a body cut short is retried", fmt.Errorf("fetching the chart: %w", io.ErrUnexpectedEOF), pullTries, true, false},
		{"a refused connection is retried",
			&url.Error{Op: http.MethodGet, Err: &net.OpError{Op: "dial", Err: errors.New("refused")}}, pullTries, true, false},
		{"a dropped connection is retried", &url.Error{Op: http.MethodGet, Err: io.ErrUnexpectedEOF}, pullTries, true, false},
		{"a connection reset reading the body is retried",
			fmt.Errorf("read failed: %w", &net.OpError{Op: "read", Err: syscall.ECONNRESET}), pullTries, true, false},
		{"a read timeout is retried",
			fmt.Errorf("read failed: %w", &net.OpError{Op: "read", Err: timeoutErr{}}), pullTries, true, false},
		{"a bad certificate reading the body isn't",
			&net.OpError{Op: "read", Err: &tls.CertificateVerificationError{}}, 1, false, false},
		{"a client timeout is retried", &url.Error{Op: http.MethodGet, Err: timeoutErr{}}, pullTries, true, false},
		{"a deadline is retried", fmt.Errorf("fetching: %w", context.DeadlineExceeded), pullTries, true, false},
		{"a bad certificate isn't",
			&url.Error{Op: http.MethodGet, Err: &net.OpError{Op: "read", Err: x509.UnknownAuthorityError{}}}, 1, false, false},
		{"a cancellation isn't", &url.Error{Op: http.MethodGet, Err: context.Canceled}, 1, false, false},
		{"plain HTTP where TLS was expected is skipped without a retry",
			&url.Error{Op: http.MethodGet, Err: http.ErrSchemeMismatch}, 1, true, false},
		{"a plain HTTP proxy named as HTTPS is skipped without a retry",
			&url.Error{Op: http.MethodGet, Err: &net.OpError{Op: "proxyconnect", Err: tls.RecordHeaderError{}}}, 1, true, false},
		{"a failed check isn't", chart.ErrUnsigned, 1, false, true},
		{"a cut-short signature isn't",
			fmt.Errorf("the provenance file's signature: %w", io.ErrUnexpectedEOF), 1, false, true},
		{"a 404 that isn't a fetch isn't skipped",
			&errcode.ErrorResponse{StatusCode: http.StatusNotFound, URL: &url.URL{}}, 1, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			pullErr := tc.err
			if !tc.notFetch {
				pullErr = &chart.FetchError{Err: tc.err}
			}
			_, err := pullWithRetry(ctx, log, "c", func() (*chart.Chart, error) { calls++; return nil, pullErr })
			if err == nil || calls != tc.calls || errors.Is(err, errUnreachable) != tc.unreachable {
				t.Errorf("%d calls, want %d; error %v", calls, tc.calls, err)
			}
			if !errors.Is(err, tc.err) {
				t.Errorf("error %v doesn't wrap %v", err, tc.err)
			}
		})
	}
	calls := 0
	c, err := pullWithRetry(ctx, log, "c", func() (*chart.Chart, error) {
		if calls++; calls < 3 {
			return nil, status(http.StatusBadGateway)
		}
		return &chart.Chart{}, nil
	})
	if err != nil || c == nil || calls != 3 {
		t.Errorf("%d calls, %v", calls, err)
	}

	done, cancel := context.WithCancel(ctx)
	cancel()
	calls = 0
	if _, err := pullWithRetry(done, log, "c", func() (*chart.Chart, error) {
		calls++
		return nil, status(http.StatusBadGateway)
	}); !errors.Is(err, errUnreachable) || calls != 1 {
		t.Errorf("after ctx is done: %d calls, %v", calls, err)
	}

	// The budget runs out while waiting to retry: the 403 is kept, not
	// replaced by a last try's deadline error.
	retryInterval = time.Second
	short, cancelShort := context.WithTimeout(ctx, 20*time.Millisecond)
	defer cancelShort()
	calls = 0
	if _, err := pullWithRetry(short, log, "c", func() (*chart.Chart, error) {
		calls++
		if short.Err() != nil {
			return nil, &chart.FetchError{Err: short.Err()}
		}
		return nil, status(http.StatusForbidden)
	}); !refused(err) || calls != 1 {
		t.Errorf("budget out while waiting: %d calls, %v", calls, err)
	}
}

func TestPullBackoff(t *testing.T) {
	fastRetries(t)
	for try, want := range []time.Duration{retryInterval, 2 * retryInterval, 4 * retryInterval, 8 * retryInterval} {
		if got := pullBackoff(try + 1); got != want {
			t.Errorf("after try %d: %v, want %v", try+1, got, want)
		}
	}
}

func TestPullChartsReportsMissing(t *testing.T) {
	fastRetries(t)
	old := pullPinned
	t.Cleanup(func() { pullPinned = old })
	log := zap.NewNop().Sugar()

	pullPinned = func(context.Context, chart.Source, chart.Pin) (*chart.Chart, error) {
		return nil, &chart.FetchError{Err: &url.Error{Op: http.MethodGet,
			Err: &net.OpError{Op: "dial", Err: errors.New("refused")}}}
	}
	charts, err := pullCharts(context.Background(), log, git.DefaultVersions)
	if !errors.Is(err, errUnreachable) || len(charts) != 0 {
		t.Errorf("unreachable registries: %d charts, %v", len(charts), err)
	}

	pullPinned = func(context.Context, chart.Source, chart.Pin) (*chart.Chart, error) {
		return nil, &chart.FetchError{Err: errdef.ErrNotFound}
	}
	if charts, err := pullCharts(context.Background(), log, git.DefaultVersions); !missing(err) || len(charts) != 0 {
		t.Errorf("charts missing upstream: %d charts, %v", len(charts), err)
	}

	pullPinned = func(context.Context, chart.Source, chart.Pin) (*chart.Chart, error) {
		return nil, chart.ErrUnsigned
	}
	if _, err := pullCharts(context.Background(), log, git.DefaultVersions); !errors.Is(err, chart.ErrUnsigned) {
		t.Errorf("a failed check: %v", err)
	}

	// The charts that were pulled come back with the errors.
	pullPinned = func(_ context.Context, src chart.Source, _ chart.Pin) (*chart.Chart, error) {
		return testChart(t, src.Chart), nil
	}
	v := git.DefaultVersions
	v.ArgoCD = "v9.9.9"
	charts, err = pullCharts(context.Background(), log, v)
	if !errors.Is(err, errUnpinned) || !strings.Contains(err.Error(), chart.DefaultPins[chart.ArgoCD].AppVersion) {
		t.Errorf("an unpinned version: %v", err)
	}
	if _, ok := charts[chart.ArgoCD]; ok || len(charts) != len(chart.DefaultPins)-1 {
		t.Errorf("pulled %d charts with Argo CD unpinned", len(charts))
	}
}

func TestChartBudget(t *testing.T) {
	parent, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	ctx, cancelChart := chartBudget(parent, 4)
	defer cancelChart()
	deadline, ok := ctx.Deadline()
	if left := time.Until(deadline); !ok || left > 16*time.Second || left < 14*time.Second {
		t.Errorf("a quarter of a minute: %v, %v", left, ok)
	}
	ctx, cancelChart = chartBudget(context.Background(), 4)
	defer cancelChart()
	if _, ok := ctx.Deadline(); ok {
		t.Error("no deadline: got one")
	}
}

func TestRefused(t *testing.T) {
	for code, want := range map[int]bool{
		http.StatusUnauthorized: true, http.StatusForbidden: true, http.StatusServiceUnavailable: false,
	} {
		err := fmt.Errorf("%w: %w", errUnreachable, &errcode.ErrorResponse{StatusCode: code, URL: &url.URL{}})
		if refused(err) != want {
			t.Errorf("refused(%d) = %v, want %v", code, !want, want)
		}
	}
	if refused(errUnreachable) {
		t.Error("refused(no status) = true")
	}
}

// Charts are pulled pullWorkers at a time, and come back by component
// whatever order they finish in.
func TestPullChartsAtOnce(t *testing.T) {
	old := pullPinned
	t.Cleanup(func() { pullPinned = old })
	var mu sync.Mutex
	inFlight, most := 0, 0
	pullPinned = func(_ context.Context, src chart.Source, _ chart.Pin) (*chart.Chart, error) {
		mu.Lock()
		inFlight++
		if inFlight > most {
			most = inFlight
		}
		mu.Unlock()
		time.Sleep(20 * time.Millisecond)
		mu.Lock()
		inFlight--
		mu.Unlock()
		return testChart(t, src.Chart), nil
	}
	charts, err := pullCharts(context.Background(), zap.NewNop().Sugar(), git.DefaultVersions)
	if err != nil {
		t.Fatal(err)
	}
	if most < 2 || most > pullWorkers {
		t.Errorf("%d pulls at once, want 2 to %d", most, pullWorkers)
	}
	sources, err := chart.Sources()
	if err != nil {
		t.Fatal(err)
	}
	for name, c := range charts {
		if c.Name != sources[name].Chart {
			t.Errorf("component %s got chart %s", name, c.Name)
		}
	}
}
