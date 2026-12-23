package kubernetes

import (
	"encoding/json"
	"regexp"
	"slices"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	sigsyaml "sigs.k8s.io/yaml"
	yaml3 "sigs.k8s.io/yaml/goyaml.v3"

	"hyperspike.io/pivot/internal/git"
)

// renovateForge runs CreateGitea for forge with --renovate, and
// --image-updater if both, and returns the objects it commits, by kind and
// name, and the live infra Repo as "live".
func renovateForge(t *testing.T, forge Forge, both bool) map[string]*unstructured.Unstructured {
	t.Helper()
	k := dryK8s(t)
	k.UseRenovate()
	if both {
		k.UseImageUpdater()
	}
	if err := k.CreateGitea(forge, testAdmin, "p", "r", "git.local.net", false); err != nil {
		t.Fatal(err)
	}
	objs := map[string]*unstructured.Unstructured{}
	for _, o := range k.list[GITEA] {
		objs[o.GetKind()+"/"+o.GetName()] = o
	}
	objs[testLive] = k.infraRepo([]string{testAdmin})
	return objs
}

// The bot's one token has the scopes Renovate's docs list, and rotates.
func TestRenovateUser(t *testing.T) {
	for _, forge := range []Forge{Forgejo, Gitea} {
		user := renovateForge(t, forge, false)["User/"+RenovateBot]
		if user == nil {
			t.Fatalf("%s: no %s User", forge, RenovateBot)
		}
		spec := user.Object[SPEC].(map[string]interface{})
		if spec["bot"] != true || spec[emailKey] != RenovateEmail || spec["fullName"] == "" {
			t.Errorf("%s: spec %v", forge, spec)
		}
		tokens := spec["tokens"].([]interface{})
		if len(tokens) != 1 {
			t.Fatalf("%s: tokens %v", forge, tokens)
		}
		token := tokens[0].(map[string]interface{})
		if token[secretNameKey] != renovateTokenSecret {
			t.Errorf("%s: token Secret %v", forge, token[secretNameKey])
		}
		for _, want := range []string{"write:repository", "write:issue", "read:user", "read:organization"} {
			if !slices.Contains(token[scopesKey].([]interface{}), interface{}(want)) {
				t.Errorf("%s: no %s scope", forge, want)
			}
		}
		// forge-operator refuses a token limited to repositories with
		// scopes other than issue and repository ones.
		if repos, limited := token["repositories"]; limited {
			t.Errorf("%s: limited to %v, with scopes forge-operator can't limit", forge, repos)
		}
		if token["rotateAfterHours"] != renovateRotateHours {
			t.Errorf("%s: rotateAfterHours %v", forge, token["rotateAfterHours"])
		}
	}
}

// The bot may write infra, beside Image Updater's bot, but not push to
// main; and infra runs no workflows, so a branch it pushes can't run one.
func TestRenovateInfraRepo(t *testing.T) {
	for _, both := range []bool{false, true} {
		objs := renovateForge(t, Forgejo, both)
		for name, repo := range map[string]*unstructured.Unstructured{testCommitted: objs["Repo/infra"], testLive: objs[testLive]} {
			collaborators, _, _ := unstructured.NestedSlice(repo.Object, SPEC, "collaborators")
			var users []string
			for _, c := range collaborators {
				c := c.(map[string]interface{})
				if c[permissionKey] != "write" {
					t.Errorf("%s: collaborator %v", name, c)
				}
				users = append(users, c["user"].(string))
			}
			want := []string{RenovateBot}
			if both {
				want = []string{ImageUpdaterBot, RenovateBot}
			}
			if !slices.Equal(users, want) {
				t.Errorf("%s, image updater %v: collaborators %v, want %v", name, both, users, want)
			}
			if actions, _, _ := unstructured.NestedBool(repo.Object, SPEC, "settings", "hasActions"); actions {
				t.Errorf("%s: infra has Actions", name)
			}
			rules, _, _ := unstructured.NestedSlice(repo.Object, SPEC, "branchProtections")
			for _, r := range rules {
				users, _ := r.(map[string]interface{})["pushAllowlistUsers"].([]interface{})
				for _, u := range users {
					if u == RenovateBot {
						t.Errorf("%s: the bot may push to main", name)
					}
				}
			}
		}
	}
}

