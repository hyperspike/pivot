package kubernetes

import (
	"bytes"
	"embed"
	"errors"
	"fmt"
	"io"
	"path"
	"sort"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	utilyaml "k8s.io/apimachinery/pkg/util/yaml"
)

// GatekeeperPolicies is the infra directory of Gatekeeper's policies, and
// its Application in the init ApplicationSet.
const GatekeeperPolicies = "gatekeeper-policies"

// Gatekeeper's API groups: its ConstraintTemplates', and the constraints'
// kinds it makes from them, which are all cluster-scoped.
const (
	gatekeeperTemplatesGroup   = "templates.gatekeeper.sh"
	gatekeeperConstraintsGroup = "constraints.gatekeeper.sh"
	kindConstraintTemplate     = "ConstraintTemplate"
)

// policies are the ConstraintTemplates and constraints pivot run
// --gatekeeper commits; see policies/README.md.
//
//go:embed policies/*.yaml
var policies embed.FS

// GatekeeperPolicyFiles returns the files of the GatekeeperPolicies
// directory, by name, as pivot commits them: the policies, comments and
// all.
func GatekeeperPolicyFiles() (map[string][]byte, error) {
	entries, err := policies.ReadDir("policies")
	if err != nil {
		return nil, err
	}
	out := make(map[string][]byte, len(entries))
	for _, e := range entries {
		b, err := policies.ReadFile(path.Join("policies", e.Name()))
		if err != nil {
			return nil, err
		}
		out[e.Name()] = b
	}
	return out, nil
}

// gatekeeperPolicies parses the policy files into ConstraintTemplates and
// the constraints that use them, each in file name order.
func gatekeeperPolicies() (templates, constraints []*unstructured.Unstructured, err error) {
	files, err := GatekeeperPolicyFiles()
	if err != nil {
		return nil, nil, err
	}
	names := make([]string, 0, len(files))
	for name := range files {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		objs, err := decodeAll(files[name])
		if err != nil {
			return nil, nil, fmt.Errorf("policies/%s: %w", name, err)
		}
		for _, obj := range objs {
			switch gk := obj.GroupVersionKind().GroupKind(); {
			case gk == schema.GroupKind{Group: gatekeeperTemplatesGroup, Kind: kindConstraintTemplate}:
				templates = append(templates, obj)
			case gk.Group == gatekeeperConstraintsGroup:
				constraints = append(constraints, obj)
			default:
				return nil, nil, fmt.Errorf("policies/%s: %s %s is neither a ConstraintTemplate nor a constraint",
					name, obj.GetKind(), obj.GetName())
			}
		}
	}
	return templates, constraints, nil
}

// decodeAll decodes every object in a multi-document YAML file, skipping
// empty documents.
func decodeAll(b []byte) ([]*unstructured.Unstructured, error) {
	var out []*unstructured.Unstructured
	d := utilyaml.NewYAMLOrJSONDecoder(bytes.NewReader(b), 4096)
	for {
		obj := map[string]interface{}{}
		if err := d.Decode(&obj); err != nil {
			if errors.Is(err, io.EOF) {
				return out, nil
			}
			return nil, err
		}
		if len(obj) == 0 {
			continue
		}
		u := &unstructured.Unstructured{Object: obj}
		if u.GetKind() == "" || u.GetName() == "" {
			return nil, fmt.Errorf("an object without a kind or a name")
		}
		out = append(out, u)
	}
}

// CreateGatekeeperPolicies applies Gatekeeper's policies, which pivot
// commits to the GatekeeperPolicies directory: the ConstraintTemplates,
// then the constraints, whose kinds Gatekeeper makes from the templates.
// Gatekeeper must be running. The init ApplicationSet syncs the directory
// from then on.
func (k *K8s) CreateGatekeeperPolicies() error {
	templates, constraints, err := gatekeeperPolicies()
	if err != nil {
		return err
	}
	if len(templates) == 0 || len(constraints) == 0 {
		return errors.New("no Gatekeeper policies to apply")
	}
	if err := k.ApplyRelease("", templates, constraints); err != nil {
		return fmt.Errorf("applying Gatekeeper's policies: %w", err)
	}
	k.list[GatekeeperPolicies] = append(templates, constraints...)
	return nil
}

// gatekeeperClusterScoped reports whether gk is one of Gatekeeper's
// policy kinds, which are cluster-scoped: a dry run, which has no
// discovery, can't tell from a constraint's kind.
func gatekeeperClusterScoped(gk schema.GroupKind) bool {
	return gk.Group == gatekeeperConstraintsGroup ||
		gk == schema.GroupKind{Group: gatekeeperTemplatesGroup, Kind: kindConstraintTemplate}
}
