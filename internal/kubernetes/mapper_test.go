package kubernetes

import (
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"

	"k8s.io/client-go/rest"
)

func TestServer(t *testing.T) {
	docs := map[string]string{
		"/version": `{"gitVersion":"v1.37.3"}`,
		"/api":     `{"kind":"APIVersions","versions":["v1"]}`,
		"/apis": `{"kind":"APIGroupList","groups":[
			{"name":"apps","versions":[{"groupVersion":"apps/v1","version":"v1"}]},
			{"name":"metrics.k8s.io","versions":[{"groupVersion":"metrics.k8s.io/v1beta1","version":"v1beta1"}]}]}`,
		"/api/v1":       discovery["/api/v1"],
		"/apis/apps/v1": discovery["/apis/apps/v1"],
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, ok := docs[r.URL.Path]
		if !ok {
			// An aggregated API that is down.
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	m, err := newRESTMapper(&rest.Config{Host: srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	version, apis, err := m.server()
	if err != nil {
		t.Fatal(err)
	}
	if version != "v1.37.3" {
		t.Errorf("version = %q", version)
	}
	// Kinds follow their group version; a subresource's kind isn't
	// repeated, and a group version that can't be read has no kinds.
	want := []string{
		"v1", "v1/Namespace", "v1/ConfigMap",
		"apps/v1", "apps/v1/Deployment",
		"metrics.k8s.io/v1beta1",
	}
	if !reflect.DeepEqual(apis, want) {
		t.Errorf("APIs = %v, want %v", apis, want)
	}
}