// Renovate's own repo has its workflow's secret and variable, and Actions.
func TestRenovateRepo(t *testing.T) {
	repo := renovateForge(t, Forgejo, false)["Repo/"+RenovateRepo]
	if repo == nil {
		t.Fatal("no renovate Repo")
	}
	if org, _, _ := unstructured.NestedString(repo.Object, SPEC, "org", NAME); org != infraOrg {
		t.Errorf("org %q", org)
	}
	if private, _, _ := unstructured.NestedBool(repo.Object, SPEC, "private"); !private {
		t.Error("public")
	}
	if actions, _, _ := unstructured.NestedBool(repo.Object, SPEC, "settings", "hasActions"); !actions {
		t.Error("no Actions")
	}
	secrets, _, _ := unstructured.NestedSlice(repo.Object, SPEC, "actions", "secrets")
	if len(secrets) != 1 || secrets[0].(map[string]interface{})[NAME] != RenovateTokenVar {
		t.Errorf("secrets %v", secrets)
	}
	ref := secrets[0].(map[string]interface{})["secretKeyRef"].(map[string]interface{})
	if ref[NAME] != renovateTokenSecret || ref[secretKeyKey] != SampleTokenKey {
		t.Errorf("secret ref %v", ref)
	}
	vars, _, _ := unstructured.NestedSlice(repo.Object, SPEC, "actions", "variables")
	if len(vars) != 1 || vars[0].(map[string]interface{})[valueKey] != "https://git.local.net/api/v1/" {
		t.Errorf("variables %v", vars)
	}
}

// Without --renovate, nothing of it is there.
func TestNoRenovate(t *testing.T) {
	k := dryK8s(t)
	if err := k.CreateGitea(Forgejo, testAdmin, "p", "r", "git.local.net", false); err != nil {
		t.Fatal(err)
	}
	b, err := sigsyaml.Marshal(k.list[GITEA])
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(b), RenovateBot) || strings.Contains(string(b), "hasActions") {
		t.Errorf("Renovate without --renovate:\n%s", b)
	}
}

// The workflow runs the pinned image on the forge's platform, with the
// Repo's secret and variable, against infra/infra.
func TestRenovateSource(t *testing.T) {
	for forge, platform := range map[Forge]string{Forgejo: Forgejo.Name(), Gitea: Gitea.Name()} {
		files := RenovateSource(forge)
		raw, ok := files[forge.WorkflowsDir()+"/renovate.yaml"]
		if !ok {
			t.Fatalf("%s: no workflow in %v", forge, files)
		}
		// YAML 1.2, as the runners read it: in YAML 1.1, on is true.
		var wf struct {
			On   map[string]interface{} `yaml:"on"`
			Jobs map[string]struct {
				Container struct {
					Image string `yaml:"image"`
				} `yaml:"container"`
				Steps []struct {
					Run string            `yaml:"run"`
					Env map[string]string `yaml:"env"`
				} `yaml:"steps"`
			} `yaml:"jobs"`
		}
		if err := yaml3.Unmarshal(raw, &wf); err != nil {
			t.Fatalf("%s: %v", forge, err)
		}
		if _, ok := wf.On["schedule"]; !ok {
			t.Errorf("%s: no schedule", forge)
		}
		job := wf.Jobs["renovate"]
		if job.Container.Image != RenovateImage || !strings.Contains(RenovateImage, "@sha256:") {
			t.Errorf("%s: image %q", forge, job.Container.Image)
		}
		env := job.Steps[0].Env
		for k, want := range map[string]string{
			"RENOVATE_PLATFORM":     platform,
			"RENOVATE_REPOSITORIES": "infra/infra",
			"RENOVATE_TOKEN":        "${{ secrets." + RenovateTokenVar + " }}",
			"RENOVATE_ENDPOINT":     "${{ vars." + RenovateEndpointVar + " }}",
			"RENOVATE_ONBOARDING":   "false",
		} {
			if env[k] != want {
				t.Errorf("%s: %s = %q, want %q", forge, k, env[k], want)
			}
		}
	}
}

