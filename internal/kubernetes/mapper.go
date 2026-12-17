package kubernetes

import (
	"cmp"
	"slices"
	"strings"

	"github.com/pkg/errors"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/discovery"
	"k8s.io/client-go/discovery/cached/memory"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/restmapper"
)

// restMapper maps kinds to API resources with client-go's discovery, which
// it caches.
type restMapper struct {
	discovery discovery.CachedDiscoveryInterface
	mapper    *restmapper.DeferredDiscoveryRESTMapper
}

func newRESTMapper(config *rest.Config) (*restMapper, error) {
	client, err := discovery.NewDiscoveryClientForConfig(config)
	if err != nil {
		return nil, errors.Wrap(err, "creating discovery client")
	}
	cached := memory.NewMemCacheClient(client)
	return &restMapper{
		discovery: cached,
		mapper:    restmapper.NewDeferredDiscoveryRESTMapper(cached),
	}, nil
}

// Reset forgets cached discovery, so newly installed CRDs are found.
func (m *restMapper) Reset() {
	m.mapper.Reset()
}

// Mapping returns the resource for gvk and whether it is namespaced. A kind
// the server doesn't serve returns an error meta.IsNoMatchError matches, and
// the next call reads discovery again: client-go's mapper only does that
// once, and a CRD an operator installs can take longer to appear.
func (m *restMapper) Mapping(gvk schema.GroupVersionKind) (schema.GroupVersionResource, bool, error) {
	mapping, err := m.mapper.RESTMapping(gvk.GroupKind(), gvk.Version)
	if err != nil {
		if meta.IsNoMatchError(err) {
			m.Reset()
		}
		return schema.GroupVersionResource{}, false, err
	}
	return mapping.Resource, mapping.Scope.Name() == meta.RESTScopeNameNamespace, nil
}

// apiResource is a resource the API server serves, at its group's
// preferred version, or at another if that one doesn't have it.
type apiResource struct {
	gvr        schema.GroupVersionResource
	kind       string
	namespaced bool
}

// listable returns every resource the API server serves that can be both
// listed and deleted, once each, without subresources. A group version
// whose resources can't be read, such as an aggregated API that is down, is
// returned in skipped rather than failing the rest.
func (m *restMapper) listable() (out []apiResource, skipped []string, err error) {
	lists, err := m.discovery.ServerPreferredResources()
	failed, partial := discovery.GroupDiscoveryFailedErrorGroups(err)
	if err != nil && !partial {
		return nil, nil, errors.Wrap(err, "reading discovery")
	}
	for gv := range failed {
		skipped = append(skipped, gv.String())
	}
	slices.Sort(skipped)
	for _, list := range discovery.FilteredBy(discovery.SupportsAllVerbs{Verbs: []string{"list", "delete"}}, lists) {
		gv, err := schema.ParseGroupVersion(list.GroupVersion)
		if err != nil {
			return nil, nil, errors.Wrap(err, "reading discovery")
		}
		// client-go returns a group version's resources in random order.
		slices.SortFunc(list.APIResources, func(a, b metav1.APIResource) int { return cmp.Compare(a.Name, b.Name) })
		for _, r := range list.APIResources {
			out = append(out, apiResource{gvr: gv.WithResource(r.Name), kind: r.Kind, namespaced: r.Namespaced})
		}
	}
	return out, skipped, nil
}

// server returns the API server's version, such as "v1.38.0", and the
// group versions it serves, such as "apps/v1", each followed by its kinds,
// such as "apps/v1/Deployment", as Helm and Argo CD give a chart's
// .Capabilities.APIVersions. A group version whose resources can't be read,
// such as an aggregated API that is down, is listed without its kinds, as
// Helm does.
func (m *restMapper) server() (string, []string, error) {
	version, err := m.discovery.ServerVersion()
	if err != nil {
		return "", nil, errors.Wrap(err, "reading the API server's version")
	}
	groups, lists, err := m.discovery.ServerGroupsAndResources()
	if err != nil && !discovery.IsGroupDiscoveryFailedError(err) {
		return "", nil, errors.Wrap(err, "reading discovery")
	}
	kinds := map[string][]string{}
	for _, list := range lists {
		for _, r := range list.APIResources {
			// Subresources such as deployments/scale aren't kinds of the
			// group version.
			if !strings.Contains(r.Name, "/") && !slices.Contains(kinds[list.GroupVersion], r.Kind) {
				kinds[list.GroupVersion] = append(kinds[list.GroupVersion], r.Kind)
			}
		}
	}
	var out []string
	for _, g := range groups {
		for _, v := range g.Versions {
			out = append(out, v.GroupVersion)
			for _, kind := range kinds[v.GroupVersion] {
				out = append(out, v.GroupVersion+"/"+kind)
			}
		}
	}
	return version.GitVersion, out, nil
}
