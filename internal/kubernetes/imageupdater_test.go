package kubernetes

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/gobwas/glob"
	"go.uber.org/zap"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/rest"
	sigsyaml "sigs.k8s.io/yaml"

	"hyperspike.io/pivot/internal/chart"
)

// testAdmin is the admin user the tests bootstrap with.
const testAdmin = "pivot"

// testCommitted names the committed Repo, beside the live one.
const testCommitted = "committed"

// testLive names the live Repo, which lets the admin push while pivot
// bootstraps.
const testLive = "live"

// imageUpdaterForge runs CreateGitea for forge with --image-updater, and
// returns the objects it commits, by kind and name.
func imageUpdaterForge(t *testing.T, forge Forge) map[string]*unstructured.Unstructured {
	t.Helper()
	k := dryK8s(t)
	k.UseImageUpdater()
	if err := k.CreateGitea(forge, testAdmin, "p", "r", "git.local.net", false); err != nil {
		t.Fatal(err)
	}
	objs := map[string]*unstructured.Unstructured{}
	for _, o := range k.list[GITEA] {
		objs[o.GetKind()+"/"+o.GetName()] = o
	}
	// The live Repo, which lets the admin push while pivot bootstraps.
	objs[testLive] = k.infraRepo([]string{testAdmin})
	return objs
}

// The bot is a bot, with a token that reads packages and one that writes
// repositories, limited to the infra repo where the forge can do that.
func TestImageUpdaterUser(t *testing.T) {
	for _, forge := range Forges {
		t.Run(string(forge), func(t *testing.T) {
			user, ok := imageUpdaterForge(t, forge)["User/"+ImageUpdaterBot]
			if !ok {
				t.Fatalf("no User %s", ImageUpdaterBot)
			}
			if bot, _, _ := unstructured.NestedBool(user.Object, SPEC, "bot"); !bot {
				t.Error("spec.bot isn't set")
			}
			if admin, _, _ := unstructured.NestedBool(user.Object, SPEC, "admin"); admin {
				t.Error("the bot is an admin")
			}
			tokens, _, _ := unstructured.NestedSlice(user.Object, SPEC, "tokens")
			scopes := map[string]string{}
			for _, tok := range tokens {
				tok := tok.(map[string]interface{})
				s := tok[scopesKey].([]interface{})
				if len(s) != 1 {
					t.Errorf("token %s has scopes %v, want one", tok[NAME], s)
					continue
				}
				scopes[tok[NAME].(string)] = s[0].(string)
				repos, limited := tok["repositories"]
				switch {
				case tok[NAME] == imageUpdaterGitToken && forge == Forgejo:
					if !limited || len(repos.([]interface{})) != 1 || repos.([]interface{})[0] != "infra/infra" {
						t.Errorf("the git token's repositories are %v, want [infra/infra]", repos)
					}
				case limited:
					t.Errorf("token %s is limited to %v, which %s can't do", tok[NAME], repos, forge)
				}
			}
			want := map[string]string{imageUpdaterGitToken: "write:repository", imageUpdaterRegistryToken: "read:package"}
			if len(scopes) != len(want) {
				t.Errorf("tokens %v, want %v", scopes, want)
			}
			for name, scope := range want {
				if scopes[name] != scope {
					t.Errorf("token %s has scope %q, want %q", name, scopes[name], scope)
				}
			}
		})
	}
}

// The bot reads the org's packages and nothing else of the org, and is
// only in its own team.
func TestImageUpdaterTeam(t *testing.T) {
	org := imageUpdaterForge(t, Forgejo)["Org/"+infraOrg]
	teams, _, _ := unstructured.NestedFieldNoCopy(org.Object, SPEC, "teams")
	found := false
	for _, team := range teams.([]map[string]interface{}) {
		members, _ := team[membersKey].([]string)
		in := false
		for _, m := range members {
			in = in || m == ImageUpdaterBot
		}
		if team[NAME] != ImageUpdaterTeam {
			if in {
				t.Errorf("the bot is in team %s", team[NAME])
			}
			continue
		}
		found = true
		if !in {
			t.Errorf("team %s's members are %v", ImageUpdaterTeam, members)
		}
		if team[includeAllRepos] != false || team["permission"] != "read" {
			t.Errorf("team %s: includeAllRepos %v, permission %v", ImageUpdaterTeam, team[includeAllRepos],
				team["permission"])
		}
		units := team["unitsMap"].(map[string]interface{})
		if len(units) != 1 || units["repo.packages"] != "read" {
			t.Errorf("team %s's units are %v, want only repo.packages: read", ImageUpdaterTeam, units)
		}
	}
	if !found {
		t.Errorf("no team %s", ImageUpdaterTeam)
	}
}