// renovateConfig parses RenovateConfig for remote.
func renovateConfig(t *testing.T, remote string) map[string]interface{} {
	t.Helper()
	b, err := RenovateConfig(remote)
	if err != nil {
		t.Fatal(err)
	}
	var config map[string]interface{}
	if err := json.Unmarshal(b, &config); err != nil {
		t.Fatal(err)
	}
	return config
}

// Every one of pivot's directories is ignored, as a glob that matches it
// and not an app's directory whose name ends in it.
func TestRenovateIgnorePaths(t *testing.T) {
	ignore := renovateConfig(t, "git.local.net")["ignorePaths"].([]interface{})
	for _, dir := range PivotDirs() {
		if !slices.Contains(ignore, interface{}(dir+"/**")) {
			t.Errorf("%s isn't ignored", dir)
		}
	}
	for _, p := range ignore {
		// Renovate ignores a path containing an entry, as well as one the
		// entry's glob matches.
		if strings.Contains("shop-argocd/deployment.yaml", p.(string)) {
			t.Errorf("%s ignores an app's directory", p)
		}
	}
}

// The forge registry's images are left to Image Updater: the rule matches
// them and not a registry whose name only starts like it.
func TestRenovateForgeImages(t *testing.T) {
	rules := renovateConfig(t, "Git.Local.Net")["packageRules"].([]interface{})
	rule := rules[0].(map[string]interface{})
	if rule["enabled"] != false {
		t.Fatalf("first rule %v", rule)
	}
	pattern := rule["matchPackageNames"].([]interface{})[0].(string)
	re := regexp.MustCompile(strings.TrimSuffix(strings.TrimPrefix(pattern, "/"), "/"))
	for name, want := range map[string]bool{
		"git.local.net/infra/hello": true,
		"git.local.network/x/y":     false,
		"gitxlocal.net/infra/hello": false,
		"ghcr.io/infra/hello":       false,
	} {
		if re.MatchString(name) != want {
			t.Errorf("%s: matched %v", name, !want)
		}
	}
}

// The regex manager reads the pivot release from the README row pivot
// writes, and the rule holds it for approval.
func TestRenovatePivotRow(t *testing.T) {
	config := renovateConfig(t, "git.local.net")
	manager := config["customManagers"].([]interface{})[0].(map[string]interface{})
	// Go's regexp spells named groups as Renovate's does.
	re := regexp.MustCompile(manager["matchStrings"].([]interface{})[0].(string))
	readme := git.Versions{ArgoCD: "v3.6.4", Pivot: "v0.8.0"}.Markdown()
	m := re.FindStringSubmatch(readme)
	if m == nil || m[re.SubexpIndex("currentValue")] != "v0.8.0" {
		t.Errorf("read %v from\n%s", m, readme)
	}
	file := regexp.MustCompile(strings.Trim(manager["managerFilePatterns"].([]interface{})[0].(string), "/"))
	if !file.MatchString("README.md") || file.MatchString("shop/README.md") {
		t.Error("managerFilePatterns doesn't match just the root README")
	}
	if manager["datasourceTemplate"] != "git-tags" {
		t.Errorf("datasource %v needs a GitHub token", manager["datasourceTemplate"])
	}
	rule := config["packageRules"].([]interface{})[1].(map[string]interface{})
	if rule["dependencyDashboardApproval"] != true || rule["matchDepNames"].([]interface{})[0] != manager["depNameTemplate"] {
		t.Errorf("pivot's rule %v", rule)
	}
}

// The User survives DeepCopy, which panics on Go types JSON doesn't have.
func TestRenovateUserDeepCopy(t *testing.T) {
	user := renovateForge(t, Forgejo, false)["User/"+RenovateBot]
	_ = user.DeepCopy()
	_ = renovateForge(t, Forgejo, false)["Repo/"+RenovateRepo].DeepCopy()
}
