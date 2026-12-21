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
