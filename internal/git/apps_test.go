package git

import (
	"errors"
	"reflect"
	"strings"
	"testing"

	sigsyaml "sigs.k8s.io/yaml"
)

// shop is the app the tests add.
const shop = "shop"

// doc returns the document of kind and name in a multi-document file.
func doc(t *testing.T, b []byte, kind, name string) map[string]interface{} {
	t.Helper()
	for _, d := range splitDocs(b) {
		var o map[string]interface{}
		if err := sigsyaml.Unmarshal([]byte(d), &o); err != nil {
			t.Fatalf("%v\n%s", err, d)
		}
		meta, _ := o["metadata"].(map[string]interface{})
		if o["kind"] == kind && meta["name"] == name {
			return o
		}
	}
	t.Fatalf("no %s %s in:\n%s", kind, name, b)
	return nil
}

func get(o interface{}, path ...string) interface{} {
	for _, p := range path {
		m, ok := o.(map[string]interface{})
		if !ok {
			return nil
		}
		o = m[p]
	}
	return o
}

func TestAddApp(t *testing.T) {
	in := readTestdata(t, "init.yaml")
	out, err := AddApp(in, "pivot", "init", App{Name: shop, Namespace: shop})
	if err != nil {
		t.Fatal(err)
	}
	// pivot run's documents stay byte for byte; the apps ones are added.
	if !strings.HasPrefix(string(out), strings.TrimRight(string(in), "\n")+"\n---\n") {
		t.Errorf("the file pivot run wrote changed:\n%s", out)
	}

	project := doc(t, out, "AppProject", "apps")
	pivot := doc(t, in, "AppProject", "pivot")
	if !reflect.DeepEqual(get(project, "spec", "sourceIntegrity"), get(pivot, "spec", "sourceIntegrity")) {
		t.Errorf("sourceIntegrity = %v, want the pivot AppProject's", get(project, "spec", "sourceIntegrity"))
	}
	want := map[string]interface{}{
		"sourceRepos":              []interface{}{"https://gitea.pivot.svc/infra/infra"},
		"destinations":             []interface{}{map[string]interface{}{"namespace": "shop", "server": "https://kubernetes.default.svc"}},
		"clusterResourceWhitelist": []interface{}{map[string]interface{}{"group": "", "kind": "Namespace"}},
	}
	for k, v := range want {
		if got := get(project, "spec", k); !reflect.DeepEqual(got, v) {
			t.Errorf("apps AppProject %s = %v, want %v", k, got, v)
		}
	}

	set := doc(t, out, "ApplicationSet", "apps")
	gens, _ := get(set, "spec", "generators").([]interface{})
	if len(gens) != 1 || !reflect.DeepEqual(get(gens[0], "list", "elements"),
		[]interface{}{map[string]interface{}{"namespace": "shop", "path": "shop"}}) {
		t.Errorf("apps ApplicationSet generators = %v", gens)
	}
	if got := get(set, "spec", "template", "spec", "project"); got != "apps" {
		t.Errorf("apps' Applications are in project %v", got)
	}
	if got := get(set, "spec", "template", "spec", "destination", "namespace"); got != "{{.namespace}}" {
		t.Errorf("apps' Applications deploy to %v", got)
	}
	if got := get(set, "spec", "template", "spec", "source", "path"); got != "{{.path}}" {
		t.Errorf("apps' Applications sync %v", got)
	}

	// A second app goes in the same project and ApplicationSet.
	out2, err := AddApp(out, "pivot", "init", App{Name: "blog", Namespace: "web"})
	if err != nil {
		t.Fatal(err)
	}
	if n := strings.Count(string(out2), "\nkind: AppProject\n"); n != 2 {
		t.Errorf("%d AppProjects, want 2:\n%s", n, out2)
	}
	gens, _ = get(doc(t, out2, "ApplicationSet", "apps"), "spec", "generators").([]interface{})
	if els, _ := get(gens[0], "list", "elements").([]interface{}); len(els) != 2 {
		t.Errorf("elements = %v, want shop and blog", els)
	}
	dests, _ := get(doc(t, out2, "AppProject", "apps"), "spec", "destinations").([]interface{})
	if len(dests) != 2 {
		t.Errorf("destinations = %v, want shop and web", dests)
	}
	// The pivot AppProject is never widened.
	if !reflect.DeepEqual(doc(t, out2, "AppProject", "pivot"), pivot) {
		t.Error("the pivot AppProject changed")
	}
	if err := CheckApp(out2, "pivot", App{Name: shop, Namespace: "other"}); !errors.Is(err, ErrNotApp) {
		t.Errorf("adding shop again: %v, want ErrNotApp", err)
	}
}

