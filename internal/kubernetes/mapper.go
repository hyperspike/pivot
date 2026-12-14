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
// client-go's restmapper would do this. It was written while kustomize
// v0.21.3 kept client-go's discovery package from building (see go.mod), and
// can be replaced now that kustomize is held back.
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

// get decodes the discovery document at path into v.
func (m *restMapper) get(path string, v interface{}) error {
	resp, err := m.client.Get(m.base + path)
	if err != nil {
		return errors.Wrapf(err, "GET %s", path)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("GET %s: %s", path, resp.Status)
	}
	return errors.Wrapf(json.NewDecoder(resp.Body).Decode(v), "decoding %s", path)
}

// apiResource is a resource the API server serves, at its group's
// preferred version.
type apiResource struct {
	gvr        schema.GroupVersionResource
	kind       string
	namespaced bool
}

// listable returns every resource the API server serves at its group's
// preferred version that can be both listed and deleted, without
// subresources. A group version whose resources can't be read, such as an
// aggregated API that is down, is returned in skipped rather than failing
// the rest.
func (m *restMapper) listable() (out []apiResource, skipped []string, err error) {
	core := metav1.APIVersions{}
	if err := m.get("/api", &core); err != nil {
		return nil, nil, err
	}
	groups := metav1.APIGroupList{}
	if err := m.get("/apis", &groups); err != nil {
		return nil, nil, err
	}
	var gvs []schema.GroupVersion
	for _, v := range core.Versions {
		gvs = append(gvs, schema.GroupVersion{Version: v})
	}
	for _, g := range groups.Groups {
		v := g.PreferredVersion.Version
		if v == "" && len(g.Versions) > 0 {
			v = g.Versions[0].Version
		}
		if v != "" {
			gvs = append(gvs, schema.GroupVersion{Group: g.Name, Version: v})
		}
	}
	for _, gv := range gvs {
		resources, err := m.resources(gv)
		if err != nil {
			skipped = append(skipped, gv.String())
			continue
		}
		for _, r := range resources {
			if strings.Contains(r.Name, "/") || !hasVerbs(r.Verbs, "list", "delete") {
				continue
			}
			out = append(out, apiResource{gvr: gv.WithResource(r.Name), kind: r.Kind, namespaced: r.Namespaced})
		}
	}
	return out, skipped, nil
}

// hasVerbs reports whether verbs has every one of want.
func hasVerbs(verbs []string, want ...string) bool {
	for _, w := range want {
		if !includes(verbs, w) {
			return false
		}
	}
	return true
}

// server returns the API server's version, such as "v1.37.3", and the
// group versions it serves, such as "apps/v1", each followed by its kinds,
// such as "apps/v1/Deployment", as Helm and Argo CD give a chart's
// .Capabilities.APIVersions. A group version whose resources can't be read,
// such as an aggregated API that is down, is listed without its kinds, as
// Helm does.
func (m *restMapper) server() (string, []string, error) {
	var version struct {
		GitVersion string `json:"gitVersion"`
	}
	if err := m.get("/version", &version); err != nil {
		return "", nil, err
	}
	core := metav1.APIVersions{}
	if err := m.get("/api", &core); err != nil {
		return "", nil, err
	}
	groups := metav1.APIGroupList{}
	if err := m.get("/apis", &groups); err != nil {
		return "", nil, err
	}
	gvs := append([]string(nil), core.Versions...)
	for _, g := range groups.Groups {
		for _, v := range g.Versions {
			gvs = append(gvs, v.GroupVersion)
		}
	}
	out := make([]string, 0, len(gvs))
	for _, s := range gvs {
		out = append(out, s)
		gv, err := schema.ParseGroupVersion(s)
		if err != nil {
			continue
		}
		resources, err := m.resources(gv)
		if err != nil {
			continue
		}
		seen := map[string]bool{}
		for _, r := range resources {
			// Subresources such as deployments/scale aren't kinds of
			// the group version.
			if strings.Contains(r.Name, "/") || seen[r.Kind] {
				continue
			}
			seen[r.Kind] = true
			out = append(out, s+"/"+r.Kind)
		}
	}
	return version.GitVersion, out, nil
}
