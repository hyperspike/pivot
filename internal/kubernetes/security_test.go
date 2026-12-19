package kubernetes

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"go.uber.org/zap"
	goyaml "gopkg.in/yaml.v2"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/rest"
)

func secret(namespace, name string, data map[string]string) *unstructured.Unstructured {
	enc := map[string]interface{}{}
	for k, v := range data {
		enc[k] = base64.StdEncoding.EncodeToString([]byte(v))
	}
	return &unstructured.Unstructured{Object: map[string]interface{}{
		APIVERSION: "v1",
		KIND:       "Secret",
		METADATA:   map[string]interface{}{NAME: name, NAMESPACE: namespace},
		"data":     enc,
	}}
}

// fakeK8s serves objs from a minimal API server: GETs return the object at
// that path, and POSTs echo the created object back.
func fakeK8s(t *testing.T, namespace string, objs ...*unstructured.Unstructured) *K8s {
	t.Helper()
	byPath := map[string]*unstructured.Unstructured{}
	for _, o := range objs {
		byPath["/api/v1/namespaces/"+o.GetNamespace()+"/secrets/"+o.GetName()] = o
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.Method {
		case http.MethodPost:
			w.WriteHeader(http.StatusCreated)
			b := map[string]interface{}{}
			_ = json.NewDecoder(r.Body).Decode(&b)
			_ = json.NewEncoder(w).Encode(b)
		case http.MethodGet:
			o, ok := byPath[r.URL.Path]
			if !ok {
				w.WriteHeader(http.StatusNotFound)
				_ = json.NewEncoder(w).Encode(map[string]interface{}{
					KIND: "Status", APIVERSION: "v1", "status": "Failure", "reason": "NotFound", "code": 404,
				})
				return
			}
			_ = json.NewEncoder(w).Encode(o.Object)
		}
	}))
	t.Cleanup(srv.Close)
	client, err := dynamic.NewForConfig(&rest.Config{Host: srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	k, err := NewK8s(context.Background(), zap.NewNop().Sugar(), "", namespace, true)
	if err != nil {
		t.Fatal(err)
	}
	k.dryRun = false
	k.client = client
	return k
}

func dryK8s(t *testing.T) *K8s {
	t.Helper()
	k, err := NewK8s(context.Background(), zap.NewNop().Sugar(), "", "", true)
	if err != nil {
		t.Fatal(err)
	}
	if err := k.UseRemote("git.local.net"); err != nil {
		t.Fatal(err)
	}
	return k
}

// fastRetry shortens the retry interval for one test.
func fastRetry(t *testing.T) {
	t.Helper()
	old := retryInterval
	retryInterval = time.Millisecond
	t.Cleanup(func() { retryInterval = old })
}

func TestGetPivotPasswordUsesUserAndNamespace(t *testing.T) {
	k := fakeK8s(t, "pivot",
		secret("pivot", "alice-password", map[string]string{"password": "s3cret"}),
		secret("default", "pivot-password", map[string]string{"password": "wrong"}),
	)
	got, err := k.GetPivotPassword("alice")
	if err != nil {
		t.Fatal(err)
	}
	if got != "s3cret" {
		t.Errorf("got %q, want s3cret", got)
	}
}

func TestCreateCAReturnsIssuedCert(t *testing.T) {
	fastRetry(t)
	k := fakeK8s(t, "pivot", secret(CertManagerNamespace, CAName, map[string]string{"ca.crt": "PEM"}))
	ca, err := k.CreateCA()
	if err != nil {
		t.Fatal(err)
	}
	if string(ca) != "PEM" {
		t.Errorf("got %q, want PEM", ca)
	}
	if _, ok := k.clusterKinds[schema.GroupKind{Group: "cert-manager.io", Kind: kindClusterIssuer}]; !ok {
		t.Error("ClusterIssuer not allowed in the AppProject")
	}
}

func TestDefaultsAwayFromDefaultNamespace(t *testing.T) {
	k := dryK8s(t)
	if k.Namespace() != DefaultNamespace || DefaultNamespace == DEFAULT {
		t.Fatalf("namespace = %q", k.Namespace())
	}
	if k.RepoURL() != "https://git.local.net/infra/infra" {
		t.Errorf("RepoURL = %q", k.RepoURL())
	}
}

func TestCreateGiteaRejectsReservedUser(t *testing.T) {
	if err := dryK8s(t).CreateGitea(Gitea, ArgoReader, "p", "r", "git.local.net", false); err == nil {
		t.Error("expected an error for the reserved ArgoCD user")
	}
}

func TestCreateGiteaUsesCAAndReadOnlyReader(t *testing.T) {
	k := dryK8s(t)
	if err := k.CreateGitea(Gitea, "pivot", "p", "r", "git.local.net", false); err != nil {
		t.Fatal(err)
	}
	for _, obj := range k.list[GITEA] {
		if obj.GetNamespace() != DefaultNamespace {
			t.Errorf("%s/%s in namespace %q", obj.GetKind(), obj.GetName(), obj.GetNamespace())
		}
		if obj.GetKind() == "Secret" {
			t.Errorf("secret %s would be committed to the repo", obj.GetName())
		}
	}
	gitea := k.list[GITEA][0]
	if issuer, _, _ := unstructured.NestedString(gitea.Object, SPEC, "certIssuer"); issuer != CAName {
		t.Errorf("certIssuer = %q", issuer)
	}
	// The Ingress serves domain with a pivot CA certificate, which Argo CD
	// trusts for SSO and the registry's token endpoint.
	if issuer, _, _ := unstructured.NestedString(gitea.Object, SPEC, "ingress", "certificate", "issuer"); issuer != CAName {
		t.Errorf("ingress.certificate.issuer = %q, want %q", issuer, CAName)
	}
	if kind, _, _ := unstructured.NestedString(gitea.Object, SPEC, "ingress", "certificate", "issuerKind"); kind != kindClusterIssuer {
		t.Errorf("ingress.certificate.issuerKind = %q, want %q", kind, kindClusterIssuer)
	}
	if provider, _, _ := unstructured.NestedString(gitea.Object, SPEC, "postgres", "provider"); provider != PostgresProvider {
		t.Errorf("postgres.provider = %q, want %q", provider, PostgresProvider)
	}
	var org *unstructured.Unstructured
	for _, o := range k.list[GITEA] {
		if o.GetKind() == "Org" {
			org = o
		}
	}
	if org == nil {
		t.Fatal("no Org created")
	}
	y, err := goyaml.Marshal(org.Object)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(y), "name: readers") || !strings.Contains(string(y), "permission: read") {
		t.Errorf("org has no read-only readers team:\n%s", y)
	}
	if org.GetName() != ChartsOwner {
		t.Errorf("the org is %q, and charts go to %q", org.GetName(), ChartsOwner)
	}
	// Not NestedSlice, which wants []interface{}.
	spec, _ := org.Object[SPEC].(map[string]interface{})
	teams, ok := spec["teams"].([]map[string]interface{})
	if !ok {
		t.Fatalf("the org's teams are a %T", spec["teams"])
	}
	found := false
	for _, team := range teams {
		if team[NAME] != ReadersTeam {
			continue
		}
		found = true
		units, _ := team["unitsMap"].(map[string]interface{})
		if units["repo.packages"] != "read" {
			t.Errorf("Argo CD's reader can't read the charts: unitsMap %v", units)
		}
	}
	if !found {
		t.Errorf("the org has no %s team", ReadersTeam)
	}
}

