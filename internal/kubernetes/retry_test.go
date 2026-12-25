package kubernetes

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/rest"
)

func TestRetryWait(t *testing.T) {
	want := []time.Duration{250 * time.Millisecond, 500 * time.Millisecond, time.Second,
		2 * time.Second, 4 * time.Second, 5 * time.Second, 5 * time.Second}
	for i, w := range want {
		if got := retryWait(i); got != w {
			t.Errorf("retryWait(%d) = %v, want %v", i, got, w)
		}
	}
	if got := retryWait(64); got != retryInterval {
		t.Errorf("retryWait(64) = %v, want %v", got, retryInterval)
	}
}

// retry gives up after retryAttempts waits of retryInterval, with the
// quicker tries before them on top.
func TestRetryQuickTriesAreExtra(t *testing.T) {
	oldFirst, oldInterval, oldAttempts := retryFirst, retryInterval, retryAttempts
	t.Cleanup(func() { retryFirst, retryInterval, retryAttempts = oldFirst, oldInterval, oldAttempts })
	retryFirst, retryInterval, retryAttempts = time.Millisecond, 4*time.Millisecond, 3
	k := dryK8s(t)
	calls := 0
	err := k.retry("test", func() error { calls++; return errors.New("not yet") })
	// Waits of 1ms and 2ms, then three of 4ms.
	if err == nil || calls != 5 {
		t.Errorf("%d calls, %v; want 5 and an error", calls, err)
	}
}

func TestRestartRepoServer(t *testing.T) {
	var method, path, selector string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		method, path, selector = r.Method, r.URL.Path, r.URL.Query().Get("labelSelector")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte("{}"))
	}))
	t.Cleanup(srv.Close)
	client, err := dynamic.NewForConfig(&rest.Config{Host: srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	k := dryK8s(t)
	if err := k.RestartRepoServer(); err != nil || method != "" {
		t.Fatalf("dry run: %v, sent %s %s", err, method, path)
	}
	k.dryRun = false
	k.client = client
	if err := k.RestartRepoServer(); err != nil {
		t.Fatal(err)
	}
	if method != http.MethodDelete || path != "/api/v1/namespaces/argocd/pods" || selector != repoServerLabel {
		t.Errorf("sent %s %s?labelSelector=%s, want the repo server's pods deleted", method, path, selector)
	}
}

func TestWithRateLimit(t *testing.T) {
	c := &rest.Config{}
	withRateLimit(c)
	if c.QPS != clientQPS || c.Burst != clientBurst {
		t.Errorf("QPS %v, burst %d", c.QPS, c.Burst)
	}
	c = &rest.Config{QPS: 7, Burst: 9}
	withRateLimit(c)
	if c.QPS != 7 || c.Burst != 9 {
		t.Errorf("kept QPS %v, burst %d, want 7, 9", c.QPS, c.Burst)
	}
}
