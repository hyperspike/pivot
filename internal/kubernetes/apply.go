package kubernetes

import (
	"fmt"

	"github.com/pkg/errors"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"

	"sigs.k8s.io/cli-utils/pkg/kstatus/status"
)

// fieldManager owns the fields pivot sets with server-side apply.
const fieldManager = "pivot"

// managedAnnotation marks an object pivot applied or created that would
// otherwise carry nothing but its name: the API server doesn't track
// metadata.name or metadata.namespace as fields, so it drops the field
// manager entry of such an object, such as a bare Namespace or
// ServiceAccount, and pivot uninstall couldn't tell it was pivot's.
const managedAnnotation = "pivot.hyperspike.io/managed-by"

// marked returns obj, or, if it has no fields but its kind and identity, a
// copy of it with managedAnnotation, so pivot's field manager entry
// survives. obj is left alone: it's also what pivot commits.
func marked(obj *unstructured.Unstructured) *unstructured.Unstructured {
	if !bare(obj) {
		return obj
	}
	obj = obj.DeepCopy()
	obj.SetAnnotations(map[string]string{managedAnnotation: fieldManager})
	return obj
}

// bare reports whether obj has no fields but apiVersion, kind and its
// metadata's name and namespace.
func bare(obj *unstructured.Unstructured) bool {
	for key, v := range obj.Object {
		switch key {
		case APIVERSION, KIND:
		case METADATA:
			meta, ok := v.(map[string]interface{})
			if !ok {
				return false
			}
			for mk := range meta {
				if mk != NAME && mk != NAMESPACE {
					return false
				}
			}
		default:
			return false
		}
	}
	return true
}

// ApplyRelease server-side applies a rendered chart's objects a stage at a
// time: its pre-install hooks, then its objects, then its post-install
// hooks. Each stage is waited on until kstatus reports every object in it
// current, so a hook Job has finished before the objects after it are
// applied, and the next step starts against a running component. Within a
// stage, namespaces and CRDs go first and are waited on, so custom
// resources in the same stage can be mapped. Admission webhook
// configurations are applied last, after the rest of the stage, so they
// can't reject the stage's own objects, as kustomize orders them. They're
// applied before the stage is waited on, though, as Helm and Argo CD do:
// some operators, CloudNativePG's among them, patch their own webhook
// configurations as they start, and don't become ready until they exist. A
// namespaced object without a namespace is put in namespace, the release's,
// as Helm and Argo CD do.
func (k *K8s) ApplyRelease(namespace string, stages ...[]*unstructured.Unstructured) error {
	for _, objs := range stages {
		first, rest, last := partition(objs)
		if err := k.applyAndWait(namespace, first); err != nil {
			return err
		}
		if len(first) > 0 && k.mapper != nil {
			// New CRDs are established; drop the cached discovery so their
			// kinds map.
			k.mapper.Reset()
		}
		if err := k.applyAndWait(namespace, append(rest, last...)); err != nil {
			return err
		}
	}
	return nil
}

// partition splits objs, keeping their order, into the namespaces and CRDs
// that everything else may depend on, the admission webhook configurations
// that could reject everything else until their backend is up, and the rest.
func partition(objs []*unstructured.Unstructured) (first, rest, last []*unstructured.Unstructured) {
	for _, obj := range objs {
		switch obj.GroupVersionKind().GroupKind() {
		case schema.GroupKind{Kind: "Namespace"},
			schema.GroupKind{Group: "apiextensions.k8s.io", Kind: kindCRD}:
			first = append(first, obj)
		case schema.GroupKind{Group: admissionGroup, Kind: "MutatingWebhookConfiguration"},
			schema.GroupKind{Group: admissionGroup, Kind: "ValidatingWebhookConfiguration"}:
			last = append(last, obj)
		default:
			rest = append(rest, obj)
		}
	}
	return first, rest, last
}

// applied is an object pivot applied and the client to read it back with.
type applied struct {
	obj    *unstructured.Unstructured
	client dynamic.ResourceInterface
}

func (k *K8s) applyAndWait(namespace string, objs []*unstructured.Unstructured) error {
	done := make([]applied, 0, len(objs))
	for _, obj := range objs {
		a, err := k.apply(namespace, obj)
		if err != nil {
			return err
		}
		if a != nil {
			done = append(done, *a)
		}
	}
	for _, a := range done {
		if err := k.waitReady(a); err != nil {
			return err
		}
	}
	return nil
}