// main still takes no pushes, except of the write-back files, in both the
// committed Repo and the live one; the bot can write to the repo, so they
// apply to it.
func TestImageUpdaterRepo(t *testing.T) {
	objs := imageUpdaterForge(t, Forgejo)
	for name, repo := range map[string]*unstructured.Unstructured{testCommitted: objs["Repo/infra"], testLive: objs[testLive]} {
		collaborators, _, _ := unstructured.NestedSlice(repo.Object, SPEC, "collaborators")
		if len(collaborators) != 1 {
			t.Fatalf("%s: collaborators %v", name, collaborators)
		}
		c := collaborators[0].(map[string]interface{})
		if c["user"] != ImageUpdaterBot || c[permissionKey] != "write" {
			t.Errorf("%s: collaborator %v, want %s with write", name, c, ImageUpdaterBot)
		}
		rules, _, _ := unstructured.NestedSlice(repo.Object, SPEC, "branchProtections")
		for _, r := range rules {
			r := r.(map[string]interface{})
			if r["protectedFilePatterns"] != imageUpdaterProtected() {
				t.Errorf("%s: rule %s's protectedFilePatterns = %v", name, r["rule"], r["protectedFilePatterns"])
			}
			if r["unprotectedFilePatterns"] != ImageUpdaterWriteBack {
				t.Errorf("%s: rule %s's unprotectedFilePatterns = %v", name, r["rule"], r["unprotectedFilePatterns"])
			}
			if users, _ := r["pushAllowlistUsers"].([]interface{}); len(users) > 0 {
				for _, u := range users {
					if u == ImageUpdaterBot {
						t.Errorf("%s: the bot may push anything", name)
					}
				}
			}
		}
	}
	rules, _, _ := unstructured.NestedSlice(objs["Repo/infra"].Object, SPEC, "branchProtections")
	if push, _ := rules[0].(map[string]interface{})["enablePush"].(bool); push {
		t.Error("the committed Repo lets everyone with write access push to main")
	}
}

// Without --image-updater, nothing of it is there.
func TestNoImageUpdater(t *testing.T) {
	k := dryK8s(t)
	if err := k.CreateGitea(Forgejo, testAdmin, "p", "r", "git.local.net", false); err != nil {
		t.Fatal(err)
	}
	b, err := sigsyaml.Marshal(k.list[GITEA])
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range []string{ImageUpdaterBot, "unprotectedFilePatterns", "collaborators"} {
		if strings.Contains(string(b), s) {
			t.Errorf("the forge's objects mention %s", s)
		}
	}
}

// The write-back pattern matches the files Image Updater writes in an
// app's directory, and nothing else, as Forgejo and Gitea match it:
// lower-cased, with gobwas/glob and . and / as separators.
func TestImageUpdaterWriteBack(t *testing.T) {
	g, err := glob.Compile(strings.ToLower(ImageUpdaterWriteBack), '.', '/')
	if err != nil {
		t.Fatal(err)
	}
	for path, want := range map[string]bool{
		"shop/.argocd-source-shop.yaml":      true,
		"apps/shop/.argocd-source-shop.yaml": true,
		"shop/.ARGOCD-SOURCE-SHOP.YAML":      true,
		"shop/.argocd-source-ns_shop.yaml":   true,
		".argocd-source-shop.yaml":           false,
		"shop/kustomization.yaml":            false,
		"argocd/values.yaml":                 false,
		"init/init.yaml":                     false,
		"shop/.argocd-source-a.b.yaml":       false,
		"shop/.argocd-source-shop.yaml.bak":  false,
		"shop/.argocd-source-shop/x.yaml":    false,
	} {
		if got := g.Match(strings.ToLower(path)); got != want {
			t.Errorf("%q: matched %v, want %v", path, got, want)
		}
	}
}

// The bot can't push overrides for the pivot AppProject's Applications,
// only for apps', and the patterns fit the forge's limit.
func TestImageUpdaterProtected(t *testing.T) {
	patterns := imageUpdaterProtected()
	if len(patterns) > 1024 {
		t.Errorf("protectedFilePatterns is %d characters; forge-operator takes 1024", len(patterns))
	}
	split := strings.Split(patterns, ";")
	globs := make([]*glob.Pattern, 0, len(split))
	for _, p := range split {
		g, err := glob.Compile(strings.ToLower(p), '.', '/')
		if err != nil {
			t.Fatal(err)
		}
		globs = append(globs, g)
	}
	protected := func(path string) bool {
		for _, g := range globs {
			if g.Match(strings.ToLower(path)) {
				return true
			}
		}
		return false
	}
	for _, dir := range []string{INIT, ARGOCD, Forgejo.Name(), Gitea.Name(), Workloads, GatekeeperPolicies,
		"cert-manager", "forge-operator", "argocd-image-updater", "openbao"} {
		for _, file := range []string{".argocd-source-" + dir + ".yaml", ".argocd-source.yaml"} {
			if !protected(dir + "/" + file) {
				t.Errorf("%s/%s isn't protected", dir, file)
			}
		}
	}
	for _, path := range []string{"shop/.argocd-source-shop.yaml", "argocd/values.yaml", "init/init.yaml"} {
		if protected(path) {
			t.Errorf("%s is protected", path)
		}
	}
}

