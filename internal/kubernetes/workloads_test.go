package kubernetes

import (
	"reflect"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/yaml"
)

// giteaHost is Gitea's own host in these tests.
const giteaHost = "git.example.com"

func find(t *testing.T, objs []*unstructured.Unstructured, kind string) map[string]interface{} {
	t.Helper()
	for _, o := range objs {
		if o.GetKind() == kind {
			// Through YAML, as it's committed, so every list and map
			// has the type unstructured's helpers expect.
			b, err := yaml.Marshal(o.Object)
			if err != nil {
				t.Fatal(err)
			}
			return parse(t, string(b))
		}
	}
	t.Fatalf("no %s", kind)
	return nil
}

func parse(t *testing.T, doc string) map[string]interface{} {
	t.Helper()
	out := map[string]interface{}{}
	if err := yaml.Unmarshal([]byte(doc), &out); err != nil {
		t.Fatalf("%v\n%s", err, doc)
	}
	return out
}

func TestWorkloadGitValidate(t *testing.T) {
	ok := WorkloadGit{Host: "workloads.example.com", AllowFrom: []string{"192.0.2.0/24", "198.51.100.7", "2001:db8::/32"}}
	if err := ok.Validate(giteaHost, DefaultNamespace); err != nil {
		t.Error(err)
	}
	for name, c := range map[string]struct {
		w    WorkloadGit
		host string
		ns   string
	}{
		"gitea's own host":  {WorkloadGit{Host: giteaHost}, giteaHost, DefaultNamespace},
		"no host":           {WorkloadGit{}, giteaHost, DefaultNamespace},
		"not a host":        {WorkloadGit{Host: "https://w.example.com"}, giteaHost, DefaultNamespace},
		"not an address":    {WorkloadGit{Host: "w.example.com", AllowFrom: []string{"prod"}}, giteaHost, DefaultNamespace},
		"gitea's namespace": {WorkloadGit{Host: "w.example.com"}, giteaHost, Workloads},
	} {
		if err := c.w.Validate(c.host, c.ns); err == nil {
			t.Errorf("%s: want an error", name)
		}
	}
}

func TestCreateWorkloadGit(t *testing.T) {
	k := dryK8s(t)
	w := WorkloadGit{Host: "workloads.example.com", AllowFrom: []string{"192.0.2.0/24", "198.51.100.7"}}
	if err := k.CreateWorkloadGit(w, "dan", "pass", []byte("CA")); err != nil {
		t.Fatal(err)
	}
	ingress := find(t, k.list[GITEA], "Ingress")
	rules, _, _ := unstructured.NestedSlice(ingress, SPEC, "rules")
	if len(rules) != 1 {
		t.Fatalf("rules = %v", rules)
	}
	rule := rules[0].(map[string]interface{})
	paths, _, _ := unstructured.NestedSlice(rule, "http", "paths")
	// The org and nothing else: "/" would serve Gitea's API and infra.
	if len(paths) != 1 || paths[0].(map[string]interface{})[PATH] != "/workloads" || rule["host"] != w.Host {
		t.Errorf("the Ingress serves %v", rule)
	}
	annotations, _, _ := unstructured.NestedStringMap(ingress, METADATA, "annotations")
	if got := annotations[NginxAllowFrom]; got != "192.0.2.0/24,198.51.100.7" {
		t.Errorf("allowed addresses = %q", got)
	}
	names, _, _ := unstructured.NestedStringSlice(find(t, k.list[GITEA], "Certificate"), SPEC, "dnsNames")
	if !reflect.DeepEqual(names, []string{w.Host}) {
		t.Errorf("dnsNames = %v", names)
	}
	if v, _, _ := unstructured.NestedString(find(t, k.list[GITEA], "Org"), SPEC, "visibility"); v != "private" {
		t.Errorf("the org is %q", v)
	}

	y, err := k.WorkloadsYAML()
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(y), "ca.crt: CA") || strings.Contains(string(y), "kind: Secret") {
		t.Errorf("workloads directory:\n%s", y)
	}
	if _, ok := k.namespaces[Workloads]; !ok {
		t.Error("the AppProject won't allow the workloads namespace")
	}
	if sets, err := yaml.Marshal(k.dirApps().Object); err != nil || !strings.Contains(string(sets), "path: workloads") {
		t.Errorf("no Application for workloads/ (%v):\n%s", err, sets)
	}
}

