package kubernetes

import (
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/yaml"
)

func TestAgentCACertificate(t *testing.T) {
	cert := AgentCACertificate()
	// crucible-operator's default --agent-ca-secret.
	if cert.GetNamespace() != ARGOCD || cert.GetName() != "argocd-agent-ca" {
		t.Errorf("certificate is %s/%s, want argocd/argocd-agent-ca", cert.GetNamespace(), cert.GetName())
	}
	if s, _, _ := unstructured.NestedString(cert.Object, SPEC, "secretName"); s != AgentCAName {
		t.Errorf("secretName = %q, want %s", s, AgentCAName)
	}
	if ca, _, _ := unstructured.NestedBool(cert.Object, SPEC, "isCA"); !ca {
		t.Error("the agent CA must be a CA: crucible-operator refuses one that isn't")
	}
	issuer, _, _ := unstructured.NestedStringMap(cert.Object, SPEC, "issuerRef")
	if issuer[NAME] != CAName || issuer[KIND] != kindClusterIssuer {
		t.Errorf("issuerRef = %v, want the pivot CA's ClusterIssuer", issuer)
	}
	// Every agent keeps the CA as its trust anchor; a new key on renewal
	// would cut them all off from the principal.
	if p, _, _ := unstructured.NestedString(cert.Object, SPEC, "privateKey", "rotationPolicy"); p != "Never" {
		t.Errorf("privateKey.rotationPolicy = %q, want Never", p)
	}
	usages, _, _ := unstructured.NestedStringSlice(cert.Object, SPEC, "usages")
	if !strings.Contains(strings.Join(usages, ","), "cert sign") {
		t.Errorf("usages = %v, want cert sign", usages)
	}
}

func TestCreateAgentCA(t *testing.T) {
	k := dryK8s(t)
	if _, err := k.AgentCAYAML(); err == nil {
		t.Error("AgentCAYAML before CreateAgentCA should fail")
	}
	if err := k.CreateAgentCA(); err != nil {
		t.Fatal(err)
	}
	y, err := k.AgentCAYAML()
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]interface{}{}
	if err := yaml.Unmarshal(y, &got); err != nil {
		t.Fatalf("%v\n%s", err, y)
	}
	u := unstructured.Unstructured{Object: got}
	if u.GetKind() != "Certificate" || u.GetName() != AgentCAName || u.GetNamespace() != ARGOCD {
		t.Errorf("committed %s %s/%s", u.GetKind(), u.GetNamespace(), u.GetName())
	}
	// Argo CD's AppProject allows what pivot applied: the argocd namespace.
	if _, ok := k.namespaces[ARGOCD]; !ok {
		t.Error("the agent CA's namespace wasn't recorded for the AppProject")
	}
}
