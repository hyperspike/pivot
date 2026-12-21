package kubernetes

import (
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/yaml"
)

// byKind returns the first of objs of kind.
func byKind(t *testing.T, objs []*unstructured.Unstructured, kind string) *unstructured.Unstructured {
	t.Helper()
	for _, o := range objs {
		if o.GetKind() == kind {
			return o
		}
	}
	t.Fatalf("no %s", kind)
	return nil
}

func TestVaultResource(t *testing.T) {
	v := vaultResource()
	if v.GetNamespace() != OpenBaoNamespace || v.GetName() != openBaoName {
		t.Errorf("Vault is %s/%s", v.GetNamespace(), v.GetName())
	}
	if image, _, _ := unstructured.NestedString(v.Object, SPEC, "image"); !strings.Contains(image, "openbao/openbao:") {
		t.Errorf("image = %q, want OpenBao's", image)
	}
	// OpenBao's image reads its configuration from here, not Vault's.
	if p, _, _ := unstructured.NestedString(v.Object, SPEC, "configPath"); p != "/openbao/config" {
		t.Errorf("configPath = %q", p)
	}
	// Without these, OpenBao's entrypoint fails to chown and the pod
	// crash-loops.
	env, _, _ := unstructured.NestedSlice(v.Object, SPEC, "vaultEnvsConfig")
	if len(env) != 1 || env[0].(map[string]interface{})[NAME] != "SKIP_CHOWN" {
		t.Errorf("vaultEnvsConfig = %v, want SKIP_CHOWN", env)
	}
	if uid, _, _ := unstructured.NestedInt64(v.Object, SPEC, "vaultContainerSpec", "securityContext", "runAsUser"); uid != openBaoUID {
		t.Errorf("runAsUser = %d, want openbao's %d", uid, openBaoUID)
	}
	if ns, _, _ := unstructured.NestedStringSlice(v.Object, SPEC, "caNamespaces"); len(ns) != 1 || ns[0] != CertManagerNamespace {
		t.Errorf("caNamespaces = %v: the pivot-ca issuer reads OpenBao's CA in %s", ns, CertManagerNamespace)
	}
	// One replica: the operator's Service selects the active Vault pod by a
	// label OpenBao doesn't set.
	if size, _, _ := unstructured.NestedInt64(v.Object, SPEC, "size"); size != 1 {
		t.Errorf("size = %d, want 1", size)
	}
	if r, _, _ := unstructured.NestedBool(v.Object, SPEC, "serviceRegistrationEnabled"); r {
		t.Error("serviceRegistrationEnabled: the operator's selector doesn't match OpenBao's labels")
	}
}

func TestOpenBaoConfig(t *testing.T) {
	c := openBaoConfig()
	y, err := yaml.Marshal(c)
	if err != nil {
		t.Fatal(err)
	}
	s := string(y)
	for _, want := range []string{
		// The root's key never leaves OpenBao.
		"name: internal",
		// The policy is scoped to the token's own namespace.
		"secret/data/{{identity.entity.aliases.${ accessor `kubernetes/` }.metadata.service_account_namespace}}/*",
		`path "pki/sign/` + pkiRole + `"`,
		"audience: " + issuerAudience,
		// The pivot-ca Certificate has no common name.
		"require_cn: false",
	} {
		if !strings.Contains(s, want) {
			t.Errorf("OpenBao's configuration has no %q:\n%s", want, s)
		}
	}
	// The PKI root must be generated with "internal", never "exported".
	if strings.Contains(s, "exported") {
		t.Error("the root is exported: its key would be returned, and could be kept anywhere")
	}
	// Namespaces' readers may only read.
	for _, p := range c["policies"].([]interface{}) {
		p := p.(map[string]interface{})
		if p[NAME] != "eso-namespace" {
			continue
		}
		for _, verb := range []string{"create", "update", "delete", "sudo"} {
			if strings.Contains(p["rules"].(string), `"`+verb+`"`) {
				t.Errorf("eso-namespace can %s:\n%s", verb, p["rules"])
			}
		}
	}
}

