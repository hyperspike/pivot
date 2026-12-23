package kubernetes

import (
	"encoding/base64"
	"encoding/json"
	"regexp"
	"slices"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	sigsyaml "sigs.k8s.io/yaml"

	"hyperspike.io/pivot/internal/chart"
	"hyperspike.io/pivot/internal/git"
)

// testRenovate are pivot run --renovate's settings for forge.
func testRenovate(forge Forge) Renovate {
	return Renovate{Host: "renovate.local.net", Remote: "git.local.net", Forge: forge, CA: []byte("CA\n")}
}

// renovateForge runs --renovate's steps for forge, with --image-updater if
// both, and returns the objects it commits, by kind and name, and the live
// infra Repo as testLive.
func renovateForge(t *testing.T, forge Forge, both bool) map[string]*unstructured.Unstructured {
	t.Helper()
	k := dryK8s(t)
	k.UseRenovate(forge)
	if both {
		k.UseImageUpdater()
	}
	r := testRenovate(forge)
	if err := k.CreateRenovate(r, RenovateSecrets{"valkey-pw", "session-pw", "webhook-pw"}); err != nil {
		t.Fatal(err)
	}
	if err := k.CreateGitea(forge, testAdmin, "p", "r", r.Remote, false); err != nil {
		t.Fatal(err)
	}
	if err := k.CreateRenovateJob(r); err != nil {
		t.Fatal(err)
	}
	// None of the generated secrets is committed.
	y, err := k.RenovateYAML()
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(y), "-pw") || strings.Contains(string(y), stringDataKey) {
		t.Errorf("a generated secret is committed:\n%s", y)
	}
	objs := map[string]*unstructured.Unstructured{}
	for _, o := range append(k.list[GITEA], k.list[renovateList]...) {
		objs[o.GetKind()+"/"+o.GetName()] = o
		// It panics on Go types JSON doesn't have.
		if o.GetKind() != "Org" {
			_ = o.DeepCopy()
		}
	}
	objs[testLive] = k.infraRepo([]string{testAdmin})
	return objs
}

