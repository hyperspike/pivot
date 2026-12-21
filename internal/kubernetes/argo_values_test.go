package kubernetes

import (
	"reflect"
	"strings"
	"testing"

	goyaml "gopkg.in/yaml.v2"
)

func TestArgoSettingsValues(t *testing.T) {
	ca := "-----BEGIN CERTIFICATE-----\nabc\n-----END CERTIFICATE-----\n"
	v, err := ArgoSettings{
		ArgoHost:      "argocd.example.com",
		GiteaHost:     "git.example.com",
		InClusterHost: "gitea.pivot.svc",
		CA:            []byte(ca),
		Keys:          testKeys,
	}.Values()
	if err != nil {
		t.Fatal(err)
	}
	if got := v["global"]; !reflect.DeepEqual(got, map[string]interface{}{"domain": "argocd.example.com"}) {
		t.Errorf("global = %v", got)
	}
	configs := v["configs"].(map[string]interface{})

	oidc := configs["cm"].(map[string]interface{})["oidc.config"].(string)
	cfg := oidcConfig{}
	if err := goyaml.Unmarshal([]byte(oidc), &cfg); err != nil {
		t.Fatal(err)
	}
	// Exactly the issuer the forge's discovery document names, with no
	// trailing slash, or Argo CD won't sign anyone in.
	if cfg.Issuer != "https://git.example.com" {
		t.Errorf("issuer = %q", cfg.Issuer)
	}
	if cfg.ClientID != "$argocd-gitea-oauth:clientID" || cfg.ClientSecret != "$argocd-gitea-oauth:clientSecret" {
		t.Errorf("client = %q / %q", cfg.ClientID, cfg.ClientSecret)
	}
	if cfg.CLIClientID != "$argocd-cli-gitea-oauth:clientID" {
		t.Errorf("cliClientID = %q", cfg.CLIClientID)
	}
	if cfg.RootCA != ca {
		t.Errorf("rootCA = %q", cfg.RootCA)
	}
	if !strings.Contains(strings.Join(cfg.RequestedScopes, ","), "groups") {
		t.Errorf("scopes = %v", cfg.RequestedScopes)
	}

	rbac := configs["rbac"].(map[string]interface{})
	for _, line := range []string{"g, infra:admin, role:admin", "g, infra:readers, role:readonly"} {
		if !strings.Contains(rbac["policy.csv"].(string), line) {
			t.Errorf("policy.csv has no %q:\n%s", line, rbac["policy.csv"])
		}
	}
	if rbac["scopes"] != "[groups]" {
		t.Errorf("rbac scopes = %v", rbac["scopes"])
	}

	// The registry's token realm is the public host, so both are trusted.
	certs := configs["tls"].(map[string]interface{})["certificates"].(map[string]interface{})
	if len(certs) != 2 || certs["gitea.pivot.svc"] != ca || certs["git.example.com"] != ca {
		t.Errorf("tls certificates = %v", certs)
	}

	keys := configs["gpg"].(map[string]interface{})["keys"].(map[string]interface{})
	if len(keys) != len(testKeys) {
		t.Errorf("gpg keys = %v", keys)
	}
	for _, k := range testKeys {
		if keys[k.ID] != string(k.Public) {
			t.Errorf("gpg key %s = %q, want %q", k.ID, keys[k.ID], k.Public)
		}
	}

	// A dry run has no CA.
	v, err = ArgoSettings{ArgoHost: "a", GiteaHost: "g", InClusterHost: "i"}.Values()
	if err != nil {
		t.Fatal(err)
	}
	configs = v["configs"].(map[string]interface{})
	if _, ok := configs["tls"]; ok {
		t.Error("tls set without a CA")
	}
	if _, ok := configs["gpg"]; ok {
		t.Error("gpg set without keys")
	}
	if strings.Contains(configs["cm"].(map[string]interface{})["oidc.config"].(string), "rootCA") {
		t.Error("rootCA set without a CA")
	}
}

