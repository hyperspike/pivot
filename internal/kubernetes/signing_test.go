package kubernetes

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	goyaml "gopkg.in/yaml.v2"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/rest"
)

var testKeys = []GPGKey{
	{ID: "BBBB000000000002", Public: []byte("-----BEGIN PGP PUBLIC KEY BLOCK-----\nforge\n")},
	{ID: "AAAA000000000001", Public: []byte("-----BEGIN PGP PUBLIC KEY BLOCK-----\npivot\n")},
}

func TestArgoGPGKeysPatch(t *testing.T) {
	p, err := ArgoGPGKeysPatch(testKeys)
	if err != nil {
		t.Fatal(err)
	}
	m := map[string]interface{}{}
	if err := goyaml.Unmarshal(p, &m); err != nil {
		t.Fatal(err)
	}
	md := m[METADATA].(map[interface{}]interface{})
	if m[KIND] != "ConfigMap" || md[NAME] != "argocd-gpg-keys-cm" || md[NAMESPACE] != nil {
		t.Errorf("patch targets the wrong object:\n%s", p)
	}
	data := m["data"].(map[interface{}]interface{})
	if len(data) != 2 {
		t.Errorf("data has %d keys, want 2:\n%s", len(data), p)
	}
	for _, k := range testKeys {
		if data[k.ID] != string(k.Public) {
			t.Errorf("data[%s] = %q, want %q", k.ID, data[k.ID], k.Public)
		}
	}

	// A key ID of only digits must stay a string, not become a number.
	p, err = ArgoGPGKeysPatch([]GPGKey{{ID: "1234567890123456", Public: []byte("k")}})
	if err != nil {
		t.Fatal(err)
	}
	m = map[string]interface{}{}
	if err := goyaml.Unmarshal(p, &m); err != nil {
		t.Fatal(err)
	}
	if v := m["data"].(map[interface{}]interface{})["1234567890123456"]; v != "k" {
		t.Errorf("numeric key ID didn't round-trip as a string:\n%s", p)
	}
}