// checkSyncPolicy checks that obj, an Application or an ApplicationSet's
// template, syncs server-side with self-heal and without prune.
func checkSyncPolicy(t *testing.T, obj *unstructured.Unstructured) {
	t.Helper()
	// An ApplicationSet's own syncPolicy is about the Applications it
	// makes, not how they sync: that's in its template.
	path := []string{SPEC, "syncPolicy"}
	if obj.GetKind() == "ApplicationSet" {
		path = []string{SPEC, "template", SPEC, "syncPolicy"}
	}
	policy, _, _ := unstructured.NestedMap(obj.Object, path...)
	opts, _, _ := unstructured.NestedStringSlice(policy, "syncOptions")
	if len(opts) != 1 || opts[0] != "ServerSideApply=true" {
		t.Errorf("%s/%s syncOptions = %v, want [ServerSideApply=true]", obj.GetKind(), obj.GetName(), opts)
	}
	automated, _, _ := unstructured.NestedMap(policy, "automated")
	if heal, _ := automated["selfHeal"].(bool); !heal {
		t.Errorf("%s/%s automated = %v, want selfHeal", obj.GetKind(), obj.GetName(), automated)
	}
	if prune, _ := automated["prune"].(bool); prune {
		t.Errorf("%s/%s automated = %v, want no prune", obj.GetKind(), obj.GetName(), automated)
	}
}

