package kubernetes

import (
	"context"
	"encoding/base64"
	"fmt"
	"reflect"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	k8stesting "k8s.io/client-go/testing"
)

// checkK8s is a K8s whose client is a fake that holds objs.
func checkK8s(t *testing.T, objs ...runtime.Object) (*K8s, *dynamicfake.FakeDynamicClient) {
	t.Helper()
	listKinds := map[schema.GroupVersionResource]string{
		storageClassesGVR: "StorageClassList",
		ingressClassesGVR: "IngressClassList",
		applicationsGVR:   "ApplicationList",
		forgesGVR:         "ForgeList",
		podsGVR:           "PodList",
	}
	client := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), listKinds, objs...)
	k := dryK8s(t)
	k.dryRun = false
	k.client = client
	k.exec = keyringHas(testPivotKeyID, testForgeKeyID)
	return k, client
}

// The keys healthy's argocd-gpg-keys-cm trusts.
const (
	testPivotKeyID = "120794A6C80F7712"
	testForgeKeyID = "84BA32F0C14213CD"
)

// keyringHas is an exec that answers gpg --list-keys --with-colons with
// keys, as primary keys, each with a subkey.
func keyringHas(keys ...string) execFunc {
	return func(_, _, container string, command []string) (string, error) {
		if container != repoServerContainer || command[0] != "gpg" {
			return "", fmt.Errorf("unexpected exec %s %v", container, command)
		}
		var out strings.Builder
		for i, id := range keys {
			fmt.Fprintf(&out, "pub:u:3072:1:%s:1797968804:::u:::scESC::::::23::0:\n", id)
			fmt.Fprintf(&out, "fpr:::::::::0000000000000000000000%s:\n", id)
			fmt.Fprintf(&out, "uid:u::::1797968804::%d::key %d::::::::::0:\n", i, i)
			fmt.Fprintf(&out, "sub:u:3072:1:%016X:1797968804::::::e::::::23:\n", i+1)
		}
		return out.String(), nil
	}
}

// repoServerPod is a repo server pod in phase.
func repoServerPod(name, phase string) *unstructured.Unstructured {
	pod := obj("v1", "Pod", ARGOCD, name, map[string]interface{}{STATUS: map[string]interface{}{"phase": phase}})
	pod.SetLabels(map[string]string{"app.kubernetes.io/name": "argocd-repo-server"})
	return pod
}

func obj(apiVersion, kind, namespace, name string, fields map[string]interface{}) *unstructured.Unstructured {
	o := map[string]interface{}{
		APIVERSION: apiVersion,
		KIND:       kind,
		METADATA:   map[string]interface{}{NAME: name},
	}
	if namespace != "" {
		o[METADATA].(map[string]interface{})[NAMESPACE] = namespace
	}
	for k, v := range fields {
		o[k] = v
	}
	return &unstructured.Unstructured{Object: o}
}

func withAnnotations(u *unstructured.Unstructured, a map[string]string) *unstructured.Unstructured {
	u.SetAnnotations(a)
	return u
}

func conditions(conds ...map[string]interface{}) map[string]interface{} {
	list := make([]interface{}, 0, len(conds))
	for _, c := range conds {
		list = append(list, c)
	}
	return map[string]interface{}{"conditions": list}
}

func cond(typ, status, msg string) map[string]interface{} {
	return map[string]interface{}{"type": typ, STATUS: status, "message": msg}
}

func TestCheckAdmin(t *testing.T) {
	for _, allowed := range []bool{true, false} {
		k, client := checkK8s(t)
		client.PrependReactor("create", "selfsubjectaccessreviews",
			func(action k8stesting.Action) (bool, runtime.Object, error) {
				review := action.(k8stesting.CreateAction).GetObject().(*unstructured.Unstructured)
				attrs, _, _ := unstructured.NestedStringMap(review.Object, SPEC, "resourceAttributes")
				if attrs["verb"] != "*" || attrs["resource"] != "*" || attrs["group"] != "*" {
					t.Errorf("review asks for %v, want everything", attrs)
				}
				out := review.DeepCopy()
				out.Object[STATUS] = map[string]interface{}{"allowed": allowed, reasonField: "no RBAC"}
				return true, out, nil
			})
		c := k.checkAdmin()
		if want := map[bool]Outcome{true: Pass, false: Fail}[allowed]; c.Outcome != want {
			t.Errorf("allowed=%v: %s, want %s (%s)", allowed, c.Outcome, want, c.Detail)
		}
		if !allowed && !strings.Contains(c.Detail, "no RBAC") {
			t.Errorf("detail %q doesn't give the reason", c.Detail)
		}
	}
}