func TestOpenBaoCAObjects(t *testing.T) {
	objs := openBaoCAObjects()
	issuer := byKind(t, objs, kindClusterIssuer)
	if issuer.GetName() != CAName {
		t.Errorf("issuer is %s, want %s: everything pivot issues names it", issuer.GetName(), CAName)
	}
	vault, _, _ := unstructured.NestedMap(issuer.Object, SPEC, "vault")
	if vault[SERVER] != OpenBaoAddr || vault[PATH] != "pki/sign/"+pkiRole {
		t.Errorf("vault = %v", vault)
	}
	if ref, _, _ := unstructured.NestedString(issuer.Object, SPEC, "vault", "caBundleSecretRef", NAME); ref != openBaoTLS {
		t.Errorf("caBundleSecretRef = %q, want the operator's %s", ref, openBaoTLS)
	}
	sa, _, _ := unstructured.NestedString(issuer.Object, SPEC, "vault", "auth", "kubernetes", "serviceAccountRef", NAME)
	if sa != caIssuerSA {
		t.Errorf("serviceAccountRef = %q, want %s", sa, caIssuerSA)
	}
	cert := byKind(t, objs, kindCertificate)
	if cert.GetName() != CAName || cert.GetNamespace() != CertManagerNamespace {
		t.Errorf("certificate is %s/%s: pivot and pivot upgrade read %s/%s's ca.crt",
			cert.GetNamespace(), cert.GetName(), CertManagerNamespace, CAName)
	}
	if ca, _, _ := unstructured.NestedBool(cert.Object, SPEC, "isCA"); ca {
		t.Error("the pivot-ca Certificate is a CA: OpenBao's PKI role doesn't issue those")
	}
	// cert-manager may mint tokens for the issuer's ServiceAccount only.
	r := byKind(t, objs, "Role")
	rules, _, _ := unstructured.NestedSlice(r.Object, "rules")
	if len(rules) != 1 {
		t.Fatalf("rules = %v", rules)
	}
	rule := rules[0].(map[string]interface{})
	if rn, _ := rule["resourceNames"].([]interface{}); len(rn) != 1 || rn[0] != caIssuerSA {
		t.Errorf("resourceNames = %v, want only %s", rule["resourceNames"], caIssuerSA)
	}
}

func TestCreateOpenBao(t *testing.T) {
	k := dryK8s(t)
	if _, err := k.OpenBaoYAML(); err == nil {
		t.Error("OpenBaoYAML before CreateOpenBao should fail")
	}
	if err := k.CreateOpenBao(); err != nil {
		t.Fatal(err)
	}
	y, err := k.OpenBaoYAML()
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(y), "kind: Vault\n") {
		t.Errorf("no Vault in the committed objects:\n%s", y)
	}
	// The AppProject allows what pivot applied.
	if _, ok := k.namespaces[OpenBaoNamespace]; !ok {
		t.Error("OpenBao's namespace wasn't recorded for the AppProject")
	}
	for _, kind := range []string{"ClusterRoleBinding"} {
		found := false
		for gk := range k.clusterKinds {
			found = found || gk.Kind == kind
		}
		if !found {
			t.Errorf("%s wasn't recorded for the AppProject", kind)
		}
	}
}

func TestCreateOpenBaoCA(t *testing.T) {
	k := dryK8s(t)
	ca, err := k.CreateOpenBaoCA()
	if err != nil {
		t.Fatal(err)
	}
	if ca != nil {
		t.Error("a dry run issued a CA")
	}
	// WriteCAToFile commits them in the self-signed CA's place.
	if len(k.list["ca"]) != len(openBaoCAObjects()) {
		t.Errorf("%d CA objects to commit", len(k.list["ca"]))
	}
	if _, ok := k.clusterKinds[byKind(t, k.list["ca"], kindClusterIssuer).GroupVersionKind().GroupKind()]; !ok {
		t.Error("ClusterIssuer wasn't recorded for the AppProject")
	}
}

// An app's SecretStore signs in as the namespace's eso-reader, with the
// role whose policy keeps it to secret/<namespace>/*, and checks OpenBao's
// certificate with the TLS Secret vault-operator copies to the namespace.
func TestAppSecretsYAML(t *testing.T) {
	b, err := AppSecretsYAML("shop")
	if err != nil {
		t.Fatal(err)
	}
	var objs []*unstructured.Unstructured
	for _, d := range strings.Split(string(b), "---\n") {
		if strings.TrimSpace(d) == "" {
			continue
		}
		o := &unstructured.Unstructured{}
		if err := yaml.Unmarshal([]byte(d), &o.Object); err != nil {
			t.Fatal(err)
		}
		objs = append(objs, o)
	}
	if sa := byKind(t, objs, "ServiceAccount"); sa.GetName() != ESOReader || sa.GetNamespace() != "shop" {
		t.Errorf("ServiceAccount %s/%s", sa.GetNamespace(), sa.GetName())
	}
	store := byKind(t, objs, "SecretStore")
	if store.GetNamespace() != "shop" {
		t.Errorf("SecretStore in %s", store.GetNamespace())
	}
	vault := store.Object[SPEC].(map[string]interface{})["provider"].(map[string]interface{})["vault"].(map[string]interface{})
	for path, want := range map[string]string{
		"server":                                 OpenBaoAddr,
		"path":                                   "secret",
		"version":                                "v2",
		"auth.kubernetes.role":                   esoRole,
		"auth.kubernetes.serviceAccountRef.name": ESOReader,
		"caProvider.name":                        openBaoTLS,
		"caProvider.key":                         "ca.crt",
		"caProvider.type":                        kindSecret,
	} {
		got, _, _ := unstructured.NestedString(vault, strings.Split(path, ".")...)
		if got != want {
			t.Errorf("vault.%s = %q, want %q", path, got, want)
		}
	}
	if _, ok, _ := unstructured.NestedFieldNoCopy(vault, "caProvider", NAMESPACE); ok {
		t.Error("a namespace's SecretStore can't name caProvider's namespace")
	}
}
