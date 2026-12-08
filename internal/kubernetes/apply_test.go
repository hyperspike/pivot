package kubernetes

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"go.uber.org/zap"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/rest"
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
	objs         map[string]map[string]interface{}
	gets         map[string]int
	notReadyGets int
	crdApplied   bool
}

var discovery = map[string]string{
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
}

// widgets is served only once the Widget CRD has been applied.
const widgets = `{"kind":"APIResourceList","groupVersion":"example.com/v1","resources":[
	{"name":"widgets","namespaced":true,"kind":"Widget"}]}`

func (s *apiServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	if body, ok := discovery[r.URL.Path]; ok && r.Method == http.MethodGet {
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
		if obj[KIND] == "CustomResourceDefinition" {
			s.crdApplied = true
		}
		s.applies = append(s.applies, r.URL.Path)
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
	case "CustomResourceDefinition":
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

func writeKustomization(t *testing.T, files map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	names := make([]string, 0, len(files))
	for name, body := range files {
		names = append(names, name)
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
	}
	k := "resources:\n- " + strings.Join(names, "\n- ") + "\n"
	if err := os.WriteFile(filepath.Join(dir, "kustomization.yaml"), []byte(k), 0600); err != nil {
		t.Fatal(err)
	}
	return dir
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

func TestApplyKustomize(t *testing.T) {
	k, s := applyK8s(t, 2)
	dir := writeKustomization(t, map[string]string{
		"a-widget.yaml":  widgetYAML,
		"b-ingress.yaml": ingressYAML,
		"c-deploy.yaml":  deploymentYAML,
		"d-crd.yaml":     crdYAML,
		"e-ns.yaml":      namespaceYAML,
	})
	if err := k.ApplyKustomize(dir); err != nil {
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
	)
	for _, p := range []string{ns, crd, widget, ing, deploy} {
		if _, ok := pos[p]; !ok {
			t.Errorf("%s was not applied; applied %v", p, s.applies)
		}
	}
	if pos[ns] > pos[widget] || pos[crd] > pos[widget] {
		t.Errorf("namespace and CRD should be applied before the widget: %v", s.applies)
	}
	// The CRD and Deployment were read until ready.
	for _, p := range []string{crd, deploy} {
		if s.gets[p] != 3 {
			t.Errorf("%s read %d times, want 3", p, s.gets[p])
		}
	}
}

func TestApplyNamespacedWithoutNamespace(t *testing.T) {
	k, _ := applyK8s(t, 0)
	dir := writeKustomization(t, map[string]string{
		"cm.yaml": "apiVersion: v1\nkind: ConfigMap\nmetadata: {name: c}\n",
	})
	err := k.ApplyKustomize(dir)
	if err == nil || !strings.Contains(err.Error(), "no namespace") {
		t.Errorf("want a missing namespace error, got %v", err)
	}
}

func TestApplyUnknownKind(t *testing.T) {
	old := retryAttempts
	retryAttempts = 3
	t.Cleanup(func() { retryAttempts = old })
	k, s := applyK8s(t, 0)
	dir := writeKustomization(t, map[string]string{"w.yaml": widgetYAML})
	if err := k.ApplyKustomize(dir); err == nil {
		t.Error("want an error for a kind the server doesn't serve")
	}
	if len(s.applies) != 0 {
		t.Errorf("applied %v", s.applies)
	}
}

func TestApplyKustomizeDryRun(t *testing.T) {
	k := dryK8s(t)
	dir := writeKustomization(t, map[string]string{"ns.yaml": namespaceYAML, "ing.yaml": ingressYAML})
	if err := k.ApplyKustomize(dir); err != nil {
		t.Fatal(err)
	}
	if _, ok := k.namespaces["demo"]; !ok {
		t.Error("dry run should still record the demo namespace")
	}
}

func TestPartition(t *testing.T) {
	obj := func(apiVersion, kind string) *unstructured.Unstructured {
		return &unstructured.Unstructured{Object: map[string]interface{}{APIVERSION: apiVersion, KIND: kind}}
	}
	first, rest := partition([]*unstructured.Unstructured{
		obj("v1", "ConfigMap"),
		obj("apiextensions.k8s.io/v1", "CustomResourceDefinition"),
		obj("example.com/v1", "Namespace"), // not core: stays in rest
		obj("v1", "Namespace"),
		obj("apps/v1", "Deployment"),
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
}
