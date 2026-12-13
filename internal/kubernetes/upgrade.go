package kubernetes

import (
	"sort"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

// Footprint returns what the pivot AppProject must allow for a release's
// rendered objects to sync: the cluster-scoped kinds among them, and the
// namespaces they're in, namespace, the release's, for those that give
// none. An object's scope comes from a CRD among the objects, then the
// cluster's discovery, then, in a dry run or for a kind the cluster doesn't
// serve yet, the kinds pivot knows to be cluster-scoped.
func (k *K8s) Footprint(namespace string, stages ...[]*unstructured.Unstructured) ([]schema.GroupKind, []string) {
	crdScope := map[schema.GroupKind]bool{}
	for _, objs := range stages {
		for _, obj := range objs {
			if obj.GroupVersionKind().GroupKind() != (schema.GroupKind{Group: "apiextensions.k8s.io", Kind: kindCRD}) {
				continue
			}
			group, _, _ := unstructured.NestedString(obj.Object, SPEC, "group")
			kind, _, _ := unstructured.NestedString(obj.Object, SPEC, "names", "kind")
			scope, _, _ := unstructured.NestedString(obj.Object, SPEC, "scope")
			crdScope[schema.GroupKind{Group: group, Kind: kind}] = scope == "Cluster"
		}
	}
	kinds := map[schema.GroupKind]struct{}{}
	namespaces := map[string]struct{}{}
	for _, objs := range stages {
		for _, obj := range objs {
			gvk := obj.GroupVersionKind()
			cluster, ok := crdScope[gvk.GroupKind()]
			if !ok && k.mapper != nil {
				if _, namespaced, err := k.mapper.Mapping(gvk); err == nil {
					cluster, ok = !namespaced, true
				}
			}
			if !ok {
				cluster = clusterScoped[gvk.GroupKind()]
			}
			switch {
			case cluster:
				kinds[gvk.GroupKind()] = struct{}{}
			case obj.GetNamespace() != "":
				namespaces[obj.GetNamespace()] = struct{}{}
			default:
				namespaces[namespace] = struct{}{}
			}
		}
	}
	outKinds := make([]schema.GroupKind, 0, len(kinds))
	for gk := range kinds {
		outKinds = append(outKinds, gk)
	}
	sort.Slice(outKinds, func(i, j int) bool { return outKinds[i].String() < outKinds[j].String() })
	outNS := make([]string, 0, len(namespaces))
	for ns := range namespaces {
		outNS = append(outNS, ns)
	}
	sort.Strings(outNS)
	return outKinds, outNS
}

// CA returns the pivot CA's PEM certificate, from the Secret cert-manager
// issued it to.
func (k *K8s) CA() ([]byte, error) {
	secret, err := k.client.Resource(secretsGVR).Namespace(CertManagerNamespace).Get(k.ctx, CAName, metav1.GetOptions{})
	if err != nil {
		return nil, err
	}
	return secretValue(secret, "ca.crt")
}
