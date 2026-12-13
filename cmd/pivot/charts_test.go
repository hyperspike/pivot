package main

import (
	"context"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"reflect"
	"testing"

	"go.uber.org/zap"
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
		{"a 404 is retried", status(http.StatusNotFound), retries},
		{"a 502 is retried", status(http.StatusBadGateway), retries},
		{"a 401 is retried a while", status(http.StatusUnauthorized), authRetries},
		{"a 400 isn't", status(http.StatusBadRequest), 1},
		{"a refused connection is retried",
			&url.Error{Op: http.MethodGet, Err: &net.OpError{Op: "dial", Err: errors.New("refused")}}, retries},
		{"a dropped connection is retried", &url.Error{Op: "Put", Err: io.ErrUnexpectedEOF}, retries},
		{"a bad certificate isn't", &url.Error{Op: http.MethodGet, Err: x509.UnknownAuthorityError{}}, 1},
		{"a cancellation isn't", &url.Error{Op: http.MethodGet, Err: context.Canceled}, 1},
		{"another transport error isn't",
			&url.Error{Op: http.MethodGet, Err: errors.New("the registry's token realm \"x\" isn't a URL")}, 1},
		{"anything else isn't", errors.New("the registry tags something else"), 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			err := retryForge(log, func() error { calls++; return tc.err })
			if err == nil || calls != tc.calls {
				t.Errorf("%d calls, want %d; error %v", calls, tc.calls, err)
			}
		})
	}
	calls := 0
	if err := retryForge(log, func() error {
		if calls++; calls < 3 {
			return status(http.StatusServiceUnavailable)
		}
		return nil
	}); err != nil || calls != 3 {
		t.Errorf("%d calls, %v", calls, err)
	}
}

type timeoutErr struct{}

func (timeoutErr) Error() string   { return "timeout" }
func (timeoutErr) Timeout() bool   { return true }
func (timeoutErr) Temporary() bool { return true }

func TestPullWithRetry(t *testing.T) {
	fastRetries(t)
	log := zap.NewNop().Sugar()
	ctx := context.Background()
	status := func(code int) error { return &errcode.ErrorResponse{StatusCode: code, URL: &url.URL{}} }
	for _, tc := range []struct {
		name        string
		err         error
		calls       int
		unreachable bool
	}{
		{"a 503 is retried", status(http.StatusServiceUnavailable), pullTries, true},
		{"a 429 is retried", status(http.StatusTooManyRequests), pullTries, true},
		{"a 404 isn't", status(http.StatusNotFound), 1, false},
		{"a 401 isn't", status(http.StatusUnauthorized), 1, false},
		{"a refused connection is retried",
			&url.Error{Op: http.MethodGet, Err: &net.OpError{Op: "dial", Err: errors.New("refused")}}, pullTries, true},
		{"a dropped connection is retried", &url.Error{Op: http.MethodGet, Err: io.ErrUnexpectedEOF}, pullTries, true},
		{"a client timeout is retried", &url.Error{Op: http.MethodGet, Err: timeoutErr{}}, pullTries, true},
		{"a deadline is retried", fmt.Errorf("fetching: %w", context.DeadlineExceeded), pullTries, true},
		{"a bad certificate isn't",
			&url.Error{Op: http.MethodGet, Err: &net.OpError{Op: "read", Err: x509.UnknownAuthorityError{}}}, 1, false},
		{"a cancellation isn't", &url.Error{Op: http.MethodGet, Err: context.Canceled}, 1, false},
		{"a failed check isn't", chart.ErrUnsigned, 1, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			_, err := pullWithRetry(ctx, log, "c", func() (*chart.Chart, error) { calls++; return nil, tc.err })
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
}

func TestPullChartsSkipsUnreachable(t *testing.T) {
	fastRetries(t)
	old := pullPinned
	t.Cleanup(func() { pullPinned = old })
	log := zap.NewNop().Sugar()

	pullPinned = func(context.Context, chart.Source, chart.Pin) (*chart.Chart, error) {
		return nil, &url.Error{Op: http.MethodGet, Err: &net.OpError{Op: "dial", Err: errors.New("refused")}}
	}
	charts, err := pullCharts(context.Background(), log, git.DefaultVersions)
	if err != nil || len(charts) != 0 {
		t.Errorf("unreachable registries: %d charts, %v", len(charts), err)
	}

	pullPinned = func(context.Context, chart.Source, chart.Pin) (*chart.Chart, error) {
		return nil, chart.ErrUnsigned
	}
	if _, err := pullCharts(context.Background(), log, git.DefaultVersions); !errors.Is(err, chart.ErrUnsigned) {
		t.Errorf("a failed check: %v", err)
	}
}
