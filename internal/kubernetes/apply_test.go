package kubernetes

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"go.uber.org/zap"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/rest"
	sigsyaml "sigs.k8s.io/yaml"
)

// STATUS is an object's status field.
const STATUS = "status"

// apiServer is a fake API server that serves discovery, records server-side
// applies in order, and reports applied objects ready after notReadyGets
// reads.
type apiServer struct {
	t            *testing.T
	mu           sync.Mutex
	applies      []string // request paths, in order
	events       []string // "apply <path>" and "get <path>", in order
	objs         map[string]map[string]interface{}
	gets         map[string]int
	notReadyGets int
	crdApplied   bool
}

var discoveryDocs = map[string]string{
	"/api": `{"kind":"APIVersions","versions":["v1"]}`,
	"/apis": `{"kind":"APIGroupList","groups":[
		{"name":"apps","versions":[{"groupVersion":"apps/v1","version":"v1"}]},
		{"name":"networking.k8s.io","versions":[{"groupVersion":"networking.k8s.io/v1","version":"v1"}]},
		{"name":"apiextensions.k8s.io","versions":[{"groupVersion":"apiextensions.k8s.io/v1","version":"v1"}]},
		{"name":"admissionregistration.k8s.io","versions":[{"groupVersion":"admissionregistration.k8s.io/v1","version":"v1"}]},
		{"name":"example.com","versions":[{"groupVersion":"example.com/v1","version":"v1"}]}]}`,
	"/api/v1": `{"kind":"APIResourceList","groupVersion":"v1","resources":[
		{"name":"namespaces","namespaced":false,"kind":"Namespace"},
		{"name":"configmaps","namespaced":true,"kind":"ConfigMap"}]}`,
	"/apis/apps/v1": `{"kind":"APIResourceList","groupVersion":"apps/v1","resources":[
		{"name":"deployments","namespaced":true,"kind":"Deployment"},
		{"name":"deployments/status","namespaced":true,"kind":"Deployment"}]}`,
	"/apis/networking.k8s.io/v1": `{"kind":"APIResourceList","groupVersion":"networking.k8s.io/v1","resources":[
		{"name":"ingresses","namespaced":true,"kind":"Ingress"}]}`,
	"/apis/apiextensions.k8s.io/v1": `{"kind":"APIResourceList","groupVersion":"apiextensions.k8s.io/v1","resources":[
		{"name":"customresourcedefinitions","namespaced":false,"kind":"CustomResourceDefinition"}]}`,
	"/apis/admissionregistration.k8s.io/v1": `{"kind":"APIResourceList","groupVersion":"admissionregistration.k8s.io/v1","resources":[
		{"name":"mutatingwebhookconfigurations","namespaced":false,"kind":"MutatingWebhookConfiguration"}]}`,
}

// widgets is served only once the Widget CRD has been applied.
const widgets = `{"kind":"APIResourceList","groupVersion":"example.com/v1","resources":[
	{"name":"widgets","namespaced":true,"kind":"Widget"}]}`

func (s *apiServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	if body, ok := discoveryDocs[r.URL.Path]; ok && r.Method == http.MethodGet {
		_, _ = w.Write([]byte(body))
		return
	}
	if r.URL.Path == "/apis/example.com/v1" {
		if !s.crdApplied {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write([]byte(widgets))
		return
	}
	switch r.Method {
	case http.MethodPatch:
		if ct := r.Header.Get("Content-Type"); ct != "application/apply-patch+yaml" {
			s.t.Errorf("%s: content type %q, want server-side apply", r.URL.Path, ct)
		}
		if q := r.URL.Query(); q.Get("fieldManager") != fieldManager || q.Get("force") != "true" {
			s.t.Errorf("%s: query %q, want fieldManager=pivot&force=true", r.URL.Path, r.URL.RawQuery)
		}
		obj := map[string]interface{}{}
		_ = json.NewDecoder(r.Body).Decode(&obj)
		if obj[KIND] == kindCRD {
			s.crdApplied = true
		}
		s.applies = append(s.applies, r.URL.Path)
		s.events = append(s.events, "apply "+r.URL.Path)
		s.objs[r.URL.Path] = obj
		_ = json.NewEncoder(w).Encode(obj)
	case http.MethodGet:
		obj, ok := s.objs[r.URL.Path]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			_ = json.NewEncoder(w).Encode(map[string]interface{}{
				KIND: "Status", APIVERSION: "v1", STATUS: "Failure", "reason": "NotFound", "code": 404,
			})
			return
		}
		s.gets[r.URL.Path]++
		s.events = append(s.events, "get "+r.URL.Path)
		if s.gets[r.URL.Path] > s.notReadyGets {
			markReady(obj)
		}
		_ = json.NewEncoder(w).Encode(obj)
	default:
		s.t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
		w.WriteHeader(http.StatusMethodNotAllowed)
	}
}