// apply server-side applies obj as pivot, taking ownership of conflicting
// fields, in namespace if it's namespaced and has none. It returns nil in a
// dry run.
func (k *K8s) apply(namespace string, obj *unstructured.Unstructured) (*applied, error) {
	if k.dryRun {
		// No discovery to ask, so the kind decides.
		gk := obj.GroupVersionKind().GroupKind()
		if obj.GetNamespace() == "" && !clusterScoped[gk] && !gatekeeperClusterScoped(gk) {
			obj.SetNamespace(namespace)
		}
		k.record(obj)
		k.log.Infow("Dry run: Applying resource", NAMESPACE, obj.GetNamespace(), KIND, obj.GetKind(), NAME, obj.GetName())
		return nil, nil
	}
	client, err := k.resourceClient(namespace, obj)
	if err != nil {
		k.log.Errorw("failed to map resource", "error", err, NAMESPACE, obj.GetNamespace(),
			KIND, obj.GetKind(), NAME, obj.GetName())
		return nil, err
	}
	kind, name, ns := obj.GetKind(), obj.GetName(), obj.GetNamespace()
	k.record(obj)
	k.log.Infow("Applying resource", NAMESPACE, ns, KIND, kind, NAME, name)
	live, err := client.Apply(k.ctx, name, marked(obj), metav1.ApplyOptions{FieldManager: fieldManager, Force: true})
	if err != nil {
		k.log.Errorw("failed to apply resource", "error", err, NAMESPACE, ns, KIND, kind, NAME, name)
		return nil, errors.Wrapf(err, "applying %s %s/%s", kind, ns, name)
	}
	return &applied{obj: live, client: client}, nil
}

// clusterScoped are the cluster-scoped kinds pivot applies, and the
// built-in ones a chart could bring, for a dry run, which has no discovery
// to ask. Kinds from a chart's own CRDs are found from those.
var clusterScoped = map[schema.GroupKind]bool{
	{Kind: "PersistentVolume"}:                                                  true,
	{Group: "storage.k8s.io", Kind: "StorageClass"}:                             true,
	{Group: "storage.k8s.io", Kind: "CSIDriver"}:                                true,
	{Group: "storage.k8s.io", Kind: "VolumeAttributesClass"}:                    true,
	{Group: "networking.k8s.io", Kind: "IngressClass"}:                          true,
	{Group: "node.k8s.io", Kind: "RuntimeClass"}:                                true,
	{Group: admissionGroup, Kind: "ValidatingAdmissionPolicy"}:                  true,
	{Group: admissionGroup, Kind: "ValidatingAdmissionPolicyBinding"}:           true,
	{Group: admissionGroup, Kind: "MutatingAdmissionPolicy"}:                    true,
	{Group: admissionGroup, Kind: "MutatingAdmissionPolicyBinding"}:             true,
	{Group: "flowcontrol.apiserver.k8s.io", Kind: "FlowSchema"}:                 true,
	{Group: "flowcontrol.apiserver.k8s.io", Kind: "PriorityLevelConfiguration"}: true,
	{Kind: "Namespace"}:                                              true,
	{Group: "apiextensions.k8s.io", Kind: kindCRD}:                   true,
	{Group: "rbac.authorization.k8s.io", Kind: "ClusterRole"}:        true,
	{Group: "rbac.authorization.k8s.io", Kind: "ClusterRoleBinding"}: true,
	{Group: admissionGroup, Kind: "MutatingWebhookConfiguration"}:    true,
	{Group: admissionGroup, Kind: "ValidatingWebhookConfiguration"}:  true,
	{Group: "apiregistration.k8s.io", Kind: "APIService"}:            true,
	{Group: "scheduling.k8s.io", Kind: "PriorityClass"}:              true,
	{Group: certManagerGroup, Kind: kindClusterIssuer}:               true,
}

// resourceClient returns a client for obj's API resource, looked up from
// discovery, and puts obj in namespace if it's namespaced and has none. A
// kind that doesn't map yet, such as one whose CRD an operator is still
// installing, is retried with fresh discovery.
func (k *K8s) resourceClient(namespace string, obj *unstructured.Unstructured) (dynamic.ResourceInterface, error) {
	gvk := obj.GroupVersionKind()
	var gvr schema.GroupVersionResource
	var namespaced bool
	err := k.retry(gvk.String()+" API", func() error {
		var err error
		gvr, namespaced, err = k.mapper.Mapping(gvk)
		return err
	})
	if err != nil {
		return nil, errors.Wrapf(err, "mapping %s", gvk)
	}
	if !namespaced {
		return k.client.Resource(gvr), nil
	}
	if obj.GetNamespace() == "" {
		if namespace == "" {
			return nil, fmt.Errorf("%s %s is namespaced but has no namespace", gvk.Kind, obj.GetName())
		}
		obj.SetNamespace(namespace)
	}
	return k.client.Resource(gvr).Namespace(obj.GetNamespace()), nil
}

// waitReady polls a until kstatus reports it current.
func (k *K8s) waitReady(a applied) error {
	kind, name := a.obj.GetKind(), a.obj.GetName()
	what := fmt.Sprintf("%s %s/%s to be ready", kind, a.obj.GetNamespace(), name)
	return k.retry(what, func() error {
		live, err := a.client.Get(k.ctx, name, metav1.GetOptions{})
		if err != nil {
			return err
		}
		res, err := status.Compute(live)
		if err != nil {
			return errors.Wrap(err, "computing status")
		}
		if res.Status != status.CurrentStatus {
			return fmt.Errorf("%s: %s", res.Status, res.Message)
		}
		return nil
	})
}