// pivot's settings don't set what the values file does, and point Image
// Updater at the registry at --remote, with the pivot CA if there is one.
func TestImageUpdaterSettings(t *testing.T) {
	r := chart.Releases[chart.ImageUpdater]
	for _, ca := range [][]byte{[]byte("-----BEGIN CERTIFICATE-----\n"), nil} {
		settings := ImageUpdaterSettings("git.local.net", ca, "B568A8D839086EAA")
		if _, err := r.ValuesWith(settings); err != nil {
			t.Fatal(err)
		}
		config := settings[configKey].(map[string]interface{})
		if config["git.commit-signing-key"] != "B568A8D839086EAA" || config["git.commit-signing-method"] != "openpgp" {
			t.Errorf("signing: %v", config)
		}
		registry := config["registries"].([]interface{})[0].(map[string]interface{})
		if registry["prefix"] != "git.local.net" || registry["api_url"] != "https://git.local.net" {
			t.Errorf("registry %v", registry)
		}
		if registry["insecure"] != nil {
			t.Error("the registry's certificate isn't verified")
		}
		if want := "secret:argocd/" + ImageUpdaterRegistrySecret + "#" + ImageUpdaterRegistryKey; registry["credentials"] != want {
			t.Errorf("credentials %v, want %s", registry["credentials"], want)
		}
		if _, has := registry["ca_data"]; has != (ca != nil) {
			t.Errorf("with CA %q, ca_data is %v", ca, registry["ca_data"])
		}
	}
}

// The tokens forge-operator mints are copied into Argo CD's namespace in
// the shape Image Updater reads them, with the forge's certificate
// verified.
func TestCreateImageUpdaterCredentials(t *testing.T) {
	token := func(name, tok string) map[string]interface{} {
		return map[string]interface{}{
			APIVERSION: "v1", KIND: kindSecret,
			METADATA: map[string]interface{}{NAME: name, NAMESPACE: DefaultNamespace},
			DATA: map[string]interface{}{
				"username":     base64.StdEncoding.EncodeToString([]byte(ImageUpdaterBot)),
				SampleTokenKey: base64.StdEncoding.EncodeToString([]byte(tok)),
			},
		}
	}
	existing := map[string]map[string]interface{}{
		"/api/v1/namespaces/" + DefaultNamespace + "/secrets/" + imageUpdaterTokenSecret(imageUpdaterGitToken):      token("g", "gitsecret"),
		"/api/v1/namespaces/" + DefaultNamespace + "/secrets/" + imageUpdaterTokenSecret(imageUpdaterRegistryToken): token("r", "regsecret"),
	}
	var mu sync.Mutex
	created := map[string]map[string]interface{}{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.Method {
		case http.MethodPost:
			b := map[string]interface{}{}
			_ = json.NewDecoder(r.Body).Decode(&b)
			mu.Lock()
			created[r.URL.Path+"/"+b[METADATA].(map[string]interface{})[NAME].(string)] = b
			mu.Unlock()
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(b)
		case http.MethodGet:
			o, ok := existing[r.URL.Path]
			if !ok {
				// client-go makes a NotFound of a bare 404.
				w.WriteHeader(http.StatusNotFound)
				return
			}
			_ = json.NewEncoder(w).Encode(o)
		}
	}))
	t.Cleanup(srv.Close)
	client, err := dynamic.NewForConfig(&rest.Config{Host: srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	k, err := NewK8s(context.Background(), zap.NewNop().Sugar(), "", "", true)
	if err != nil {
		t.Fatal(err)
	}
	k.dryRun, k.client = false, client
	if err := k.CreateImageUpdaterCredentials(); err != nil {
		t.Fatal(err)
	}
	secrets := "/api/v1/namespaces/" + ARGOCD + "/secrets/"
	git := created[secrets+ImageUpdaterGitSecret][stringDataKey].(map[string]interface{})
	if git["username"] != ImageUpdaterBot || git[passwordKey] != "gitsecret" || git["insecure"] != "false" {
		t.Errorf("git write-back Secret: %v", git)
	}
	reg := created[secrets+ImageUpdaterRegistrySecret][stringDataKey].(map[string]interface{})
	if reg[ImageUpdaterRegistryKey] != ImageUpdaterBot+":regsecret" {
		t.Errorf("registry Secret: %v", reg)
	}

	// A token forge-operator never mints is an error, not a hang.
	delete(existing, "/api/v1/namespaces/"+DefaultNamespace+"/secrets/"+imageUpdaterTokenSecret(imageUpdaterGitToken))
	wait := imageUpdaterTokenWait
	imageUpdaterTokenWait = 0
	t.Cleanup(func() { imageUpdaterTokenWait = wait })
	if err := k.CreateImageUpdaterCredentials(); err == nil || !strings.Contains(err.Error(), ImageUpdaterBot) {
		t.Errorf("with no token: %v", err)
	}
}