// markReady gives obj the status a controller would once it is ready.
func markReady(obj map[string]interface{}) {
	cond := func(t string) map[string]interface{} {
		return map[string]interface{}{"type": t, "status": "True"}
	}
	switch obj[KIND] {
	case kindCRD:
		obj[STATUS] = map[string]interface{}{
			"conditions": []interface{}{cond("Established"), cond("NamesAccepted")},
		}
	case "Deployment":
		obj[STATUS] = map[string]interface{}{
			"replicas": 1, "updatedReplicas": 1, "readyReplicas": 1, "availableReplicas": 1,
			"conditions": []interface{}{cond("Available")},
		}
	}
}

func applyK8s(t *testing.T, notReadyGets int) (*K8s, *apiServer) {
	t.Helper()
	old := retryInterval
	retryInterval = time.Millisecond
	t.Cleanup(func() { retryInterval = old })
	s := &apiServer{t: t, objs: map[string]map[string]interface{}{}, gets: map[string]int{}, notReadyGets: notReadyGets}
	srv := httptest.NewServer(s)
	t.Cleanup(srv.Close)
	config := &rest.Config{Host: srv.URL}
	client, err := dynamic.NewForConfig(config)
	if err != nil {
		t.Fatal(err)
	}
	k, err := NewK8s(context.Background(), zap.NewNop().Sugar(), "", "", true)
	if err != nil {
		t.Fatal(err)
	}
	k.dryRun = false
	k.client = client
	if k.mapper, err = newRESTMapper(config); err != nil {
		t.Fatal(err)
	}
	return k, s
}

// objs decodes YAML documents into objects.
func objs(t *testing.T, docs ...string) []*unstructured.Unstructured {
	t.Helper()
	out := make([]*unstructured.Unstructured, 0, len(docs))
	for _, d := range docs {
		obj := &unstructured.Unstructured{}
		if err := sigsyaml.Unmarshal([]byte(d), &obj.Object); err != nil {
			t.Fatal(err)
		}
		out = append(out, obj)
	}
	return out
}

const (
	widgetYAML = `apiVersion: example.com/v1
kind: Widget
metadata: {name: w, namespace: demo}
`
	ingressYAML = `apiVersion: networking.k8s.io/v1
kind: Ingress
metadata: {name: web, namespace: demo}
`
	deploymentYAML = `apiVersion: apps/v1
kind: Deployment
metadata: {name: web, namespace: demo}
spec: {replicas: 1}
`
	crdYAML = `apiVersion: apiextensions.k8s.io/v1
kind: CustomResourceDefinition
metadata: {name: widgets.example.com}
`
	namespaceYAML = `apiVersion: v1
kind: Namespace
metadata: {name: demo}
`
)