// argocd-server's Ingress is at global.domain, with argocd-server-tls, and
// talks HTTPS to argocd-server; a hub's agents add to server, not replace it.
func TestArgoSettingsIngress(t *testing.T) {
	for _, agents := range []bool{false, true} {
		v, err := ArgoSettings{ArgoHost: "argocd.example.com", GiteaHost: "g", InClusterHost: "i", Agents: agents}.Values()
		if err != nil {
			t.Fatal(err)
		}
		server := v["server"].(map[string]interface{})
		ingress := server["ingress"].(map[string]interface{})
		if ingress["enabled"] != true || ingress["tls"] != true || ingress["ingressClassName"] != ingressClass {
			t.Errorf("agents %v: ingress = %v", agents, ingress)
		}
		if _, ok := ingress["hostname"]; ok {
			t.Errorf("agents %v: hostname set; the chart takes global.domain", agents)
		}
		if a := ingress["annotations"].(map[string]interface{}); a[nginxBackendProtocol] != "HTTPS" {
			t.Errorf("agents %v: annotations = %v", agents, a)
		}
		if _, ok := server["extraArgs"]; ok != agents {
			t.Errorf("agents %v: extraArgs = %v", agents, server["extraArgs"])
		}
	}
}

// With ACME, Argo CD checks GiteaHost against the ACME server's roots, both
// for SSO and for registry tokens, the in-cluster host against the pivot CA
// and those roots, and the Ingress serves its own certificate.
func TestArgoSettingsACME(t *testing.T) {
	roots, _ := KnownRoots(LetsEncrypt)
	ca := []byte("-----BEGIN CERTIFICATE-----\npivot\n-----END CERTIFICATE-----")
	v, err := ArgoSettings{ArgoHost: testArgoHost, GiteaHost: "git.example.com", InClusterHost: "forgejo.pivot.svc",
		WorkloadGitHost: "workloads.example.com", CA: ca, PublicRoots: roots}.Values()
	if err != nil {
		t.Fatal(err)
	}
	configs := v["configs"].(map[string]interface{})
	certs := configs["tls"].(map[string]interface{})["certificates"].(map[string]interface{})
	if certs["git.example.com"] != string(roots) {
		t.Errorf("git.example.com is checked against %q, want the ACME roots", certs["git.example.com"])
	}
	if in := certs["forgejo.pivot.svc"].(string); !strings.HasPrefix(in, string(ca)+"\n") || !strings.HasSuffix(in, string(roots)) {
		t.Errorf("the in-cluster host is checked against %q, want the pivot CA and the ACME roots", in)
	}
	if certs["workloads.example.com"] != string(ca) {
		t.Error("the workloads' host isn't checked against the pivot CA, which issues its certificate")
	}
	oidc := configs["cm"].(map[string]interface{})["oidc.config"].(string)
	if !strings.Contains(oidc, strings.Split(string(roots), "\n")[1]) {
		t.Errorf("oidc.config's rootCA isn't the ACME roots:\n%s", oidc)
	}
	if strings.Contains(oidc, "pivot\n") {
		t.Errorf("oidc.config's rootCA has the pivot CA:\n%s", oidc)
	}
	ingress := v["server"].(map[string]interface{})["ingress"].(map[string]interface{})
	if _, ok := ingress["tls"]; ok {
		t.Errorf("ingress.tls is set, which would serve argocd-server-tls: %v", ingress)
	}
	want := []interface{}{map[string]interface{}{"hosts": []interface{}{testArgoHost}, "secretName": argoIngressTLS}}
	if !reflect.DeepEqual(ingress["extraTls"], want) {
		t.Errorf("ingress.extraTls = %v, want %v", ingress["extraTls"], want)
	}

	// A dry run has no pivot CA, but still knows the ACME roots.
	v, err = ArgoSettings{ArgoHost: "a", GiteaHost: "g", InClusterHost: "i", PublicRoots: roots}.Values()
	if err != nil {
		t.Fatal(err)
	}
	certs = v["configs"].(map[string]interface{})["tls"].(map[string]interface{})["certificates"].(map[string]interface{})
	if _, ok := certs["i"]; ok || certs["g"] != string(roots) {
		t.Errorf("dry run certificates = %v", certs)
	}
}
