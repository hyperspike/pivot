package kubernetes

import (
	"net/http"
	"net/http/httptest"
	"reflect"
	"sync/atomic"
	"testing"

	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/rest"
)

func TestServer(t *testing.T) {
	docs := map[string]string{
		"/version": `{"gitVersion":"v1.38.0"}`,
		"/api":     `{"kind":"APIVersions","versions":["v1"]}`,
		"/apis": `{"kind":"APIGroupList","groups":[
			{"name":"apps","versions":[{"groupVersion":"apps/v1","version":"v1"}]},
			{"name":"metrics.k8s.io","versions":[{"groupVersion":"metrics.k8s.io/v1beta1","version":"v1beta1"}]}]}`,
		"/api/v1":       discoveryDocs["/api/v1"],
		"/apis/apps/v1": discoveryDocs["/apis/apps/v1"],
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
	if version != "v1.38.0" {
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

// A CRD an operator installs while pivot waits for it is found, however
// many tries that takes.
func TestMappingFindsLateKind(t *testing.T) {
	var served atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, ok := discoveryDocs[r.URL.Path]
		if r.URL.Path == "/apis/example.com/v1" && served.Load() {
			body, ok = widgets, true
		}
		if !ok {
			http.NotFound(w, r)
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
	gvk := schema.GroupVersionKind{Group: "example.com", Version: "v1", Kind: "Widget"}
	for i := range 3 {
		if _, _, err := m.Mapping(gvk); !meta.IsNoMatchError(err) {
			t.Fatalf("try %d: error = %v, want no match", i, err)
		}
	}
	served.Store(true)
	gvr, namespaced, err := m.Mapping(gvk)
	if err != nil {
		t.Fatal(err)
	}
	if want := gvk.GroupVersion().WithResource("widgets"); gvr != want || !namespaced {
		t.Errorf("mapping = %v, namespaced %v; want %v, namespaced", gvr, namespaced, want)
	}
}
