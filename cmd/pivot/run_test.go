package main

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	gogit "github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing/transport"
	"go.uber.org/zap"
)

func fastRetries(t *testing.T) {
	old := retryInterval
	retryInterval = time.Millisecond
	t.Cleanup(func() { retryInterval = old })
}

func TestPushWithRetry(t *testing.T) {
	fastRetries(t)
	log := zap.NewNop().Sugar()
	flaky := errors.New("connection refused")
	for _, tc := range []struct {
		name    string
		errs    []error // returned in order, then nil
		always  error   // returned on every call when set
		wantErr bool
		calls   int
	}{
		{name: "succeeds after transient errors", errs: []error{flaky, flaky}, calls: 3},
		{name: "remote missing fails at once", always: gogit.ErrRemoteNotFound, wantErr: true, calls: 1},
		{name: "diverged remote fails at once", always: gogit.ErrNonFastForwardUpdate, wantErr: true, calls: 1},
		{name: "auth retried while the user is created",
			errs: []error{transport.ErrAuthorizationFailed, transport.ErrAuthenticationRequired}, calls: 3},
		{name: "auth fails after authRetries", always: transport.ErrAuthorizationFailed, wantErr: true, calls: authRetries},
		{name: "transient errors give up after retries", always: flaky, wantErr: true, calls: retries},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			err := pushWithRetry(log, func() error {
				calls++
				if tc.always != nil {
					return tc.always
				}
				if calls <= len(tc.errs) {
					return tc.errs[calls-1]
				}
				return nil
			})
			if (err != nil) != tc.wantErr {
				t.Errorf("err = %v, wantErr %v", err, tc.wantErr)
			}
			if calls != tc.calls {
				t.Errorf("calls = %d, want %d", calls, tc.calls)
			}
		})
	}
}

func TestWaitHealthy(t *testing.T) {
	fastRetries(t)
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if calls < 3 {
			w.WriteHeader(http.StatusInternalServerError)
		}
	}))
	defer srv.Close()
	if err := waitHealthy(srv.Client(), srv.URL); err != nil || calls != 3 {
		t.Errorf("waitHealthy() = %v after %d calls, want nil after 3", err, calls)
	}

	down := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer down.Close()
	if err := waitHealthy(down.Client(), down.URL); err == nil {
		t.Error("waitHealthy() on a server that never comes up: want error")
	}
}

func TestRemoveHint(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "infra")
	if got := removeHint(dir); got != "" {
		t.Errorf("removeHint(missing) = %q, want empty", got)
	}
	if err := os.Mkdir(dir, 0750); err != nil {
		t.Fatal(err)
	}
	if got := removeHint(dir); got == "" {
		t.Error("removeHint(existing) is empty")
	}
}

func TestReadPassword(t *testing.T) {
	f := filepath.Join(t.TempDir(), "pw")
	if err := os.WriteFile(f, []byte("from-file\n"), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PIVOT_PASSWD", "from-env")
	if got, _ := readPassword(f); got != "from-file" {
		t.Errorf("file: got %q", got)
	}
	if got, _ := readPassword(""); got != "from-env" {
		t.Errorf("env: got %q", got)
	}
	t.Setenv("PIVOT_PASSWD", "")
	if got, _ := readPassword(""); len(got) != 16 {
		t.Errorf("generated: got %q", got)
	}
	empty := filepath.Join(t.TempDir(), "empty")
	if err := os.WriteFile(empty, nil, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := readPassword(empty); err == nil {
		t.Error("expected an error for an empty password file")
	}
}
