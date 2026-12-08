package kubernetes

import (
	"fmt"

	"github.com/pkg/errors"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/runtime/serializer/yaml"
	"k8s.io/client-go/dynamic"

	"sigs.k8s.io/cli-utils/pkg/kstatus/status"
	"sigs.k8s.io/kustomize/api/krusty"
	"sigs.k8s.io/kustomize/api/resource"
	"sigs.k8s.io/kustomize/kyaml/filesys"
)

// fieldManager owns the fields pivot sets with server-side apply.
const fieldManager = "pivot"

// ApplyKustomize builds the kustomization at path and server-side applies
// it. Namespaces and CRDs go first and are waited on, so custom resources in
// the same build can be mapped. Then everything else is applied and waited
// on until kstatus reports it current, so the next step starts against a
// running component.
func (k *K8s) ApplyKustomize(path string) error {
	opts := krusty.MakeDefaultOptions()
	// Use kustomize's legacy kind order (namespaces and CRDs first, webhook
	// configurations last) unless the kustomization sets sortOptions.
	opts.Reorder = krusty.ReorderOptionUnspecified
	m, err := krusty.MakeKustomizer(opts).Run(filesys.MakeFsOnDisk(), path)
	if err != nil {
		k.log.Errorw("failed to run kustomize", "error", err)
		return errors.Wrap(err, "")
	}
	objs := make([]*unstructured.Unstructured, 0, len(m.Resources()))
	for _, r := range m.Resources() {
		obj, err := toUnstructured(r)
		if err != nil {
			return err
		}
		objs = append(objs, obj)
	}
	first, rest := partition(objs)
	if err := k.applyAndWait(first); err != nil {
		return err
	}
	if len(first) > 0 && k.mapper != nil {
		// New CRDs are established; drop the cached discovery so their
		// kinds map.
		k.mapper.Reset()
	}
	return k.applyAndWait(rest)
}

// ApplyResource server-side applies one kustomize resource. It doesn't wait
// for it to become ready.
func (k *K8s) ApplyResource(res *resource.Resource) error {
	obj, err := toUnstructured(res)
	if err != nil {
		return err
	}
	_, err = k.apply(obj)
	return err
}

func toUnstructured(res *resource.Resource) (*unstructured.Unstructured, error) {
	y, err := res.AsYAML()
	if err != nil {
		return nil, errors.Wrap(err, "failed to convert resource to yaml")
	}
	obj := &unstructured.Unstructured{}
	decoder := yaml.NewDecodingSerializer(unstructured.UnstructuredJSONScheme)
	if _, _, err := decoder.Decode(y, nil, obj); err != nil {
		return nil, errors.Wrap(err, "failed to decode resource")
	}
	return obj, nil
}

// partition splits objs, keeping their order, into the namespaces and CRDs
// that everything else may depend on, and the rest.
func partition(objs []*unstructured.Unstructured) (first, rest []*unstructured.Unstructured) {
	for _, obj := range objs {
		switch obj.GroupVersionKind().GroupKind() {
		case schema.GroupKind{Kind: "Namespace"},
			schema.GroupKind{Group: "apiextensions.k8s.io", Kind: "CustomResourceDefinition"}:
			first = append(first, obj)
		default:
			rest = append(rest, obj)
		}
	}
	return first, rest
}

// applied is an object pivot applied and the client to read it back with.
type applied struct {
	obj    *unstructured.Unstructured
	client dynamic.ResourceInterface
}

func (k *K8s) applyAndWait(objs []*unstructured.Unstructured) error {
	done := make([]applied, 0, len(objs))
	for _, obj := range objs {
		a, err := k.apply(obj)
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
// fields. It returns nil in a dry run.
func (k *K8s) apply(obj *unstructured.Unstructured) (*applied, error) {
	kind, name, namespace := obj.GetKind(), obj.GetName(), obj.GetNamespace()
	k.record(obj)
	if k.dryRun {
		k.log.Infow("Dry run: Applying resource", NAMESPACE, namespace, KIND, kind, NAME, name)
		return nil, nil
	}
	client, err := k.resourceClient(obj)
	if err != nil {
		k.log.Errorw("failed to map resource", "error", err, NAMESPACE, namespace, KIND, kind, NAME, name)
		return nil, err
	}
	k.log.Infow("Applying resource", NAMESPACE, namespace, KIND, kind, NAME, name)
	live, err := client.Apply(k.ctx, name, obj, metav1.ApplyOptions{FieldManager: fieldManager, Force: true})
	if err != nil {
		k.log.Errorw("failed to apply resource", "error", err, NAMESPACE, namespace, KIND, kind, NAME, name)
		return nil, errors.Wrapf(err, "applying %s %s/%s", kind, namespace, name)
	}
	return &applied{obj: live, client: client}, nil
}

// resourceClient returns a client for obj's API resource, looked up from
// discovery. A kind that doesn't map yet, such as one whose CRD an operator
// is still installing, is retried with fresh discovery.
func (k *K8s) resourceClient(obj *unstructured.Unstructured) (dynamic.ResourceInterface, error) {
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
		return nil, fmt.Errorf("%s %s is namespaced but has no namespace", gvk.Kind, obj.GetName())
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