// The bot's one token has the scopes Renovate's docs list, rotates, and is
// written in the operator's namespace, where the Jobs read it.
func TestRenovateUser(t *testing.T) {
	for _, forge := range []Forge{Forgejo, Gitea} {
		user := renovateForge(t, forge, false)["User/"+RenovateBot]
		if user == nil {
			t.Fatalf("%s: no %s User", forge, RenovateBot)
		}
		if user.GetNamespace() != renovateNamespace() {
			t.Errorf("%s: in namespace %s", forge, user.GetNamespace())
		}
		spec := user.Object[SPEC].(map[string]interface{})
		if spec["bot"] != true || spec[emailKey] != RenovateEmail || spec["fullName"] == "" {
			t.Errorf("%s: spec %v", forge, spec)
		}
		if ns := spec[instanceKey].(map[string]interface{})[NAMESPACE]; ns == nil || ns == renovateNamespace() {
			t.Errorf("%s: the forge's namespace is %v", forge, ns)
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

// The forge sends the infra repo's issue and pull request events to the
// operator, signed, at the path for its platform, and may reach it.
func TestRenovateWebhook(t *testing.T) {
	for forge, platform := range map[Forge]string{Forgejo: Forgejo.Name(), Gitea: Gitea.Name()} {
		objs := renovateForge(t, forge, false)
		for name, repo := range map[string]*unstructured.Unstructured{testCommitted: objs["Repo/infra"], testLive: objs[testLive]} {
			hooks, _, _ := unstructured.NestedSlice(repo.Object, SPEC, "webhooks")
			if len(hooks) != 2 {
				t.Fatalf("%s, %s: webhooks %v", forge, name, hooks)
			}
			hook := hooks[1].(map[string]interface{})
			want := "http://renovate-operator.renovate-operator.svc:8082/webhook/v1/" + platform +
				"?namespace=renovate-operator&job=infra"
			if hook[urlKey] != want || hook[TYPE] != platform {
				t.Errorf("%s, %s: %v to %v, want %s", forge, name, hook[TYPE], hook[urlKey], want)
			}
			if hook["secretRef"].(map[string]interface{})[NAME] != renovateWebhookSecret {
				t.Errorf("%s, %s: unsigned: %v", forge, name, hook)
			}
		}
		for _, o := range objs {
			if o.GetKind() != kindForge {
				continue
			}
			hosts, _, _ := unstructured.NestedSlice(o.Object, SPEC, "webhookHosts")
			if !slices.Contains(hosts, interface{}(renovateServiceHost())) || !slices.Contains(hosts, interface{}(ArgoServerHost)) {
				t.Errorf("%s: webhookHosts %v", forge, hosts)
			}
		}
	}
}

// The RenovateJob runs the pinned image against infra/infra alone, as the
// bot, and trusts the forge's CA without distrusting the public ones.
func TestRenovateJob(t *testing.T) {
	for forge, platform := range map[Forge]string{Forgejo: Forgejo.Name(), Gitea: Gitea.Name()} {
		spec := renovateForge(t, forge, false)["RenovateJob/"+infraOrg].Object[SPEC].(map[string]interface{})
		if spec["image"] != RenovateImage || !strings.Contains(RenovateImage, "@sha256:") {
			t.Errorf("%s: image %v", forge, spec["image"])
		}
		if f := spec["discoveryFilters"].([]interface{}); len(f) != 1 || f[0] != "infra/infra" {
			t.Errorf("%s: discovers %v", forge, f)
		}
		if p := spec["provider"].(map[string]interface{}); p[NAME] != platform || p["endpoint"] != "https://git.local.net/api/v1/" {
			t.Errorf("%s: provider %v", forge, p)
		}
		env := map[string]map[string]interface{}{}
		for _, e := range spec["extraEnv"].([]interface{}) {
			e := e.(map[string]interface{})
			env[e[NAME].(string)] = e
		}
		ref, _, _ := unstructured.NestedMap(env["RENOVATE_TOKEN"], "valueFrom", "secretKeyRef")
		if ref[NAME] != renovateTokenSecret || ref[secretKeyKey] != SampleTokenKey {
			t.Errorf("%s: token from %v", forge, ref)
		}
		if env["NODE_EXTRA_CA_CERTS"][valueKey] != "/etc/renovate-trust/ca.crt" || env["GIT_SSL_CAINFO"] != nil {
			t.Errorf("%s: env %v", forge, env)
		}
		if env["RENOVATE_ONBOARDING"][valueKey] != "false" {
			t.Errorf("%s: onboarding is on", forge)
		}
	}
	// Without a CA there's no Secret to mount.
	r := testRenovate(Forgejo)
	r.CA = nil
	if spec := r.job().Object[SPEC].(map[string]interface{}); spec["extraVolumes"] != nil || spec["extraVolumeMounts"] != nil {
		t.Errorf("mounts a CA it doesn't have: %v", spec)
	}
	if oidc := r.Settings("id")[authKey].(map[string]interface{})["oidc"].(map[string]interface{}); oidc["caCert"] != nil {
		t.Errorf("names a CA it doesn't have: %v", oidc)
	}
}

// git trusts the CA for the forge only.
func TestRenovateTrust(t *testing.T) {
	data := testRenovate(Forgejo).trust().Object[DATA].(map[string]interface{})
	for key, want := range map[string]string{
		caCertKey:    "CA\n",
		gitConfigKey: "[http \"https://git.local.net/\"]\n\tsslCAInfo = /etc/renovate-trust/ca.crt\n",
	} {
		got, err := base64.StdEncoding.DecodeString(data[key].(string))
		if err != nil || string(got) != want {
			t.Errorf("%s: %q, %v", key, got, err)
		}
	}
}

// The chart takes pivot's values and the generated ones, and the operator
// may send the token only to the forge.
func TestRenovateSettings(t *testing.T) {
	r := testRenovate(Forgejo)
	r.Remote = "Git.Local.Net:8443"
	settings := r.Settings("client-id")
	if _, err := chart.Releases[chart.RenovateOperator].ValuesWith(settings); err != nil {
		t.Fatal(err)
	}
	policy := settings["policy"].(map[string]interface{})
	if hosts := policy["allowedHosts"].([]interface{}); policy[enabledKey] != true || len(hosts) != 1 || hosts[0] != "git.local.net" {
		t.Errorf("policy %v", policy)
	}
	oidc := settings[authKey].(map[string]interface{})["oidc"].(map[string]interface{})
	if oidc["clientId"] != "client-id" || oidc["redirectUrl"] != "https://renovate.local.net/auth/callback" {
		t.Errorf("oidc %v", oidc)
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
