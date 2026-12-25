package kubernetes

import (
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/rest"
)

func TestArgoServerCertificate(t *testing.T) {
	cert := ArgoServerCertificate("argocd.example.com")
	if cert.GetNamespace() != ARGOCD || cert.GetName() != argoServerTLS {
		t.Errorf("certificate is %s/%s", cert.GetNamespace(), cert.GetName())
	}
	if s, _, _ := unstructured.NestedString(cert.Object, SPEC, "secretName"); s != argoServerTLS {
		t.Errorf("secretName = %q, want %s, which argocd-server serves with", s, argoServerTLS)
	}
	issuer, _, _ := unstructured.NestedStringMap(cert.Object, SPEC, "issuerRef")
	if issuer[NAME] != CAName || issuer[KIND] != kindClusterIssuer {
		t.Errorf("issuerRef = %v, want the pivot CA, which Gitea trusts", issuer)
	}
	names, _, _ := unstructured.NestedStringSlice(cert.Object, SPEC, "dnsNames")
	has := map[string]bool{}
	for _, n := range names {
		has[n] = true
	}
	if !has[ArgoServerHost] {
		t.Errorf("dnsNames = %v, want %s, the webhook's host", names, ArgoServerHost)
	}
	if !has["argocd.example.com"] {
		t.Errorf("dnsNames = %v, want argocd.example.com, where the Ingress serves it", names)
	}
	if !strings.HasPrefix(ArgoWebhookURL, "https://"+ArgoServerHost+"/") {
		t.Errorf("ArgoWebhookURL = %s", ArgoWebhookURL)
	}
}

func TestGiteaSendsWebhookToArgo(t *testing.T) {
	k := dryK8s(t)
	if err := k.CreateGitea(Gitea, "pivot", "p", "r", "git.local.net", false); err != nil {
		t.Fatal(err)
	}
	forge := k.list[GITEA][0]
	if trust, _, _ := unstructured.NestedBool(forge.Object, SPEC, "trustCertIssuer"); !trust {
		t.Error("the Forge must trust the pivot CA to verify argocd-server")
	}
	if hosts, _, _ := unstructured.NestedStringSlice(forge.Object, SPEC, "webhookHosts"); !reflect.DeepEqual(hosts, []string{ArgoServerHost}) {
		t.Errorf("spec.webhookHosts = %v", hosts)
	}
	config, _, _ := unstructured.NestedSlice(forge.Object, SPEC, "config")
	for _, c := range config {
		if c.(map[string]interface{})["section"] == "webhook" {
			t.Errorf("spec.config has a [webhook] section, which Gitea 28 ignores: %v", c)
		}
	}

	committed := k.list[GITEA][len(k.list[GITEA])-1]
	for name, repo := range map[string]*unstructured.Unstructured{testCommitted: committed, testLive: k.infraRepo([]string{"pivot"})} {
		hooks, _, _ := unstructured.NestedSlice(repo.Object, SPEC, "webhooks")
		if len(hooks) != 1 {
			t.Fatalf("%s: webhooks = %v", name, hooks)
		}
		hook := hooks[0].(map[string]interface{})
		if hook["url"] != ArgoWebhookURL || hook["type"] != "gogs" {
			t.Errorf("%s: webhook = %v, want a gogs hook to %s", name, hook, ArgoWebhookURL)
		}
		if !reflect.DeepEqual(hook["events"], []interface{}{"push"}) {
			t.Errorf("%s: events = %v", name, hook["events"])
		}
		ref, _ := hook["secretRef"].(map[string]interface{})
		if ref[NAME] != ArgoWebhookSecret || ref["key"] != webhookKey {
			t.Errorf("%s: secretRef = %v", name, ref)
		}
	}
}

func TestArgoWebhookYAMLNeedsCreate(t *testing.T) {
	if _, err := dryK8s(t).ArgoWebhookYAML(); err == nil {
		t.Error("expected an error before CreateArgoWebhook")
	}
}

// CreateArgoWebhook commits only the certificate, puts the secret in the
// pivot namespace for Gitea, and adds it to argocd-secret for Argo CD
// without replacing the rest of argocd-secret.
func TestCreateArgoWebhook(t *testing.T) {
	type req struct {
		method, path, contentType string
		body                      map[string]interface{}
	}
	var (
		mu   sync.Mutex
		reqs []req
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		b := map[string]interface{}{}
		_ = json.Unmarshal(raw, &b)
		mu.Lock()
		reqs = append(reqs, req{r.Method, r.URL.Path, r.Header.Get("Content-Type"), b})
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		switch r.Method {
		case http.MethodPost:
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write(raw)
		default:
			_ = json.NewEncoder(w).Encode(map[string]interface{}{APIVERSION: "v1", KIND: "Secret"})
		}
	}))
	t.Cleanup(srv.Close)
	client, err := dynamic.NewForConfig(&rest.Config{Host: srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	k := dryK8s(t)
	k.dryRun = false
	k.client = client
	if err := k.CreateArgoWebhook("argocd.example.com", "s3cret"); err != nil {
		t.Fatal(err)
	}
	if len(reqs) != 2 {
		t.Fatalf("CreateArgoWebhook made %d requests, want 2, not argocd-secret's patch: %v", len(reqs), reqs)
	}
	if err := k.TrustArgoWebhook("s3cret"); err != nil {
		t.Fatal(err)
	}

	if len(reqs) != 3 {
		t.Fatalf("got %d requests, want 3: %v", len(reqs), reqs)
	}
	if reqs[0].path != "/apis/cert-manager.io/v1/namespaces/argocd/certificates" {
		t.Errorf("first request: %s %s", reqs[0].method, reqs[0].path)
	}
	secret := reqs[1]
	if secret.path != "/api/v1/namespaces/"+DefaultNamespace+"/secrets" {
		t.Errorf("webhook Secret created at %s", secret.path)
	}
	if v, _, _ := unstructured.NestedString(secret.body, "stringData", webhookKey); v != "s3cret" {
		t.Errorf("webhook Secret = %v", secret.body)
	}
	patch := reqs[2]
	if patch.method != http.MethodPatch || patch.path != "/api/v1/namespaces/argocd/secrets/"+argoSecret ||
		patch.contentType != "application/merge-patch+json" {
		t.Errorf("argocd-secret: %s %s (%s), want a merge patch", patch.method, patch.path, patch.contentType)
	}
	data, _, _ := unstructured.NestedStringMap(patch.body, DATA)
	if len(data) != 1 || data[argoWebhookKey] != base64.StdEncoding.EncodeToString([]byte("s3cret")) {
		t.Errorf("argocd-secret patch data = %v, want only %s", data, argoWebhookKey)
	}

	y, err := k.ArgoWebhookYAML()
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(y), "s3cret") || !strings.Contains(string(y), "kind: Certificate") {
		t.Errorf("committed YAML must be only the certificate:\n%s", y)
	}
}
