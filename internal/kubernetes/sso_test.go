package kubernetes

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	goyaml "gopkg.in/yaml.v2"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/rest"
)

func TestCreateArgoSSO(t *testing.T) {
	k := dryK8s(t)
	delete(k.namespaces, ARGOCD) // so the check below sees CreateArgoSSO add it
	if err := k.CreateArgoSSO("argocd.example.com"); err != nil {
		t.Fatal(err)
	}
	apps := k.list[sso]
	if len(apps) != 2 {
		t.Fatalf("got %d OAuthApps, want 2", len(apps))
	}
	want := []struct {
		secret, redirect string
		confidential     bool
	}{
		{ArgoOAuthSecret, "https://argocd.example.com/auth/callback", true},
		{ArgoCLIOAuthSecret, ArgoCLIRedirect, false},
	}
	for i, app := range apps {
		if app.GetKind() != "OAuthApp" || app.GetNamespace() != ARGOCD {
			t.Errorf("%s/%s in namespace %q", app.GetKind(), app.GetName(), app.GetNamespace())
		}
		if ns, _, _ := unstructured.NestedString(app.Object, SPEC, "instance", NAMESPACE); ns != DefaultNamespace {
			t.Errorf("%s: instance namespace = %q", app.GetName(), ns)
		}
		if s, _, _ := unstructured.NestedString(app.Object, SPEC, "secretName"); s != want[i].secret {
			t.Errorf("%s: secretName = %q", app.GetName(), s)
		}
		if c, _, _ := unstructured.NestedBool(app.Object, SPEC, "confidential"); c != want[i].confidential {
			t.Errorf("%s: confidential = %v", app.GetName(), c)
		}
		uris, _, _ := unstructured.NestedSlice(app.Object, SPEC, "redirectURIs")
		if len(uris) != 1 || uris[0] != want[i].redirect {
			t.Errorf("%s: redirectURIs = %v", app.GetName(), uris)
		}
		if l, _, _ := unstructured.NestedString(app.Object, SPEC, "secretLabels", "app.kubernetes.io/part-of"); l != ARGOCD {
			t.Errorf("%s: secret is not labelled for Argo CD", app.GetName())
		}
	}
	if _, ok := k.namespaces[ARGOCD]; !ok {
		t.Error("argocd namespace not allowed in the AppProject")
	}
	y, err := k.ArgoSSOYAML()
	if err != nil {
		t.Fatal(err)
	}
	if strings.Count(string(y), "kind: OAuthApp") != 2 {
		t.Errorf("YAML:\n%s", y)
	}
}

// The OAuthApp CRD only exists once forge-operator has started, so creates
// are retried until it does.
func TestCreateArgoSSOWaitsForCRD(t *testing.T) {
	fastRetry(t)
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if !strings.HasSuffix(r.URL.Path, "/namespaces/argocd/oauthapps") {
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
		}
		if calls.Add(1) <= 2 {
			w.WriteHeader(http.StatusNotFound)
			_ = json.NewEncoder(w).Encode(map[string]interface{}{
				KIND: "Status", APIVERSION: "v1", "status": "Failure", "reason": "NotFound", "code": 404,
			})
			return
		}
		w.WriteHeader(http.StatusCreated)
		b := map[string]interface{}{}
		_ = json.NewDecoder(r.Body).Decode(&b)
		_ = json.NewEncoder(w).Encode(b)
	}))
	t.Cleanup(srv.Close)
	client, err := dynamic.NewForConfig(&rest.Config{Host: srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	k := dryK8s(t)
	k.dryRun = false
	k.client = client
	if err := k.CreateArgoSSO("argocd.example.com"); err != nil {
		t.Fatal(err)
	}
	if n := calls.Load(); n != 4 {
		t.Errorf("got %d creates, want 4 (2 failed, then 2 OAuthApps)", n)
	}
}

// A create the API server rejects fails at once rather than being retried.
func TestCreateArgoSSODoesNotRetryInvalid(t *testing.T) {
	fastRetry(t)
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnprocessableEntity)
		_ = json.NewEncoder(w).Encode(map[string]interface{}{
			KIND: "Status", APIVERSION: "v1", "status": "Failure", "reason": "Invalid", "code": 422,
		})
	}))
	t.Cleanup(srv.Close)
	client, err := dynamic.NewForConfig(&rest.Config{Host: srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	k := dryK8s(t)
	k.dryRun = false
	k.client = client
	if err := k.CreateArgoSSO("argocd.example.com"); err == nil {
		t.Fatal("expected an error")
	}
	if n := calls.Load(); n != 1 {
		t.Errorf("got %d creates, want 1", n)
	}
}

func TestArgoSSOYAMLNeedsCreate(t *testing.T) {
	if _, err := dryK8s(t).ArgoSSOYAML(); err == nil {
		t.Error("expected an error before CreateArgoSSO")
	}
}

func TestArgoOIDCPatch(t *testing.T) {
	ca := "-----BEGIN CERTIFICATE-----\nabc\n-----END CERTIFICATE-----\n"
	p, err := ArgoOIDCPatch("argocd.example.com", "git.example.com", []byte(ca))
	if err != nil {
		t.Fatal(err)
	}
	m := map[string]interface{}{}
	if err := goyaml.Unmarshal(p, &m); err != nil {
		t.Fatal(err)
	}
	if name := m[METADATA].(map[interface{}]interface{})[NAME]; name != "argocd-cm" {
		t.Errorf("patches %v", name)
	}
	data := m["data"].(map[interface{}]interface{})
	if data["url"] != "https://argocd.example.com" {
		t.Errorf("url = %v", data["url"])
	}
	cfg := oidcConfig{}
	if err := goyaml.Unmarshal([]byte(data["oidc.config"].(string)), &cfg); err != nil {
		t.Fatal(err)
	}
	if cfg.Issuer != "https://git.example.com/" {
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

	p, err = ArgoOIDCPatch("argocd.example.com", "git.example.com", nil)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(p), "rootCA") {
		t.Errorf("rootCA set without a CA:\n%s", p)
	}
}

func TestArgoRBACPatch(t *testing.T) {
	p, err := ArgoRBACPatch()
	if err != nil {
		t.Fatal(err)
	}
	m := map[string]interface{}{}
	if err := goyaml.Unmarshal(p, &m); err != nil {
		t.Fatal(err)
	}
	policy := m["data"].(map[interface{}]interface{})["policy.csv"].(string)
	for _, line := range []string{"g, infra:admin, role:admin", "g, infra:readers, role:readonly"} {
		if !strings.Contains(policy, line) {
			t.Errorf("policy.csv has no %q:\n%s", line, policy)
		}
	}
}