func TestCheckApp(t *testing.T) {
	in := readTestdata(t, "init.yaml")
	if err := CheckApp(in, "pivot", App{Name: shop, Namespace: shop}); err != nil {
		t.Error(err)
	}
	for _, app := range []App{
		{Name: "gitea", Namespace: "gitea"},        // an Application already
		{Name: "argocd", Namespace: "argocd-apps"}, // a chart's Application
		{Name: shop, Namespace: "cert-manager"},    // pivot's namespace
		{Name: shop, Namespace: "default"},
		{Name: shop, Namespace: "kube-system"},
	} {
		if err := CheckApp(in, "pivot", app); !errors.Is(err, ErrNotApp) {
			t.Errorf("%+v: %v, want ErrNotApp", app, err)
		}
	}
}

func TestAppValidate(t *testing.T) {
	for _, bad := range []App{{Name: "Shop", Namespace: shop}, {Name: shop, Namespace: "a/b"},
		{Name: "../x", Namespace: "x"}, {Name: "", Namespace: "x"}} {
		if err := bad.Validate(); err == nil {
			t.Errorf("%+v: want an error", bad)
		}
	}
	if err := (App{Name: shop, Namespace: "shop-prod"}).Validate(); err != nil {
		t.Error(err)
	}
}

const vaultYAML = `---
apiVersion: v1
kind: ServiceAccount
metadata:
  name: openbao
  namespace: openbao
---
apiVersion: vault.banzaicloud.com/v1alpha1
kind: Vault
metadata:
  name: openbao
  namespace: openbao
spec:
  caNamespaces:
  - cert-manager
  size: 1
`

func TestAddCANamespace(t *testing.T) {
	out, changed, err := AddCANamespace([]byte(vaultYAML), OpenBaoFile, "shop")
	if err != nil || !changed {
		t.Fatalf("changed %v, %v", changed, err)
	}
	if got := get(doc(t, out, "Vault", "openbao"), "spec", "caNamespaces"); !reflect.DeepEqual(got,
		[]interface{}{"cert-manager", "shop"}) {
		t.Errorf("caNamespaces = %v", got)
	}
	if !strings.HasPrefix(string(out), vaultYAML[:strings.Index(vaultYAML, "---\napiVersion: vault")]) {
		t.Errorf("the ServiceAccount's document changed:\n%s", out)
	}
	same, changed, err := AddCANamespace(out, OpenBaoFile, "shop")
	if err != nil || changed || string(same) != string(out) {
		t.Errorf("adding shop again: changed %v, %v", changed, err)
	}
	if _, _, err := AddCANamespace([]byte("kind: ConfigMap\n"), OpenBaoFile, "shop"); err == nil {
		t.Error("want an error without a Vault")
	}
}

func TestAppFiles(t *testing.T) {
	files, err := AppFiles(App{Name: shop, Namespace: "shop-prod"}, map[string][]byte{"secrets.yaml": []byte("x")})
	if err != nil {
		t.Fatal(err)
	}
	var k struct {
		Namespace string   `json:"namespace"`
		Resources []string `json:"resources"`
	}
	if err := sigsyaml.Unmarshal(files["shop/kustomization.yaml"], &k); err != nil {
		t.Fatal(err)
	}
	if k.Namespace != "shop-prod" || !reflect.DeepEqual(k.Resources, []string{"namespace.yaml", "secrets.yaml"}) {
		t.Errorf("kustomization = %+v", k)
	}
	if !strings.Contains(string(files["shop/namespace.yaml"]), "name: shop-prod") || string(files["shop/secrets.yaml"]) != "x" {
		t.Errorf("files = %v", files)
	}
}
