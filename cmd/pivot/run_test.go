package main

import (
	"bytes"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ProtonMail/go-crypto/openpgp"
	"github.com/ProtonMail/go-crypto/openpgp/armor"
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

func TestFetchSigningKey(t *testing.T) {
	fastRetries(t)
	e, err := openpgp.NewEntity("Gitea", "", "noreply@gitea.pivot.svc", nil)
	if err != nil {
		t.Fatal(err)
	}
	var public bytes.Buffer
	w, err := armor.Encode(&public, openpgp.PublicKeyType, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := e.Serialize(w); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		switch calls {
		case 1:
			w.WriteHeader(http.StatusNotFound)
		case 2:
			// Up, but the key isn't imported yet.
		case 3:
			// A page served while the forge starts.
			_, _ = w.Write([]byte("<html>starting</html>"))
		default:
			_, _ = w.Write(public.Bytes())
		}
	}))
	defer srv.Close()
	key, err := fetchSigningKey(srv.Client(), srv.URL)
	if err != nil || calls != 4 {
		t.Fatalf("fetchSigningKey() = %v after %d calls, want nil after 4", err, calls)
	}
	if want := fmt.Sprintf("%016X", e.PrimaryKey.KeyId); key.ID != want {
		t.Errorf("ID = %s, want %s", key.ID, want)
	}
	if !bytes.Equal(key.Public, public.Bytes()) {
		t.Error("public key differs from what the forge served")
	}

	never := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	defer never.Close()
	if _, err := fetchSigningKey(never.Client(), never.URL); err == nil {
		t.Error("fetchSigningKey() from a forge that never serves a key: want error")
	}
}

// TestFetchSigningKeyGivesUp checks that fetchSigningKey returns at once
// on errors a retry can't fix.
func TestFetchSigningKeyGivesUp(t *testing.T) {
	fastRetries(t)
	for name, handler := range map[string]http.HandlerFunc{
		"unauthorized": func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusUnauthorized) },
		"forbidden":    func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusForbidden) },
		"bad key": func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte(armoredPublicKey + "\n\nnot base64\n-----END PGP PUBLIC KEY BLOCK-----\n"))
		},
	} {
		calls := 0
		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls++
			handler(w, r)
		}))
		if _, err := fetchSigningKey(srv.Client(), srv.URL); err == nil || calls != 1 {
			t.Errorf("%s: fetchSigningKey() = %v after %d calls, want an error after 1", name, err, calls)
		}
		srv.Close()
	}

	// A client that doesn't trust the server's certificate.
	var conns atomic.Int32
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	srv.Config.ConnState = func(_ net.Conn, s http.ConnState) {
		if s == http.StateNew {
			conns.Add(1)
		}
	}
	srv.StartTLS()
	defer srv.Close()
	_, err := fetchSigningKey(&http.Client{}, srv.URL)
	if err == nil {
		t.Error("untrusted certificate: fetchSigningKey() = nil, want an error")
	}
	srv.Close() // waits for the server to see every connection
	if n := conns.Load(); n != 1 {
		t.Errorf("untrusted certificate: %d connections, want 1", n)
	}
}

func TestRetryableGet(t *testing.T) {
	for code, want := range map[int]bool{
		http.StatusNotFound: true, http.StatusServiceUnavailable: true, http.StatusTooManyRequests: true,
		http.StatusUnauthorized: false, http.StatusForbidden: false, http.StatusBadRequest: false,
	} {
		if got := retryableGet(&statusError{code: code}); got != want {
			t.Errorf("retryableGet(%d) = %v, want %v", code, got, want)
		}
	}
	if !retryableGet(errors.New("connection refused")) {
		t.Error("retryableGet(connection refused) = false, want true")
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