func TestCheckStorageClass(t *testing.T) {
	sc := func(name string, isDefault bool) runtime.Object {
		u := obj("storage.k8s.io/v1", "StorageClass", "", name, nil)
		if isDefault {
			u.SetAnnotations(map[string]string{"storageclass.kubernetes.io/is-default-class": "true"})
		}
		return u
	}
	for _, tc := range []struct {
		name    string
		classes []runtime.Object
		want    Outcome
	}{
		{"none", nil, Fail},
		{"no default", []runtime.Object{sc("slow", false)}, Fail},
		{"one default", []runtime.Object{sc("slow", false), sc("standard", true)}, Pass},
		{"two defaults", []runtime.Object{sc("a", true), sc("b", true)}, Warn},
		{"beta annotation", []runtime.Object{withAnnotations(obj("storage.k8s.io/v1", "StorageClass", "", "old", nil),
			map[string]string{"storageclass.beta.kubernetes.io/is-default-class": "true"})}, Pass},
	} {
		t.Run(tc.name, func(t *testing.T) {
			k, _ := checkK8s(t, tc.classes...)
			if c := k.checkStorageClass(); c.Outcome != tc.want {
				t.Errorf("%s, want %s (%s)", c.Outcome, tc.want, c.Detail)
			}
		})
	}
}

func TestCheckIngressClass(t *testing.T) {
	k, _ := checkK8s(t)
	if c := k.checkIngressClass(); c.Outcome != Fail {
		t.Errorf("no IngressClass: %s, want fail", c.Outcome)
	}
	k, _ = checkK8s(t, withAnnotations(obj("networking.k8s.io/v1", "IngressClass", "", "nginx", nil),
		map[string]string{"ingressclass.kubernetes.io/is-default-class": "true"}))
	if c := k.checkIngressClass(); c.Outcome != Pass || c.Detail != "nginx (default)" {
		t.Errorf("got %s %q, want pass \"nginx (default)\"", c.Outcome, c.Detail)
	}
}

func TestCheckNoNamespace(t *testing.T) {
	k, _ := checkK8s(t, obj("v1", "Namespace", "", "argocd", nil))
	if c := k.checkNoNamespace("argocd"); c.Outcome != Warn {
		t.Errorf("existing namespace: %s, want warn", c.Outcome)
	}
	if c := k.checkNoNamespace("pivot"); c.Outcome != Pass {
		t.Errorf("missing namespace: %s, want pass", c.Outcome)
	}
}

// healthy are the objects of a healthy bootstrap in namespace pivot.
func healthy() []runtime.Object {
	ready := conditions(cond("Ready", "True", ""))
	app := func(name string) runtime.Object {
		return obj("argoproj.io/v1alpha1", "Application", ARGOCD, name, map[string]interface{}{
			SPEC: map[string]interface{}{"project": Project},
			STATUS: map[string]interface{}{
				"sync":   map[string]interface{}{STATUS: "Synced"},
				"health": map[string]interface{}{STATUS: "Healthy"},
			},
		})
	}
	return []runtime.Object{
		obj("cert-manager.io/v1", "Certificate", CertManagerNamespace, CAName, map[string]interface{}{STATUS: ready}),
		obj("cert-manager.io/v1", kindClusterIssuer, "", CAName, map[string]interface{}{STATUS: ready}),
		obj(forgeAPIVersion, "Forge", "pivot", GITEA, map[string]interface{}{
			STATUS: conditions(cond("Ready", "True", ""), cond("SigningReady", "True", "")),
		}),
		obj(forgeAPIVersion, "OAuthApp", ARGOCD, ARGOCD, map[string]interface{}{STATUS: ready}),
		obj(forgeAPIVersion, "OAuthApp", ARGOCD, ARGOCD+"-cli", map[string]interface{}{STATUS: ready}),
		obj("argoproj.io/v1alpha1", "AppProject", ARGOCD, Project, nil),
		obj("argoproj.io/v1alpha1", "ApplicationSet", ARGOCD, INIT, nil),
		obj("argoproj.io/v1alpha1", "ApplicationSet", ARGOCD, ChartsAppSet, nil),
		app(INIT), app(GITEA), app("argocd"),
		obj("v1", "ConfigMap", ARGOCD, argoGPGKeysCM, map[string]interface{}{"data": map[string]interface{}{
			testPivotKeyID: "pivot's", testForgeKeyID: "the forge's",
		}}),
		repoServerPod("argocd-repo-server-0", "Running"),
		// Not pivot's, so not checked.
		obj("argoproj.io/v1alpha1", "Application", ARGOCD, "other", map[string]interface{}{
			SPEC: map[string]interface{}{"project": "default"},
		}),
	}
}