func TestCreateArgoInitScopesProject(t *testing.T) {
	k := dryK8s(t)
	k.record(&unstructured.Unstructured{Object: map[string]interface{}{
		APIVERSION: "apiextensions.k8s.io/v1", KIND: kindCRD,
		METADATA: map[string]interface{}{NAME: "x"},
	}})
	k.record(&unstructured.Unstructured{Object: map[string]interface{}{
		APIVERSION: "v1", KIND: "ConfigMap",
		METADATA: map[string]interface{}{NAME: "x", NAMESPACE: "cert-manager"},
	}})
	charts := []ChartApp{{Name: "cloudnative-pg", Namespace: "cnpg-system", Chart: "cloudnative-pg",
		Digest: "sha256:" + strings.Repeat("ab", 32)}}
	if err := k.CreateArgoInit("r", []string{"AAAABBBBCCCCDDDD"}, charts); err != nil {
		t.Fatal(err)
	}
	project := k.list[ARGOCD][0]
	if project.GetKind() != "AppProject" || project.GetName() != Project {
		t.Fatalf("first object is %s/%s", project.GetKind(), project.GetName())
	}
	repos, _, _ := unstructured.NestedStringSlice(project.Object, SPEC, "sourceRepos")
	if want := []string{k.RepoURL(), "oci://gitea.pivot.svc/infra/cloudnative-pg"}; !reflect.DeepEqual(repos, want) {
		t.Errorf("sourceRepos = %v, want %v", repos, want)
	}
	dests, _, _ := unstructured.NestedSlice(project.Object, SPEC, "destinations")
	namespaces := make([]string, 0, len(dests))
	for _, d := range dests {
		namespaces = append(namespaces, d.(map[string]interface{})[NAMESPACE].(string))
	}
	if strings.Join(namespaces, ",") != "argocd,cert-manager,pivot" {
		t.Errorf("destinations = %v", namespaces)
	}
	wl, _, _ := unstructured.NestedSlice(project.Object, SPEC, "clusterResourceWhitelist")
	if len(wl) != 1 || wl[0].(map[string]interface{})[KIND] != kindCRD {
		t.Errorf("clusterResourceWhitelist = %v", wl)
	}
	for _, obj := range k.list[ARGOCD][1:] {
		y, _ := goyaml.Marshal(obj.Object)
		if strings.Contains(string(y), "project: default") || !strings.Contains(string(y), "project: pivot") {
			t.Errorf("%s does not use the pivot project:\n%s", obj.GetKind(), y)
		}
	}
	for _, obj := range k.list[ARGOCD][1:] {
		checkSyncPolicy(t, obj)
		// The init ApplicationSet generates the init Application: committed
		// too, the two fight over its annotations and it's never Synced.
		if obj.GetKind() == "Application" {
			t.Errorf("init/init.yaml has the Application %s; the init ApplicationSet makes it", obj.GetName())
		}
	}
	dirs, _ := goyaml.Marshal(k.list[ARGOCD][1].Object)
	if !strings.Contains(string(dirs), "path: gitea") || strings.Contains(string(dirs), "path: cloudnative-pg") {
		t.Errorf("the init ApplicationSet should sync only the plain directories:\n%s", dirs)
	}

	// The charts ApplicationSet: the chart by digest from the Forge, its
	// values from the infra repo.
	appset := k.list[ARGOCD][2]
	if appset.GetName() != ChartsAppSet {
		t.Fatalf("fourth object is %s", appset.GetName())
	}
	elements, _, _ := unstructured.NestedSlice(appset.Object, SPEC, "generators")
	want := map[string]interface{}{PATH: "cloudnative-pg", NAMESPACE: "cnpg-system",
		"chartURL": "oci://gitea.pivot.svc/infra/cloudnative-pg", "digest": charts[0].Digest}
	got := elements[0].(map[string]interface{})["list"].(map[string]interface{})["elements"].([]interface{})
	if len(got) != 1 || !reflect.DeepEqual(got[0], want) {
		t.Errorf("elements = %v, want [%v]", got, want)
	}
	sources, _, _ := unstructured.NestedSlice(appset.Object, SPEC, "template", SPEC, "sources")
	if len(sources) != 2 {
		t.Fatalf("sources = %v", sources)
	}
	chartSrc, values := sources[0].(map[string]interface{}), sources[1].(map[string]interface{})
	if chartSrc["repoURL"] != "{{.chartURL}}" || chartSrc["targetRevision"] != "{{.digest}}" || chartSrc[PATH] != "." {
		t.Errorf("chart source = %v", chartSrc)
	}
	files, _, _ := unstructured.NestedStringSlice(chartSrc, "helm", "valueFiles")
	if len(files) != 1 || files[0] != "$values/{{.path}}/values.yaml" {
		t.Errorf("valueFiles = %v", files)
	}
	if values["ref"] != "values" || values["repoURL"] != k.RepoURL() || values[PATH] != pathTemplate {
		t.Errorf("values source = %v", values)
	}
}