// Without a hub there's no workloads directory, so no Application for it.
func TestNoWorkloadsApp(t *testing.T) {
	k := dryK8s(t)
	if y, err := yaml.Marshal(k.dirApps().Object); err != nil || strings.Contains(string(y), Workloads) {
		t.Errorf("an Application for a missing directory (%v):\n%s", err, y)
	}
	if err := k.CreateWorkloadGit(WorkloadGit{Host: "w.example.com"}, "dan", "pass", nil); err != nil {
		t.Fatal(err)
	}
	if a, _, _ := unstructured.NestedStringMap(find(t, k.list[GITEA], "Ingress"), METADATA, "annotations"); a[NginxAllowFrom] != "" {
		t.Errorf("an empty allowlist is set: %v", a)
	}
}

func TestNewWorkload(t *testing.T) {
	for _, name := range []string{"", "Prod", "prod_a", "../infra", ARGOCD, strings.Repeat("a", 32)} {
		if _, err := NewWorkload(name); err == nil {
			t.Errorf("%q: want an error", name)
		}
	}
	w, err := NewWorkload(strings.Repeat("a", 31))
	if err != nil || len(w.User) != maxGiteaName {
		t.Errorf("user %q, %v", w.User, err)
	}
}

// A workload's user is a bot that reads its own repo, and no more.
func TestWorkloadYAML(t *testing.T) {
	w, err := NewWorkload("prod-use1")
	if err != nil {
		t.Fatal(err)
	}
	y, err := w.YAML(Forgejo.Name(), DefaultNamespace, "workloads.example.com")
	if err != nil {
		t.Fatal(err)
	}
	docs := strings.Split(strings.TrimPrefix(string(y), "---\n"), "---\n")
	if len(docs) != 2 {
		t.Fatalf("%d documents:\n%s", len(docs), y)
	}
	user, repo := parse(t, docs[0]), parse(t, docs[1])
	if bot, _, _ := unstructured.NestedBool(user, SPEC, "bot"); !bot {
		t.Error("the user isn't a bot")
	}
	tokens, _, _ := unstructured.NestedSlice(user, SPEC, "tokens")
	want := []interface{}{map[string]interface{}{
		NAME: "git", "scopes": []interface{}{"read:repository"}, "secretName": "prod-use1-git"}}
	if !reflect.DeepEqual(tokens, want) {
		t.Errorf("tokens = %v", tokens)
	}
	collaborators, _, _ := unstructured.NestedSlice(repo, SPEC, "collaborators")
	if !reflect.DeepEqual(collaborators, []interface{}{
		map[string]interface{}{"user": "workload-prod-use1", "permission": "read"}}) {
		t.Errorf("collaborators = %v", collaborators)
	}
	if private, _, _ := unstructured.NestedBool(repo, SPEC, "private"); !private {
		t.Error("the repo isn't private")
	}
	// As for infra: main changes only through pull requests.
	rules, _, _ := unstructured.NestedSlice(repo, SPEC, "branchProtections")
	if len(rules) != 1 || rules[0].(map[string]interface{})["enablePush"] != false {
		t.Errorf("branchProtections = %v", rules)
	}
	for _, o := range []map[string]interface{}{user, repo} {
		if ns, _, _ := unstructured.NestedString(o, METADATA, NAMESPACE); ns != Workloads {
			t.Errorf("%v is in namespace %q", o[KIND], ns)
		}
	}
}