func TestTrustGPGKeysPatchesLiveConfigMap(t *testing.T) {
	var method, path, contentType string
	var body map[string]interface{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		method, path, contentType = r.Method, r.URL.Path, r.Header.Get("Content-Type")
		b, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(b, &body)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]interface{}{APIVERSION: "v1", KIND: "ConfigMap",
			METADATA: map[string]interface{}{NAME: argoGPGKeysCM, NAMESPACE: ARGOCD}})
	}))
	defer srv.Close()
	client, err := dynamic.NewForConfig(&rest.Config{Host: srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	k := dryK8s(t)
	k.dryRun = false
	k.client = client
	if err := k.TrustGPGKeys(testKeys); err != nil {
		t.Fatal(err)
	}
	if method != http.MethodPatch || path != "/api/v1/namespaces/argocd/configmaps/argocd-gpg-keys-cm" ||
		contentType != "application/merge-patch+json" {
		t.Errorf("got %s %s (%s), want a merge patch of argocd/argocd-gpg-keys-cm", method, path, contentType)
	}
	want := map[string]interface{}{"data": map[string]interface{}{
		"AAAA000000000001": string(testKeys[1].Public),
		"BBBB000000000002": string(testKeys[0].Public),
	}}
	if !reflect.DeepEqual(body, want) {
		t.Errorf("patch = %v, want %v", body, want)
	}
}

func TestAppProjectSourceIntegrity(t *testing.T) {
	k := dryK8s(t)
	if err := k.CreateArgoInit("r", nil); err == nil {
		t.Error("CreateArgoInit with no signing keys: want an error, not a project that trusts nothing")
	}
	if err := k.CreateArgoInit("r", []string{"BBBB000000000002", "AAAA000000000001"}); err != nil {
		t.Fatal(err)
	}
	project := k.list[ARGOCD][0]
	if _, found, _ := unstructured.NestedSlice(project.Object, SPEC, "signatureKeys"); found {
		t.Error("project sets the deprecated signatureKeys, which can't be combined with sourceIntegrity")
	}
	policies, _, err := unstructured.NestedSlice(project.Object, SPEC, "sourceIntegrity", "git", "policies")
	if err != nil || len(policies) != 1 {
		t.Fatalf("policies = %v, %v; want one", policies, err)
	}
	policy := policies[0].(map[string]interface{})
	repos := policy["repos"].([]interface{})
	if len(repos) != 1 || repos[0].(map[string]interface{})["url"] != k.RepoURL() {
		t.Errorf("policy repos = %v, want %s", repos, k.RepoURL())
	}
	gpg := policy["gpg"].(map[string]interface{})
	// head, not strict: a pull request's commits are unsigned ancestors
	// of the signed merge.
	if gpg["mode"] != "head" {
		t.Errorf("mode = %v, want head", gpg["mode"])
	}
	if !reflect.DeepEqual(gpg["keys"], []interface{}{"AAAA000000000001", "BBBB000000000002"}) {
		t.Errorf("keys = %v", gpg["keys"])
	}
}

func TestForgeSignsMerges(t *testing.T) {
	k := dryK8s(t)
	if err := k.CreateGitea("pivot", "p", "r", "git.local.net", false); err != nil {
		t.Fatal(err)
	}
	forge := k.list[GITEA][0]
	if format, _, _ := unstructured.NestedString(forge.Object, SPEC, "signing", "format"); format != "openpgp" {
		t.Errorf("signing.format = %q, want openpgp (Argo CD verifies GnuPG signatures only)", format)
	}
	config, _, _ := unstructured.NestedSlice(forge.Object, SPEC, "config")
	var settings map[string]interface{}
	for _, c := range config {
		if c.(map[string]interface{})["section"] == "repository.signing" {
			settings = c.(map[string]interface{})["settings"].(map[string]interface{})
		}
	}
	for _, key := range []string{"MERGES", "CRUD_ACTIONS"} {
		if settings[key] != "always" {
			t.Errorf("[repository.signing] %s = %v, want always", key, settings[key])
		}
	}
}

func TestInfraRepoMergeStylesAndProtection(t *testing.T) {
	k := dryK8s(t)
	if err := k.CreateGitea("pivot", "p", "r", "git.local.net", false); err != nil {
		t.Fatal(err)
	}
	committed := k.list[GITEA][len(k.list[GITEA])-1]
	if committed.GetKind() != "Repo" {
		t.Fatalf("last object is a %s", committed.GetKind())
	}
	live := k.infraRepo([]string{"pivot"})

	for name, repo := range map[string]*unstructured.Unstructured{"committed": committed, "live": live} {
		settings, _, _ := unstructured.NestedMap(repo.Object, SPEC, "settings")
		for key, want := range map[string]bool{
			"hasPullRequests":           true,
			"allowMergeCommits":         true,
			"allowSquashMerge":          true,
			"allowRebase":               false,
			"allowRebaseExplicit":       false,
			"allowFastForwardOnlyMerge": false,
		} {
			if settings[key] != want {
				t.Errorf("%s: settings.%s = %v, want %v", name, key, settings[key], want)
			}
		}
		if settings["defaultMergeStyle"] != "merge" {
			t.Errorf("%s: defaultMergeStyle = %v", name, settings["defaultMergeStyle"])
		}
	}

	protection := func(repo *unstructured.Unstructured) map[string]interface{} {
		rules, _, _ := unstructured.NestedSlice(repo.Object, SPEC, "branchProtections")
		if len(rules) != 1 {
			t.Fatalf("branchProtections = %v, want one rule", rules)
		}
		rule := rules[0].(map[string]interface{})
		if rule["rule"] != "main" {
			t.Errorf("rule = %v, want main", rule["rule"])
		}
		return rule
	}
	// What Argo CD syncs takes pushes to main away from everyone.
	if p := protection(committed); p["enablePush"] != false || p["pushAllowlistUsers"] != nil {
		t.Errorf("committed protection = %v, want no pushes", p)
	}
	// What pivot creates lets only its own user push, to bootstrap.
	if p := protection(live); p["enablePush"] != true ||
		!reflect.DeepEqual(p["pushAllowlistUsers"], []interface{}{"pivot"}) {
		t.Errorf("live protection = %v, want only pivot to push", p)
	}
	for name, repo := range map[string]*unstructured.Unstructured{"committed": committed, "live": live} {
		if p := protection(repo); p["blockOnRejectedReviews"] != true {
			t.Errorf("%s: blockOnRejectedReviews = %v, want true", name, p["blockOnRejectedReviews"])
		}
	}
}

// TestCreateNewForgeRefusesExisting checks that pivot doesn't carry on
// with a Forge or Repo an earlier run left, which may lack the signing
// and branch protection this run depends on, while other objects that
// already exist are still left alone.
func TestCreateNewForgeRefusesExisting(t *testing.T) {
	// existing is the Repo the server has; creates counts POSTs. The
	// first POST is stored, but its response is an error.
	var existing map[string]interface{}
	creates := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodGet {
			_ = json.NewEncoder(w).Encode(existing)
			return
		}
		creates++
		if existing == nil {
			_ = json.NewDecoder(r.Body).Decode(&existing)
			w.WriteHeader(http.StatusInternalServerError)
			_ = json.NewEncoder(w).Encode(apiStatus(apierrors.NewInternalError(errors.New("lost")).ErrStatus))
			return
		}
		w.WriteHeader(http.StatusConflict)
		_ = json.NewEncoder(w).Encode(apiStatus(apierrors.NewAlreadyExists(
			schema.GroupResource{Group: "hyperspike.io", Resource: "repoes"}, "infra").ErrStatus))
	}))
	defer srv.Close()
	client, err := dynamic.NewForConfig(&rest.Config{Host: srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	fastRetry(t)
	k := dryK8s(t)
	k.dryRun = false
	k.client = client
	repo := k.infraRepo([]string{"pivot"})

	// A create stored despite its error: the retry finds this run's Repo.
	if err := k.createNewForge("repoes", repo); err != nil {
		t.Fatalf("createNewForge after a lost response = %v, want nil", err)
	}
	if creates != 2 {
		t.Errorf("createNewForge made %d creates, want 2", creates)
	}
	if _, found := repo.GetAnnotations()[runAnnotation]; found {
		t.Error("createNewForge marked the committed Repo with the run ID")
	}

	// A later run finds a Repo it didn't make.
	other := dryK8s(t)
	other.dryRun = false
	other.client = client
	if err := other.createForge("repoes", repo); err != nil {
		t.Errorf("createForge of an existing Repo = %v, want nil", err)
	}
	creates = 0
	err = other.createNewForge("repoes", repo)
	var exists *errExists
	if !errors.As(err, &exists) {
		t.Fatalf("createNewForge of an earlier run's Repo = %v, want errExists", err)
	}
	if creates != 1 {
		t.Errorf("createNewForge tried %d times, want 1: retrying can't help", creates)
	}
	if !strings.Contains(err.Error(), "Repo pivot/infra already exists") {
		t.Errorf("error %q doesn't name the Repo", err)
	}
}

// apiStatus returns s as the API server encodes it.
func apiStatus(s metav1.Status) metav1.Status {
	s.TypeMeta = metav1.TypeMeta{Kind: reflect.TypeOf(s).Name(), APIVersion: "v1"}
	return s
}
