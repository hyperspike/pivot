package kubernetes

import (
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// The runners register in the infra org, follow the Forge into its file,
// and run unprivileged: rootless Docker in the pod's own user namespace.
func TestCreateRunner(t *testing.T) {
	k := dryK8s(t)
	if err := k.CreateGitea(Forgejo, "pivot", "p", "r", "git.local.net", false); err != nil {
		t.Fatal(err)
	}
	if err := k.CreateRunner(); err != nil {
		t.Fatal(err)
	}
	objs := k.list[GITEA]
	runner := objs[len(objs)-1]
	if runner.GetKind() != "Runner" || runner.GetName() != RunnerName || runner.GetNamespace() != k.Namespace() {
		t.Fatalf("last object is %s %s/%s, want Runner %s/%s",
			runner.GetKind(), runner.GetNamespace(), runner.GetName(), k.Namespace(), RunnerName)
	}
	org, _, _ := unstructured.NestedString(runner.Object, SPEC, "org", NAME)
	if org != infraOrg {
		t.Errorf("spec.org.name = %q, want %q", org, infraOrg)
	}
	for _, field := range []string{"rootless", "userNamespaces"} {
		if v, _, _ := unstructured.NestedBool(runner.Object, SPEC, field); !v {
			t.Errorf("spec.%s isn't set", field)
		}
	}
	labels, _, _ := unstructured.NestedStringSlice(runner.Object, SPEC, "labels")
	if len(labels) != 1 || labels[0] != RunnerLabel {
		t.Errorf("spec.labels = %v, want [%s]", labels, RunnerLabel)
	}
}

func TestCheckUserNamespaces(t *testing.T) {
	for version, ok := range map[string]bool{
		"v1.33.0":       true,
		"v1.37.3":       true,
		"v1.33.0-eks-1": true,
		"v1.34.1+k3s1":  true,
		"v1.32.9":       false,
		"v1.30.0-gke.1": false,
		"not a version": false,
	} {
		if err := CheckUserNamespaces(version); (err == nil) != ok {
			t.Errorf("CheckUserNamespaces(%q) = %v, want ok: %v", version, err, ok)
		}
	}
}

// The forge's Ingress takes request bodies of any size, so an image's
// layers can be pushed to the registry at --remote.
func TestForgeIngressBodySize(t *testing.T) {
	k := dryK8s(t)
	if err := k.CreateGitea(Forgejo, "pivot", "p", "r", "git.local.net", false); err != nil {
		t.Fatal(err)
	}
	v, _, _ := unstructured.NestedString(k.list[GITEA][0].Object, SPEC, "ingress", "annotations", IngressBodySizeAnnotation)
	if v != "0" {
		t.Errorf("spec.ingress.annotations[%s] = %q, want \"0\"", IngressBodySizeAnnotation, v)
	}
}
