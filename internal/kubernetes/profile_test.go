package kubernetes

import (
	"reflect"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/yaml"
)

func TestParseProfile(t *testing.T) {
	for in, want := range map[string]Profile{
		"":         ProfileStandard,
		"standard": ProfileStandard,
		"cutdown":  ProfileCutdown,
		"HA":       ProfileHA,
	} {
		got, err := ParseProfile(in)
		if err != nil || got != want {
			t.Errorf("ParseProfile(%q) = %q, %v, want %q", in, got, err, want)
		}
	}
	if _, err := ParseProfile("tiny"); err == nil || !strings.Contains(err.Error(), "cutdown, standard, ha") {
		t.Errorf("ParseProfile(tiny) = %v, want an error naming the profiles", err)
	}
}

func TestProfileArgoValues(t *testing.T) {
	values := func(p Profile, notify *Notify) map[string]interface{} {
		t.Helper()
		v, err := ArgoSettings{ArgoHost: "argocd.example.com", Notify: notify, Profile: p}.Values()
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	off := map[string]interface{}{enabledKey: false}

	// Standard is what pivot always generated: it sizes nothing.
	std := values(ProfileStandard, nil)
	for _, key := range []string{"dex", "notifications", "repoServer", "applicationSet"} {
		if _, ok := std[key]; ok {
			t.Errorf("standard sets %s", key)
		}
	}
	if _, ok := std[SERVER].(map[string]interface{})["replicas"]; ok {
		t.Error("standard sets server.replicas")
	}

	cut := values(ProfileCutdown, nil)
	if !reflect.DeepEqual(cut["dex"], off) || !reflect.DeepEqual(cut["notifications"], off) {
		t.Errorf("cutdown: dex = %v, notifications = %v, want both off", cut["dex"], cut["notifications"])
	}
	// --notify needs the notifications controller, whatever the profile.
	notified := values(ProfileCutdown, &Notify{Service: NotifyWebhook,
		Credentials: map[string]string{"WEBHOOK_URL": "https://h"}})
	if n, _ := notified["notifications"].(map[string]interface{}); n == nil || n[enabledKey] == false {
		t.Errorf("cutdown with --notify: notifications = %v", notified["notifications"])
	}

	ha := values(ProfileHA, nil)
	for _, c := range haComponents {
		m, _ := ha[c].(map[string]interface{})
		if m["replicas"] != haReplicas {
			t.Errorf("ha: %s.replicas = %v, want %d", c, m["replicas"], haReplicas)
		}
		if !reflect.DeepEqual(m["pdb"], map[string]interface{}{enabledKey: true, "minAvailable": 1}) {
			t.Errorf("ha: %s.pdb = %v", c, m["pdb"])
		}
	}
	// HA keeps argocd-server's Ingress, which the profile shares the key with.
	if _, ok := ha[SERVER].(map[string]interface{})["ingress"]; !ok {
		t.Error("ha dropped argocd-server's Ingress")
	}
	if _, ok := ha["dex"]; ok {
		t.Error("ha sets dex")
	}
}

func TestProfileForge(t *testing.T) {
	spec := func(p Profile, valkey bool) map[string]interface{} {
		t.Helper()
		k := dryK8s(t)
		k.UseProfile(p)
		if err := k.CreateGitea(Forgejo, "pivot", "p", "r", "git.local.net", valkey); err != nil {
			t.Fatal(err)
		}
		return k.list[GITEA][0].Object[SPEC].(map[string]interface{})
	}
	for _, c := range []struct {
		profile   Profile
		asked     bool
		valkey    bool
		instances interface{}
	}{
		{ProfileStandard, false, false, nil},
		{ProfileStandard, true, true, nil},
		{ProfileCutdown, false, false, int64(1)},
		{ProfileCutdown, true, true, int64(1)},
		{ProfileHA, false, true, nil},
		{"", false, false, nil},
	} {
		s := spec(c.profile, c.asked)
		if s["valkey"] != c.valkey {
			t.Errorf("%q, --valkey %v: valkey = %v, want %v", c.profile, c.asked, s["valkey"], c.valkey)
		}
		pg := s["postgres"].(map[string]interface{})
		if pg["provider"] != PostgresProvider || pg["instances"] != c.instances {
			t.Errorf("%q: postgres = %v, want instances %v", c.profile, pg, c.instances)
		}
	}
}

func TestArgoRedisSentinel(t *testing.T) {
	for _, p := range []Profile{ProfileCutdown, ProfileStandard} {
		spec := ArgoRedisValkey(p).Object[SPEC].(map[string]interface{})
		if _, ok := spec["sentinel"]; ok {
			t.Errorf("%s: Argo CD's Valkey has Sentinel", p)
		}
		if _, ok := spec["replicas"]; ok {
			t.Errorf("%s: Argo CD's Valkey has replicas", p)
		}
	}
	// HA: a primary and replicas behind HAProxy, which Sentinel fails over.
	// It stays standalone, which sentinel needs, and the clients still
	// connect to the Valkey's Service.
	vk := ArgoRedisValkey(ProfileHA).Object
	for path, want := range map[string]interface{}{
		"standalone":                int64(1),
		"replicas":                  int64(argoRedisReplicas),
		"sentinel.replicas":         int64(argoRedisSentinels),
		"sentinel.haproxy.replicas": int64(argoRedisHAProxies),
	} {
		got, ok, _ := unstructured.NestedFieldNoCopy(vk, append([]string{SPEC}, strings.Split(path, ".")...)...)
		if b, isBool := got.(bool); isBool && b {
			got = int64(1)
		}
		if !ok || got != want {
			t.Errorf("ha: spec.%s = %v, want %v", path, got, want)
		}
	}
	k := dryK8s(t)
	k.UseProfile(ProfileHA)
	if err := k.CreateArgoRedis("pw"); err != nil {
		t.Fatal(err)
	}
	if _, ok := k.list[argoRedisList][0].Object[SPEC].(map[string]interface{})["sentinel"]; !ok {
		t.Error("CreateArgoRedis with ProfileHA made a Valkey without Sentinel")
	}
}

func TestArgoRedis(t *testing.T) {
	k := dryK8s(t)
	if _, err := k.ArgoRedisYAML(); err == nil {
		t.Error("ArgoRedisYAML before CreateArgoRedis didn't fail")
	}
	if err := k.CreateArgoRedis("secret"); err != nil {
		t.Fatal(err)
	}
	y, err := k.ArgoRedisYAML()
	if err != nil {
		t.Fatal(err)
	}
	// The password isn't committed.
	if strings.Contains(string(y), "secret") {
		t.Errorf("the Valkey's YAML holds the password:\n%s", y)
	}
	vk := &unstructured.Unstructured{Object: map[string]interface{}{}}
	if err := yaml.Unmarshal(y[len("---\n"):], &vk.Object); err != nil {
		t.Fatal(err)
	}
	if vk.GetKind() != kindValkey || vk.GetName() != ArgoRedis || vk.GetNamespace() != ARGOCD {
		t.Errorf("committed %s %s/%s", vk.GetKind(), vk.GetNamespace(), vk.GetName())
	}
	// Argo CD's client and the principal's don't speak Valkey Cluster.
	if v, _, _ := unstructured.NestedBool(ArgoRedisValkey(ProfileStandard).Object, SPEC, "standalone"); !v {
		t.Error("Argo CD's Valkey isn't standalone")
	}
	spec := ArgoRedisValkey(ProfileStandard).Object[SPEC].(map[string]interface{})
	if want := map[string]interface{}{NAME: ArgoRedis, "key": ArgoRedisKey}; !reflect.DeepEqual(spec["servicePassword"], want) {
		t.Errorf("servicePassword = %v, want %v", spec["servicePassword"], want)
	}
	if s := argoRedisSecret("pw").Object[stringDataKey].(map[string]interface{}); s[ArgoRedisKey] != "pw" {
		t.Errorf("the Secret's data = %v", s)
	}
	// Argo CD's pods and the principal, which the chart's Redis let in.
	clients, _, _ := unstructured.NestedSlice(ArgoRedisValkey(ProfileStandard).Object, SPEC, "networkPolicy", "clients")
	var selectors []string
	for _, c := range clients {
		labels, _, _ := unstructured.NestedStringMap(c.(map[string]interface{}), "podSelector", "matchLabels")
		for k, v := range labels {
			selectors = append(selectors, k+"="+v)
		}
	}
	want := []string{"app.kubernetes.io/part-of=argocd", "app.kubernetes.io/name=" + principalName}
	if !reflect.DeepEqual(selectors, want) {
		t.Errorf("clients = %v, want %v", selectors, want)
	}
	if _, ok := k.namespaces[ARGOCD]; !ok {
		t.Error("the AppProject doesn't allow the Valkey's namespace")
	}
}