func TestApplyRelease(t *testing.T) {
	k, s := applyK8s(t, 2)
	cm := "apiVersion: v1\nkind: ConfigMap\nmetadata: {name: after}\n"
	if err := k.ApplyRelease("demo",
		objs(t, widgetYAML, ingressYAML, deploymentYAML, crdYAML, namespaceYAML),
		objs(t, cm),
	); err != nil {
		t.Fatal(err)
	}
	pos := map[string]int{}
	for i, p := range s.applies {
		pos[p] = i
	}
	const (
		ns     = "/api/v1/namespaces/demo"
		crd    = "/apis/apiextensions.k8s.io/v1/customresourcedefinitions/widgets.example.com"
		widget = "/apis/example.com/v1/namespaces/demo/widgets/w"
		ing    = "/apis/networking.k8s.io/v1/namespaces/demo/ingresses/web"
		deploy = "/apis/apps/v1/namespaces/demo/deployments/web"
		after  = "/api/v1/namespaces/demo/configmaps/after"
	)
	for _, p := range []string{ns, crd, widget, ing, deploy, after} {
		if _, ok := pos[p]; !ok {
			t.Errorf("%s was not applied; applied %v", p, s.applies)
		}
	}
	if pos[ns] > pos[widget] || pos[crd] > pos[widget] {
		t.Errorf("namespace and CRD should be applied before the widget: %v", s.applies)
	}
	if pos[after] < pos[deploy] {
		t.Errorf("the second stage was applied before the first: %v", s.applies)
	}
	// The CRD and Deployment were read until ready, before the next stage.
	for _, p := range []string{crd, deploy} {
		if s.gets[p] != 3 {
			t.Errorf("%s read %d times, want 3", p, s.gets[p])
		}
	}
}

// Webhook configurations are applied after the rest of their stage, but
// before it's waited on: CloudNativePG's operator patches its own as it
// starts, and isn't ready until they exist.
func TestApplyReleaseWebhooksBeforeWaiting(t *testing.T) {
	k, s := applyK8s(t, 2)
	mwc := "apiVersion: admissionregistration.k8s.io/v1\nkind: MutatingWebhookConfiguration\nmetadata: {name: hook}\n"
	if err := k.ApplyRelease("demo", objs(t, mwc, deploymentYAML)); err != nil {
		t.Fatal(err)
	}
	const (
		deploy = "/apis/apps/v1/namespaces/demo/deployments/web"
		hook   = "/apis/admissionregistration.k8s.io/v1/mutatingwebhookconfigurations/hook"
	)
	pos := map[string]int{}
	for i, e := range s.events {
		if _, seen := pos[e]; !seen {
			pos[e] = i
		}
	}
	for _, e := range []string{"apply " + deploy, "apply " + hook, "get " + deploy} {
		if _, ok := pos[e]; !ok {
			t.Fatalf("no %q in %v", e, s.events)
		}
	}
	if pos["apply "+hook] < pos["apply "+deploy] {
		t.Errorf("the webhook configuration should be applied after the Deployment: %v", s.events)
	}
	if pos["apply "+hook] > pos["get "+deploy] {
		t.Errorf("the webhook configuration should be applied before the Deployment is waited on: %v", s.events)
	}
}

func TestApplyNamespacedWithoutNamespace(t *testing.T) {
	k, s := applyK8s(t, 0)
	cm := "apiVersion: v1\nkind: ConfigMap\nmetadata: {name: c}\n"
	err := k.ApplyRelease("", objs(t, cm))
	if err == nil || !strings.Contains(err.Error(), "no namespace") {
		t.Errorf("want a missing namespace error, got %v", err)
	}
	// The release's namespace, but not for a cluster-scoped object.
	if err := k.ApplyRelease("demo", objs(t, cm, crdYAML)); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{"/api/v1/namespaces/demo/configmaps/c",
		"/apis/apiextensions.k8s.io/v1/customresourcedefinitions/widgets.example.com"} {
		if _, ok := s.objs[p]; !ok {
			t.Errorf("%s not applied: %v", p, s.applies)
		}
	}
}

func TestApplyUnknownKind(t *testing.T) {
	old := retryAttempts
	retryAttempts = 3
	t.Cleanup(func() { retryAttempts = old })
	k, s := applyK8s(t, 0)
	if err := k.ApplyRelease("demo", objs(t, widgetYAML)); err == nil {
		t.Error("want an error for a kind the server doesn't serve")
	}
	if len(s.applies) != 0 {
		t.Errorf("applied %v", s.applies)
	}
}

func TestApplyReleaseDryRun(t *testing.T) {
	k := dryK8s(t)
	cm := "apiVersion: v1\nkind: ConfigMap\nmetadata: {name: c}\n"
	if err := k.ApplyRelease("other", objs(t, namespaceYAML, ingressYAML, cm, crdYAML)); err != nil {
		t.Fatal(err)
	}
	for _, ns := range []string{"demo", "other"} {
		if _, ok := k.namespaces[ns]; !ok {
			t.Errorf("dry run should still record the %s namespace", ns)
		}
	}
	for _, gk := range []schema.GroupKind{{Kind: "Namespace"}, {Group: "apiextensions.k8s.io", Kind: kindCRD}} {
		if _, ok := k.clusterKinds[gk]; !ok {
			t.Errorf("dry run should record %s as cluster-scoped", gk)
		}
	}
	if len(k.clusterKinds) != 2 {
		t.Errorf("cluster kinds = %v", k.clusterKinds)
	}
}