func outcomes(checks []Check) map[string]Check {
	out := map[string]Check{}
	for _, c := range checks {
		out[c.Name] = c
	}
	return out
}

func TestHealthAllGood(t *testing.T) {
	k, _ := checkK8s(t, healthy()...)
	checks := k.Health()
	for _, c := range checks {
		if c.Outcome != Pass {
			t.Errorf("%s: %s (%s)", c.Name, c.Outcome, c.Detail)
		}
	}
	byName := outcomes(checks)
	for _, name := range []string{"Application init", "Application gitea", "Application argocd", "Forge pivot/gitea"} {
		if _, ok := byName[name]; !ok {
			t.Errorf("no check %q in %v", name, checks)
		}
	}
	if _, ok := byName["Application other"]; ok {
		t.Error("checked an Application outside the pivot AppProject")
	}
}

func TestHealthFindsProblems(t *testing.T) {
	objs := healthy()
	objs = append(objs[:0:0], objs...)
	for i, o := range objs {
		u := o.(*unstructured.Unstructured)
		switch {
		case u.GetKind() == "Forge":
			u = u.DeepCopy()
			u.Object[STATUS] = conditions(cond("Ready", "True", ""), cond("SigningReady", "False", "no key"))
		case u.GetKind() == "Certificate":
			u = u.DeepCopy()
			u.Object[STATUS] = conditions(cond("Ready", "False", "issuing"))
		case u.GetKind() == "Application" && u.GetName() == "argocd":
			u = u.DeepCopy()
			u.Object[STATUS] = map[string]interface{}{
				"sync":       map[string]interface{}{STATUS: "OutOfSync"},
				"health":     map[string]interface{}{STATUS: "Healthy"},
				"conditions": []interface{}{cond("ComparisonError", "", "signature not trusted")},
			}
		case u.GetKind() == "ApplicationSet" && u.GetName() == ChartsAppSet:
			u = obj("v1", "ConfigMap", "nowhere", "placeholder", nil)
		}
		objs[i] = u
	}
	k, _ := checkK8s(t, objs...)
	byName := outcomes(k.Health())
	for name, want := range map[string]struct {
		outcome Outcome
		detail  string
	}{
		"Forge pivot/gitea":       {Fail, "no key"},
		"pivot CA certificate":    {Fail, "issuing"},
		"Application argocd":      {Fail, "signature not trusted"},
		"ApplicationSet charts":   {Warn, "#164"},
		"Application init":        {Pass, ""},
		"OAuthApp argocd-cli":     {Pass, ""},
		"AppProject " + Project:   {Pass, ""},
		"pivot CA issuer":         {Pass, ""},
		"ApplicationSet " + INIT:  {Pass, ""},
		"OAuthApp " + ARGOCD:      {Pass, ""},
		"Application " + GITEA:    {Pass, ""},
		"Application nonexistent": {"", ""},
	} {
		c, ok := byName[name]
		if want.outcome == "" {
			if ok {
				t.Errorf("unexpected check %s", name)
			}
			continue
		}
		if !ok {
			t.Errorf("no check %s", name)
			continue
		}
		if c.Outcome != want.outcome || !strings.Contains(c.Detail, want.detail) {
			t.Errorf("%s: %s %q, want %s containing %q", name, c.Outcome, c.Detail, want.outcome, want.detail)
		}
	}
}

// A cluster pivot run bootstrapped with Forgejo: the Forge and its
// Application are forgejo, and the Forge has ForgeLabel.
func TestHealthForgejo(t *testing.T) {
	objs := healthy()
	objs = append(objs[:0:0], objs...)
	for i, o := range objs {
		u := o.(*unstructured.Unstructured)
		if u.GetKind() == "Forge" || u.GetKind() == "Application" && u.GetName() == GITEA {
			u = u.DeepCopy()
			u.SetName(Forgejo.Name())
			if u.GetKind() == "Forge" {
				u.SetLabels(map[string]string{ForgeLabel: forgeLabelValue})
			}
		}
		objs[i] = u
	}
	k, _ := checkK8s(t, objs...)
	checks := k.Health()
	for _, c := range checks {
		if c.Outcome != Pass {
			t.Errorf("%s: %s (%s)", c.Name, c.Outcome, c.Detail)
		}
	}
	byName := outcomes(checks)
	for _, name := range []string{"Forge pivot/forgejo", "Application forgejo"} {
		if _, ok := byName[name]; !ok {
			t.Errorf("no check %q in %v", name, checks)
		}
	}
}

