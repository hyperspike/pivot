package main

import (
	"context"
	"crypto/x509"
	"errors"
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
			&url.Error{Op: "Get", Err: &net.OpError{Op: "dial", Err: errors.New("refused")}}, retries},
		{"a dropped connection is retried", &url.Error{Op: "Put", Err: io.ErrUnexpectedEOF}, retries},
		{"a bad certificate isn't", &url.Error{Op: "Get", Err: x509.UnknownAuthorityError{}}, 1},
		{"a cancellation isn't", &url.Error{Op: "Get", Err: context.Canceled}, 1},
		{"another transport error isn't",
			&url.Error{Op: "Get", Err: errors.New("the registry's token realm \"x\" isn't a URL")}, 1},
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