// Removing an element of pivot's ApplicationSets deletes its Application,
// but not what it synced: the ApplicationSet controller only leaves off
// resources-finalizer with preserveResourcesOnDeletion.
func TestApplicationSetsPreserveResources(t *testing.T) {
	for _, appset := range []*unstructured.Unstructured{
		applicationSet(INIT, nil, map[string]interface{}{}),
	} {
		v, found, err := unstructured.NestedBool(appset.Object, SPEC, "syncPolicy", "preserveResourcesOnDeletion")
		if err != nil || !found || !v {
			t.Errorf("ApplicationSet %s: preserveResourcesOnDeletion = %v (found %v, %v)", appset.GetName(), v, found, err)
		}
	}
}

// Argo CD pulls the infra repo from the forge's public host, the one its
// webhook reports, so a push refreshes the Applications (#230); charts stay
// in-cluster.
func TestRepoURLIsPublic(t *testing.T) {
	k := dryK8s(t)
	if got, want := k.RepoURL(), "https://git.local.net/infra/infra"; got != want {
		t.Errorf("RepoURL = %q, want %q", got, want)
	}
	if got, want := k.ChartURL("argo-cd"), "oci://gitea.pivot.svc/infra/argo-cd"; got != want {
		t.Errorf("ChartURL = %q, want %q", got, want)
	}
	for _, ok := range []string{"git.example.com", "git.example.com:8443"} {
		if err := k.UseRemote(ok); err != nil {
			t.Errorf("UseRemote(%q): %v", ok, err)
		}
	}
	for _, bad := range []string{"", "https://git.example.com", "git.example.com/x", "Git.Example.com"} {
		if err := k.UseRemote(bad); err == nil {
			t.Errorf("UseRemote(%q): want an error", bad)
		}
	}
	k, err := NewK8s(context.Background(), zap.NewNop().Sugar(), "", "", true)
	if err != nil {
		t.Fatal(err)
	}
	if err := k.CreateArgoInit("r", []string{"AAAABBBBCCCCDDDD"}, nil); err == nil {
		t.Error("CreateArgoInit with no --remote: want an error")
	}
}
