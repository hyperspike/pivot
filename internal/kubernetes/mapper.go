package kubernetes

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync"

	"github.com/pkg/errors"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/rest"
)

// restMapper maps kinds to API resources by reading the API server's
// discovery documents for one group version at a time, and caches them.
//
// client-go's discovery package would do this, but it imports kube-openapi,
// and the kube-openapi that kustomize v0.21.3 needs doesn't build with
// apimachinery v0.37. Try it again after the move to Kubernetes v0.38.
type restMapper struct {
	client *http.Client
	base   string
	mu     sync.Mutex
	cache  map[schema.GroupVersion][]metav1.APIResource
}

func newRESTMapper(config *rest.Config) (*restMapper, error) {
	client, err := rest.HTTPClientFor(config)
	if err != nil {
		return nil, errors.Wrap(err, "creating discovery http client")
	}
	base, _, err := rest.DefaultServerUrlFor(config)
	if err != nil {
		return nil, errors.Wrap(err, "finding API server URL")
	}
	return &restMapper{
		client: client,
		base:   strings.TrimSuffix(base.String(), "/"),
		cache:  map[schema.GroupVersion][]metav1.APIResource{},
	}, nil
}

// Reset forgets cached discovery, so newly installed CRDs are found.
func (m *restMapper) Reset() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.cache = map[schema.GroupVersion][]metav1.APIResource{}
}

// Mapping returns the resource for gvk and whether it is namespaced. A kind
// the server doesn't serve returns a meta.NoKindMatchError.
func (m *restMapper) Mapping(gvk schema.GroupVersionKind) (schema.GroupVersionResource, bool, error) {
	resources, err := m.resources(gvk.GroupVersion())
	if err != nil {
		return schema.GroupVersionResource{}, false, err
	}
	for _, r := range resources {
		// Skip subresources such as deployments/status, which share the kind.
		if r.Kind == gvk.Kind && !strings.Contains(r.Name, "/") {
			return gvk.GroupVersion().WithResource(r.Name), r.Namespaced, nil
		}
	}
	return schema.GroupVersionResource{}, false, &meta.NoKindMatchError{
		GroupKind:        gvk.GroupKind(),
		SearchedVersions: []string{gvk.Version},
	}
}

func (m *restMapper) resources(gv schema.GroupVersion) ([]metav1.APIResource, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if r, ok := m.cache[gv]; ok {
		return r, nil
	}
	path := "/apis/" + gv.String()
	if gv.Group == "" {
		path = "/api/" + gv.Version
	}
	resp, err := m.client.Get(m.base + path)
	if err != nil {
		return nil, errors.Wrapf(err, "discovering %s", gv)
	}
	defer func() { _ = resp.Body.Close() }()
	switch resp.StatusCode {
	case http.StatusOK:
	case http.StatusNotFound:
		// The group version isn't served (yet); don't cache that.
		return nil, &meta.NoResourceMatchError{PartialResource: gv.WithResource("")}
	default:
		return nil, fmt.Errorf("discovering %s: %s", gv, resp.Status)
	}
	list := metav1.APIResourceList{}
	if err := json.NewDecoder(resp.Body).Decode(&list); err != nil {
		return nil, errors.Wrapf(err, "decoding discovery for %s", gv)
	}
	m.cache[gv] = list.APIResources
	return list.APIResources, nil
}
