package kubernetes

import (
	"crypto/rsa"
	"crypto/x509"
	"encoding/pem"
	"reflect"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/yaml"

	"hyperspike.io/pivot/internal/chart"
)

// principalObject finds the object of kind called name among the principal's.
func principalObject(t *testing.T, objs []*unstructured.Unstructured, kind, name string) *unstructured.Unstructured {
	t.Helper()
	for _, o := range objs {
		if o.GetKind() == kind && o.GetName() == name {
			return o
		}
	}
	t.Fatalf("no %s %s", kind, name)
	return nil
}

func TestPrincipalObjects(t *testing.T) {
	objs := PrincipalObjects("agents.example.com")
	for _, o := range objs {
		if o.GetNamespace() != ARGOCD {
			t.Errorf("%s %s is in namespace %q", o.GetKind(), o.GetName(), o.GetNamespace())
		}
	}
	// issuer follows a certificate to the Secret it's signed with.
	issuer := func(cert string) string {
		ref, _, _ := unstructured.NestedStringMap(principalObject(t, objs, "Certificate", cert).Object, SPEC, "issuerRef")
		if ref[KIND] != "Issuer" {
			t.Errorf("%s is issued by a %s, not an Issuer in its namespace", cert, ref[KIND])
		}
		secret, _, _ := unstructured.NestedString(principalObject(t, objs, "Issuer", ref[NAME]).Object, SPEC, "ca", "secretName")
		return secret
	}
	if got := issuer(PrincipalTLS); got != AgentCAName {
		t.Errorf("the principal's certificate is signed by %q, not the CA agents trust", got)
	}
	// An agent's certificate mustn't open the resource proxy, so none of
	// the proxy's may come from the agents' CA.
	for _, cert := range []string{proxyTLS, proxyClient} {
		if got := issuer(cert); got != proxyCAName {
			t.Errorf("%s is signed by %q, want the proxy's own CA", cert, got)
		}
	}
	if got := issuer(proxyCAName); got != "" {
		t.Errorf("the proxy's CA is signed by %q, want itself", got)
	}

	names, _, _ := unstructured.NestedStringSlice(principalObject(t, objs, "Certificate", PrincipalTLS).Object, SPEC, "dnsNames")
	if len(names) == 0 || names[0] != "agents.example.com" {
		t.Errorf("dnsNames = %v", names)
	}
}

func TestPrincipalObjectsIP(t *testing.T) {
	cert := principalObject(t, PrincipalObjects("192.0.2.10"), "Certificate", PrincipalTLS)
	ips, _, _ := unstructured.NestedStringSlice(cert.Object, SPEC, "ipAddresses")
	names, _, _ := unstructured.NestedStringSlice(cert.Object, SPEC, "dnsNames")
	if !reflect.DeepEqual(ips, []string{"192.0.2.10"}) || strings.Contains(strings.Join(names, ","), "192.0.2.10") {
		t.Errorf("ipAddresses = %v, dnsNames = %v", ips, names)
	}
}

// The values name the Secrets CreatePrincipal makes, and never the agent
// CA's own: its ca.crt is the pivot CA, which the principal would trust.
func TestPrincipalValuesMatchObjects(t *testing.T) {
	raw, err := chart.Releases[chart.ArgoCDAgent].Values()
	if err != nil {
		t.Fatal(err)
	}
	values := map[string]interface{}{}
	if err := yaml.Unmarshal(raw, &values); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		want string
		path []string
	}{
		{PrincipalTLS, []string{"principal", "tls", "server", "rootCaSecretName"}},
		{proxyCAName, []string{"principal", "resourceProxy", "ca", "secretName"}},
		{proxyClient, []string{"principal", "selfRegistration", "clientCertSecretName"}},
	} {
		if got, _, _ := unstructured.NestedString(values, c.path...); got != c.want {
			t.Errorf("%s = %q, want %q", strings.Join(c.path, "."), got, c.want)
		}
	}
	if r := chart.Releases[chart.ArgoCDAgent]; r.Name != principalName || r.Namespace != ARGOCD {
		t.Errorf("release = %+v, want %s in %s", r, principalName, ARGOCD)
	}
}

func TestCreatePrincipal(t *testing.T) {
	k := dryK8s(t)
	if _, err := k.PrincipalYAML(); err == nil {
		t.Error("PrincipalYAML before CreatePrincipal should fail")
	}
	if err := k.CreatePrincipal(""); err == nil {
		t.Error("want an error without an agent host")
	}
	if err := k.CreatePrincipal("agents.example.com"); err != nil {
		t.Fatal(err)
	}
	y, err := k.PrincipalYAML()
	if err != nil {
		t.Fatal(err)
	}
	docs := strings.Split(strings.TrimPrefix(string(y), "---\n"), "---\n")
	if len(docs) != len(PrincipalObjects("agents.example.com")) {
		t.Errorf("%d documents", len(docs))
	}
	for _, d := range docs {
		u := unstructured.Unstructured{}
		if err := yaml.Unmarshal([]byte(d), &u.Object); err != nil {
			t.Fatalf("%v\n%s", err, d)
		}
		if u.GetKind() == "Secret" {
			t.Errorf("Secret %s would be committed", u.GetName())
		}
	}
}

// The principal reads a PKCS#8 key.
func TestSigningKeyPEM(t *testing.T) {
	b, err := signingKeyPEM()
	if err != nil {
		t.Fatal(err)
	}
	block, _ := pem.Decode(b)
	if block == nil {
		t.Fatal("not PEM")
	}
	key, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := key.(*rsa.PrivateKey); !ok {
		t.Errorf("key is a %T", key)
	}
}

// Only a hub's argocd-server looks outside Argo CD's namespace, and its
// application controller never does: agents' Applications aren't its own.
func TestArgoValuesAgents(t *testing.T) {
	v, err := ArgoSettings{}.Values()
	if err != nil {
		t.Fatal(err)
	}
	if args, ok := v["server"].(map[string]interface{})["extraArgs"]; ok {
		t.Errorf("server.extraArgs set without Agents: %v", args)
	}
	if v, err = (ArgoSettings{Agents: true}).Values(); err != nil {
		t.Fatal(err)
	}
	y, err := yaml.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(y), "--application-namespaces=*") || strings.Contains(string(y), "application.namespaces") {
		t.Errorf("values:\n%s", y)
	}
}
