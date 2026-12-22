package kubernetes

import (
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

// Every constraint uses a template pivot commits, only warns, and matches
// only Pods: generated policies ignore spec.match.scope
// (open-policy-agent/gatekeeper#4960), so a cluster-scoped kind would be
// matched however it's scoped.
func TestGatekeeperPolicies(t *testing.T) {
	templates, constraints, err := gatekeeperPolicies()
	if err != nil {
		t.Fatal(err)
	}
	if len(templates) == 0 || len(templates) != len(constraints) {
		t.Fatalf("%d templates and %d constraints, want one constraint each", len(templates), len(constraints))
	}
	kinds := map[string]bool{}
	for _, tmpl := range templates {
		kind, _, _ := unstructured.NestedString(tmpl.Object, "spec", "crd", "spec", "names", "kind")
		if kind == "" {
			t.Errorf("template %s names no kind", tmpl.GetName())
		}
		if strings.ToLower(kind) != tmpl.GetName() {
			t.Errorf("template %s makes kind %s: Gatekeeper wants its name to be the kind's, in lower case", tmpl.GetName(), kind)
		}
		kinds[kind] = true
		targets, _, _ := unstructured.NestedSlice(tmpl.Object, "spec", "targets")
		cel := false
		for _, target := range targets {
			code, _, _ := unstructured.NestedSlice(target.(map[string]interface{}), "code")
			for _, c := range code {
				cel = cel || c.(map[string]interface{})["engine"] == "K8sNativeValidation"
			}
		}
		if !cel {
			t.Errorf("template %s has no CEL, so the API server can't check it itself", tmpl.GetName())
		}
	}
	for _, c := range constraints {
		name := c.GetName()
		if !kinds[c.GetKind()] {
			t.Errorf("constraint %s is a %s, which no template makes", name, c.GetKind())
		}
		if a, _, _ := unstructured.NestedString(c.Object, "spec", "enforcementAction"); a != "warn" {
			t.Errorf("constraint %s's enforcementAction is %q, want warn", name, a)
		}
		if _, ok, _ := unstructured.NestedFieldNoCopy(c.Object, "spec", "match", "scope"); ok {
			t.Errorf("constraint %s sets match.scope, which its generated policy ignores", name)
		}
		matches, _, _ := unstructured.NestedSlice(c.Object, "spec", "match", "kinds")
		for _, m := range matches {
			ks, _, _ := unstructured.NestedStringSlice(m.(map[string]interface{}), "kinds")
			groups, _, _ := unstructured.NestedStringSlice(m.(map[string]interface{}), "apiGroups")
			if strings.Join(ks, ",") != "Pod" || strings.Join(groups, ",") != "" {
				t.Errorf("constraint %s matches %v in %v, want only Pods", name, ks, groups)
			}
		}
		ann := c.GetAnnotations()
		if ann["argocd.argoproj.io/sync-wave"] != "1" ||
			ann["argocd.argoproj.io/sync-options"] != "SkipDryRunOnMissingResource=true" {
			t.Errorf("constraint %s would be synced before its kind exists: %v", name, ann)
		}
	}
}

// What pivot commits is what it applies, and the kustomization lists every
// policy file.
func TestGatekeeperPolicyFiles(t *testing.T) {
	files, err := GatekeeperPolicyFiles()
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := files["constraints.yaml"]; !ok {
		t.Errorf("no constraints.yaml in %v", files)
	}
	for name := range files {
		if !strings.HasSuffix(name, ".yaml") {
			t.Errorf("%s would be committed but not applied", name)
		}
	}
}

// A dry run applies the policies as cluster-scoped, so the AppProject
// allows their kinds, and the init ApplicationSet syncs their directory.
func TestCreateGatekeeperPoliciesDryRun(t *testing.T) {
	k := dryK8s(t)
	if err := k.CreateGatekeeperPolicies(); err != nil {
		t.Fatal(err)
	}
	for _, o := range k.list[GatekeeperPolicies] {
		if o.GetNamespace() != "" {
			t.Errorf("%s %s was put in namespace %s", o.GetKind(), o.GetName(), o.GetNamespace())
		}
	}
	for _, gk := range []schema.GroupKind{
		{Group: gatekeeperTemplatesGroup, Kind: kindConstraintTemplate},
		{Group: gatekeeperConstraintsGroup, Kind: "PivotContainerLimits"},
	} {
		if _, ok := k.clusterKinds[gk]; !ok {
			t.Errorf("the AppProject won't allow %s", gk)
		}
	}
	elements, _, _ := unstructured.NestedSlice(k.dirApps().Object, "spec", "generators")
	list := elements[0].(map[string]interface{})["list"].(map[string]interface{})["elements"].([]interface{})
	found := false
	for _, e := range list {
		found = found || e.(map[string]interface{})[PATH] == GatekeeperPolicies
	}
	if !found {
		t.Errorf("the init ApplicationSet doesn't sync %s: %v", GatekeeperPolicies, list)
	}
	if len(dryK8s(t).list[GatekeeperPolicies]) != 0 {
		t.Error("policies without Gatekeeper")
	}
}

func TestDecodeAll(t *testing.T) {
	objs, err := decodeAll([]byte("# c\n---\napiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: a\n---\n"))
	if err != nil || len(objs) != 1 {
		t.Fatalf("got %d objects, %v", len(objs), err)
	}
	if _, err := decodeAll([]byte("apiVersion: v1\nkind: ConfigMap\n")); err == nil {
		t.Error("an object without a name")
	}
}
