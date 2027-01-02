package kubernetes

import (
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

func haganeK8s(t *testing.T) *K8s {
	t.Helper()
	k := dryK8s(t)
	if err := k.UseForge(Hagane.Name()); err != nil {
		t.Fatal(err)
	}
	k.UseHagane()
	if err := k.UseRemote(testHaganeHost); err != nil {
		t.Fatal(err)
	}
	return k
}

// haganeObj finds the object of kind and name in objs.
func haganeObj(t *testing.T, objs []*unstructured.Unstructured, kind, name string) *unstructured.Unstructured {
	t.Helper()
	for _, o := range objs {
		if o.GetKind() == kind && o.GetName() == name {
			return o
		}
	}
	t.Fatalf("no %s %s", kind, name)
	return nil
}

func TestCreateHagane(t *testing.T) {
	k := haganeK8s(t)
	if err := k.CreateHagane(testAdmin, testHaganeHost, []byte("CA")); err != nil {
		t.Fatal(err)
	}
	objs := k.list[GITEA]
	h := haganeObj(t, objs, KindHagane, "hagane")
	if h.GetLabels()[ForgeLabel] != forgeLabelValue {
		t.Errorf("labels = %v", h.GetLabels())
	}
	for path, want := range map[string]string{
		"version":                    HaganeVersion,
		"gitdb.version":              GitdbVersion,
		"signing.format":             "openpgp",
		"ingress.host":               testHaganeHost,
		"ingress.certificate.issuer": CAName,
		"trustCA.name":               haganeTrustCA,
	} {
		if got, _, _ := unstructured.NestedString(h.Object, append([]string{SPEC}, strings.Split(path, ".")...)...); got != want {
			t.Errorf("spec.%s = %q, want %q", path, got, want)
		}
	}
	// The charts need a registry.
	if _, ok, _ := unstructured.NestedMap(h.Object, SPEC, "registry"); !ok {
		t.Error("no spec.registry")
	}
	ca := haganeObj(t, objs, kindSecret, haganeTrustCA)
	if got, _, _ := unstructured.NestedString(ca.Object, "stringData", "ca.crt"); got != "CA" {
		t.Errorf("pivot-ca's ca.crt = %q", got)
	}

	// Hagane ignores the Org's includeAllRepos: each Repo names the teams
	// that get it, or pivot can't push and Argo CD can't read.
	for _, name := range []string{HaganeChartsRepo, "infra"} {
		teams, _, _ := unstructured.NestedSlice(haganeObj(t, objs, kindRepo, name).Object, SPEC, teamsKey)
		if len(teams) != 2 || teams[0] != AdminTeam || teams[1] != ReadersTeam {
			t.Errorf("Repo %s's teams = %v, want [%s %s]", name, teams, AdminTeam, ReadersTeam)
		}
	}

	// pivot is a bot with a token, not a password; there's no password
	// Secret, and nothing is anyone's admin.
	bot := haganeObj(t, objs, kindUser, testAdmin)
	if b, _, _ := unstructured.NestedBool(bot.Object, SPEC, "bot"); !b {
		t.Error("pivot isn't a bot")
	}
	if _, ok, _ := unstructured.NestedMap(bot.Object, SPEC, "password"); ok {
		t.Error("pivot has a password")
	}
	if got, _, _ := unstructured.NestedString(bot.Object, SPEC, instanceKey, KIND); got != KindHagane {
		t.Errorf("pivot's instance kind = %q", got)
	}
	for _, o := range objs {
		if o.GetKind() == kindSecret && strings.HasSuffix(o.GetName(), "-password") {
			t.Errorf("password Secret %s", o.GetName())
		}
		if o.GetKind() == "OAuthApp" {
			t.Errorf("OAuthApp %s on a Hagane", o.GetName())
		}
	}

	// Argo CD's bot is in argocd, committed apart, with its tokens as
	// credential templates.
	reader := haganeObj(t, k.list[haganeArgo], kindUser, ArgoReader)
	if reader.GetNamespace() != ARGOCD {
		t.Errorf("argocd bot in %s", reader.GetNamespace())
	}
	if got, _, _ := unstructured.NestedString(reader.Object, SPEC, instanceKey, NAMESPACE); got != k.Namespace() {
		t.Errorf("argocd bot's instance namespace = %q", got)
	}
	tokens, _, _ := unstructured.NestedSlice(reader.Object, SPEC, "tokens")
	urls := map[string]string{}
	for _, tok := range tokens {
		m := tok.(map[string]interface{})
		tmpl := m["secretTemplate"].(map[string]interface{})
		if tmpl[LABELS].(map[string]interface{})["argocd.argoproj.io/secret-type"] != "repo-creds" {
			t.Errorf("token %s isn't a repo-creds template", m[NAME])
		}
		data := tmpl["data"].(map[string]interface{})
		// forge-operator refuses the keys it writes itself.
		if _, ok := data["username"]; ok {
			t.Errorf("token %s's template sets username", m[NAME])
		}
		if data["password"] != "{{ .Token }}" {
			t.Errorf("token %s's password = %v", m[NAME], data["password"])
		}
		urls[data[TYPE].(string)] = data["url"].(string)
	}
	// The templates must cover the URLs Argo CD pulls from.
	if !strings.HasPrefix(k.RepoURL(), urls["git"]) {
		t.Errorf("git creds %q don't cover %s", urls["git"], k.RepoURL())
	}
	if !strings.HasPrefix(k.ChartURL("argo-cd"), urls["oci"]) {
		t.Errorf("oci creds %q don't cover %s", urls["oci"], k.ChartURL("argo-cd"))
	}

	// The committed infra Repo protects main with no bypass; the live one
	// lets pivot bypass it while it bootstraps.
	committed := haganeObj(t, objs, "Repo", "infra")
	bps, _, _ := unstructured.NestedSlice(committed.Object, SPEC, "branchProtections")
	if len(bps) != 1 || bps[0].(map[string]interface{})["bypassAllowlistUsers"] != nil {
		t.Errorf("committed branchProtections = %v", bps)
	}
	live := k.haganeInfraRepo([]string{testAdmin})
	bps, _, _ = unstructured.NestedSlice(live.Object, SPEC, "branchProtections")
	if got := bps[0].(map[string]interface{})["bypassAllowlistUsers"]; len(got.([]interface{})) != 1 {
		t.Errorf("live bypass = %v", got)
	}
	haganeObj(t, objs, "Repo", HaganeChartsRepo)

	if err := k.CreateHagane(ArgoReader, testHaganeHost, nil); err == nil {
		t.Error("CreateHagane as argocd succeeded")
	}
}

// TestHaganeProfile checks cutdown leaves the Hagane one pod, and the other
// profiles keep it a cell.
func TestHaganeProfile(t *testing.T) {
	for p, want := range map[Profile]int64{"": 0, ProfileCutdown: 0, ProfileStandard: 2, ProfileHA: 2} {
		k := haganeK8s(t)
		k.UseProfile(p)
		h := k.haganeObject(testHaganeHost)
		got, ok, _ := unstructured.NestedInt64(h.Object, SPEC, "gitdb", "routers")
		if want == 0 && ok {
			t.Errorf("%q: spec.gitdb.routers = %d, want unset, for one pod", p, got)
		}
		if want > 0 && got != want {
			t.Errorf("%q: spec.gitdb.routers = %d, want %d, for a cell", p, got, want)
		}
		if _, ok, _ := unstructured.NestedMap(h.Object, SPEC, "registry"); !ok {
			t.Errorf("%q: no spec.registry", p)
		}
	}
}

func TestHaganeChartURL(t *testing.T) {
	k := haganeK8s(t)
	if got, want := k.ChartURL("argo-cd"), "oci://git.local.net/infra/charts/argo-cd"; got != want {
		t.Errorf("ChartURL = %q, want %q", got, want)
	}
}

func TestCreateHaganeGateway(t *testing.T) {
	k := gatewayK8s(t)
	if err := k.UseForge(Hagane.Name()); err != nil {
		t.Fatal(err)
	}
	k.UseHagane()
	if err := k.CreateHagane(testAdmin, giteaHost, nil); err != nil {
		t.Fatal(err)
	}
	h := haganeObj(t, k.list[GITEA], KindHagane, "hagane")
	if _, ok, _ := unstructured.NestedMap(h.Object, SPEC, "ingress"); ok {
		t.Error("spec.ingress with a Gateway")
	}
	if got, _, _ := unstructured.NestedString(h.Object, SPEC, "gateway", "host"); got != giteaHost {
		t.Errorf("spec.gateway.host = %q", got)
	}
}

// Argo CD signs people in through Hagane as through Forgejo: the same
// OAuthApps, on the Hagane, and Hagane as the OIDC issuer.
func TestArgoSSOOnHagane(t *testing.T) {
	k := haganeK8s(t)
	if err := k.CreateArgoSSO(testArgoHost); err != nil {
		t.Fatal(err)
	}
	if len(k.list[sso]) != 2 {
		t.Fatalf("got %d OAuthApps, want 2", len(k.list[sso]))
	}
	for _, app := range k.list[sso] {
		inst, _, _ := unstructured.NestedStringMap(app.Object, SPEC, instanceKey)
		if inst[KIND] != KindHagane || inst[NAME] != k.ForgeName() || inst[NAMESPACE] != k.Namespace() {
			t.Errorf("%s: instance = %v", app.GetName(), inst)
		}
		if skip, _, _ := unstructured.NestedBool(app.Object, SPEC, "skipSecondaryAuthorization"); !skip {
			t.Errorf("%s isn't trusted, so Argo CD's users would be asked to consent", app.GetName())
		}
	}

	v, err := ArgoSettings{ArgoHost: testArgoHost, Forge: Hagane, GiteaHost: testHaganeHost}.Values()
	if err != nil {
		t.Fatal(err)
	}
	configs, _ := v["configs"].(map[string]interface{})
	cm, _ := configs["cm"].(map[string]interface{})
	oidc, _ := cm["oidc.config"].(string)
	for _, want := range []string{"name: Hagane", "issuer: https://" + testHaganeHost, "- groups"} {
		if !strings.Contains(oidc, want) {
			t.Errorf("oidc.config has no %q:\n%s", want, oidc)
		}
	}
	rbac, _ := configs["rbac"].(map[string]interface{})
	if p, _ := rbac["policy.csv"].(string); !strings.Contains(p, "g, infra:admin, role:admin") {
		t.Errorf("policy.csv = %q", p)
	}
}

// testHaganeHost is the Hagane's public host in these tests.
const testHaganeHost = "git.local.net"