func TestPartition(t *testing.T) {
	obj := func(apiVersion, kind string) *unstructured.Unstructured {
		return &unstructured.Unstructured{Object: map[string]interface{}{APIVERSION: apiVersion, KIND: kind}}
	}
	first, rest, last := partition([]*unstructured.Unstructured{
		obj("admissionregistration.k8s.io/v1", "ValidatingWebhookConfiguration"),
		obj("v1", "ConfigMap"),
		obj("apiextensions.k8s.io/v1", kindCRD),
		obj("example.com/v1", "Namespace"), // not core: stays in rest
		obj("v1", "Namespace"),
		obj("apps/v1", "Deployment"),
		obj("admissionregistration.k8s.io/v1", "MutatingWebhookConfiguration"),
	})
	kinds := func(objs []*unstructured.Unstructured) string {
		s := make([]string, 0, len(objs))
		for _, o := range objs {
			s = append(s, o.GetAPIVersion()+"/"+o.GetKind())
		}
		return strings.Join(s, ",")
	}
	if got, want := kinds(first), "apiextensions.k8s.io/v1/CustomResourceDefinition,v1/Namespace"; got != want {
		t.Errorf("first = %s, want %s", got, want)
	}
	if got, want := kinds(rest), "v1/ConfigMap,example.com/v1/Namespace,apps/v1/Deployment"; got != want {
		t.Errorf("rest = %s, want %s", got, want)
	}
	if got, want := kinds(last), "admissionregistration.k8s.io/v1/ValidatingWebhookConfiguration,"+
		"admissionregistration.k8s.io/v1/MutatingWebhookConfiguration"; got != want {
		t.Errorf("last = %s, want %s", got, want)
	}
}

// A bare object, such as a Namespace or ServiceAccount with only a name,
// is applied with pivot's mark, since the API server keeps no field
// manager entry for it. The object passed in, which pivot also commits,
// is left alone, and one with fields of its own isn't marked.
func TestApplyMarksBareObjects(t *testing.T) {
	k, s := applyK8s(t, 0)
	cm := "apiVersion: v1\nkind: ConfigMap\nmetadata: {name: bare}\n"
	in := objs(t, namespaceYAML, cm, deploymentYAML)
	if err := k.ApplyRelease("demo", in); err != nil {
		t.Fatal(err)
	}
	for p, want := range map[string]bool{
		"/api/v1/namespaces/demo":                       true,
		"/api/v1/namespaces/demo/configmaps/bare":       true,
		"/apis/apps/v1/namespaces/demo/deployments/web": false,
	} {
		obj, ok := s.objs[p]
		if !ok {
			t.Fatalf("%s not applied: %v", p, s.applies)
		}
		got, _, _ := unstructured.NestedString(obj, METADATA, "annotations", managedAnnotation)
		if (got == fieldManager) != want {
			t.Errorf("%s: %s = %q, want marked %v", p, managedAnnotation, got, want)
		}
	}
	for _, o := range in {
		if _, ok := o.GetAnnotations()[managedAnnotation]; ok {
			t.Errorf("the %s passed in was marked", o.GetKind())
		}
	}
}

func TestBare(t *testing.T) {
	for doc, want := range map[string]bool{
		namespaceYAML: true,
		"apiVersion: v1\nkind: ServiceAccount\nmetadata: {name: a, namespace: b}\n":                        true,
		"apiVersion: v1\nkind: ServiceAccount\nmetadata: {name: a, labels: {x: y}}\n":                      false,
		"apiVersion: v1\nkind: ServiceAccount\nmetadata: {name: a}\nautomountServiceAccountToken: false\n": false,
		deploymentYAML: false,
	} {
		if got := bare(objs(t, doc)[0]); got != want {
			t.Errorf("bare(%q) = %v, want %v", doc, got, want)
		}
	}
}