func TestHealthNothingThere(t *testing.T) {
	k, _ := checkK8s(t)
	checks := k.Health()
	for _, c := range checks {
		if c.Outcome == Pass {
			t.Errorf("%s passed on an empty cluster", c.Name)
		}
	}
	if c := outcomes(checks)["Applications"]; c.Outcome != Fail {
		t.Errorf("no Applications: %s, want fail", c.Outcome)
	}
}

func TestApplicationProgressing(t *testing.T) {
	app := obj("argoproj.io/v1alpha1", "Application", ARGOCD, "x", map[string]interface{}{
		STATUS: map[string]interface{}{
			"sync":   map[string]interface{}{STATUS: "Synced"},
			"health": map[string]interface{}{STATUS: "Progressing", "message": "waiting for rollout"},
		},
	})
	if c := application(app); c.Outcome != Warn || !strings.Contains(c.Detail, "waiting for rollout") {
		t.Errorf("progressing: %s %q, want warn with the health message", c.Outcome, c.Detail)
	}
	app.Object[STATUS].(map[string]interface{})["sync"] = map[string]interface{}{STATUS: "OutOfSync"}
	app.Object[STATUS].(map[string]interface{})["health"] = map[string]interface{}{STATUS: "Healthy"}
	if c := application(app); c.Outcome != Warn {
		t.Errorf("out of sync but healthy: %s %q, want warn", c.Outcome, c.Detail)
	}
	status := app.Object[STATUS].(map[string]interface{})
	status["conditions"] = []interface{}{cond("SharedResourceWarning", "", "shared with another app")}
	if c := application(app); c.Outcome != Warn || !strings.Contains(c.Detail, "shared with another app") {
		t.Errorf("settling with a warning condition: %s %q, want warn", c.Outcome, c.Detail)
	}
	status["conditions"] = []interface{}{cond("ComparisonError", "", "can't compare")}
	if c := application(app); c.Outcome != Fail {
		t.Errorf("settling with an error condition: %s %q, want fail", c.Outcome, c.Detail)
	}
	delete(status, "conditions")
	app.Object[STATUS].(map[string]interface{})["operationState"] = map[string]interface{}{
		"phase": "Failed", "message": "one or more objects failed to apply",
	}
	if c := application(app); c.Outcome != Fail {
		t.Errorf("out of sync after a failed sync: %s %q, want fail", c.Outcome, c.Detail)
	}
	app.Object[STATUS].(map[string]interface{})["health"] = map[string]interface{}{STATUS: "Degraded"}
	if c := application(app); c.Outcome != Fail || !strings.Contains(c.Detail, "last sync Failed") {
		t.Errorf("failed sync: %s %q, want fail naming the sync", c.Outcome, c.Detail)
	}
}

// The apps AppProject gets its own copy of the infra repo's credentials,
// scoped to it, and the pivot one's are left as they were.
func TestCreateRepoSecretFor(t *testing.T) {
	b64 := func(s string) string { return base64.StdEncoding.EncodeToString([]byte(s)) }
	src := obj("v1", "Secret", ARGOCD, infraRepoSecret, map[string]interface{}{DATA: map[string]interface{}{
		"url": b64("https://git.example.com/infra/infra"), "password": b64("reader-pass"),
		"username": b64(ArgoReader), "project": b64(Project), TYPE: b64("git"),
	}})
	k, client := checkK8s(t, src)
	if err := k.CreateRepoSecretFor("apps"); err != nil {
		t.Fatal(err)
	}
	got, err := client.Resource(secretsGVR).Namespace(ARGOCD).Get(context.Background(), "infra-repo-apps", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	data, _, _ := unstructured.NestedStringMap(got.Object, "stringData")
	want := map[string]string{NAME: "infra-repo-apps", "url": "https://git.example.com/infra/infra",
		"password": "reader-pass", "username": ArgoReader, "project": "apps", TYPE: "git"}
	if !reflect.DeepEqual(data, want) {
		t.Errorf("stringData = %v, want %v", data, want)
	}
	if l := got.GetLabels()["argocd.argoproj.io/secret-type"]; l != "repository" {
		t.Errorf("secret-type = %q", l)
	}
	// Again: it's there, and left alone.
	if err := k.CreateRepoSecretFor("apps"); err != nil {
		t.Error(err)
	}
}
