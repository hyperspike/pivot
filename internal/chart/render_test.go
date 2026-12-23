package chart

import (
	"context"
	"io"
	"net/http"
	"os"
	"reflect"
	"sort"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/yaml"

	"hyperspike.io/pivot/internal/git"
)

// renderable is a demo chart that uses what pivot's charts use: CRDs, hooks,
// a schema, subcharts and capabilities.
func renderable(t *testing.T, extra map[string]string) *Chart {
	t.Helper()
	files := map[string]string{
		demo + "/Chart.yaml": "apiVersion: v2\nname: demo\nversion: 1.0.0\nappVersion: v1.2.3\nkubeVersion: '>= 1.30.0-0'\n" +
			"dependencies:\n- name: sub\n  version: 0.0.1\n  condition: sub.enabled\n",
		demo + "/values.yaml":        "greeting: hello\nport: 8080\nsub:\n  enabled: false\n",
		demo + "/values.schema.json": `{"type":"object","properties":{"port":{"type":"integer"}}}`,
		demo + "/crds/crds.yaml": "# the first document is only a comment\n---\n" +
			"apiVersion: apiextensions.k8s.io/v1\nkind: CustomResourceDefinition\nmetadata:\n  name: as.example.com\n---\n" +
			"apiVersion: apiextensions.k8s.io/v1\nkind: CustomResourceDefinition\nmetadata:\n  name: bs.example.com\n",
		demo + "/charts/sub/Chart.yaml":        "apiVersion: v2\nname: sub\nversion: 0.0.1\n",
		demo + "/charts/sub/templates/cm.yaml": "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: sub\n",
		demo + "/templates/NOTES.txt":          "Thanks for installing {{ .Chart.Name }}: not YAML",
		demo + "/templates/_helpers.tpl":       `{{ define "demo.name" }}{{ .Release.Name }}-demo{{ end }}`,
		demo + "/templates/empty.yaml":         "{{ if false }}\nkind: ConfigMap\n{{ end }}\n# nothing here\n",
		demo + "/templates/service.yaml": "apiVersion: v1\nkind: Service\nmetadata:\n  name: {{ include \"demo.name\" . }}\n" +
			"  namespace: {{ .Release.Namespace }}\nspec:\n  ports:\n  - port: {{ .Values.port }}\n",
		demo + "/templates/sa.yaml": "apiVersion: v1\nkind: ServiceAccount\nmetadata:\n  name: {{ include \"demo.name\" . }}\n",
		demo + "/templates/cm.yaml": "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: {{ include \"demo.name\" . }}\ndata:\n" +
			"  greeting: {{ .Values.greeting }}\n" +
			"  kube: {{ .Capabilities.KubeVersion.Version }}\n" +
			"  monitoring: {{ .Capabilities.APIVersions.Has \"monitoring.coreos.com/v1\" | quote }}\n" +
			"  install: {{ .Release.IsInstall | quote }}\n" +
			"  lookup: {{ lookup \"v1\" \"Secret\" \"a\" \"b\" | len | quote }}\n",
		demo + "/templates/hooks.yaml": hook("late", "pre-install,pre-upgrade", "5") + "---\n" +
			hook("early", "pre-install", "-5") + "---\n" + hook("after", "post-install", "0") + "---\n" +
			hook("test", "test", "0") + "---\n" + hook("upgrade", "pre-upgrade", "0"),
	}
	for name, body := range extra {
		files[demo+"/"+name] = body
	}
	return &Chart{Name: demo, Version: "1.0.0", Archive: tgzOf(t, files)}
}

func hook(name, events, weight string) string {
	return "apiVersion: batch/v1\nkind: Job\nmetadata:\n  name: " + name +
		"\n  annotations:\n    helm.sh/hook: " + events + "\n    helm.sh/hook-weight: \"" + weight + "\"\n"
}

func ids(objs []*unstructured.Unstructured) []string {
	out := make([]string, 0, len(objs))
	for _, o := range objs {
		out = append(out, o.GetKind()+"/"+o.GetName())
	}
	return out
}

func find(t *testing.T, objs []*unstructured.Unstructured, id string) *unstructured.Unstructured {
	t.Helper()
	for _, o := range objs {
		if o.GetKind()+"/"+o.GetName() == id {
			return o
		}
	}
	t.Fatalf("no %s in %v", id, ids(objs))
	return nil
}

// testCluster has a version every pinned chart supports.
var testCluster = Cluster{KubeVersion: "v1.38.0"}

var demoRelease = Release{Name: "rel", Namespace: "ns"}

// kindDeployment is the kind of the charts' Deployments.
const kindDeployment = "Deployment"

func TestRender(t *testing.T) {
	m, err := renderable(t, nil).Render(context.Background(), demoRelease,
		Cluster{KubeVersion: "v1.38.0-gke.100", APIVersions: []string{"monitoring.coreos.com/v1"}},
		[]byte("greeting: bonjour\n"))
	if err != nil {
		t.Fatal(err)
	}
	// CRDs first, then Helm's install order. No NOTES.txt, empty
	// templates, disabled subcharts or hooks.
	want := []string{"CustomResourceDefinition/as.example.com", "CustomResourceDefinition/bs.example.com",
		"ServiceAccount/rel-demo", "ConfigMap/rel-demo", "Service/rel-demo"}
	if got := ids(m.Objects); !reflect.DeepEqual(got, want) {
		t.Errorf("Objects = %v, want %v", got, want)
	}
	if got, want := ids(m.PreInstall), []string{"Job/early", "Job/late"}; !reflect.DeepEqual(got, want) {
		t.Errorf("PreInstall = %v, want %v", got, want)
	}
	if got, want := ids(m.PostInstall), []string{"Job/after"}; !reflect.DeepEqual(got, want) {
		t.Errorf("PostInstall = %v, want %v", got, want)
	}
	// Job/late runs on install too, so it's only in PreInstall.
	if got, want := ids(m.UpgradeOnly), []string{"Job/upgrade"}; !reflect.DeepEqual(got, want) {
		t.Errorf("UpgradeOnly = %v, want %v", got, want)
	}
	data, _, err := unstructured.NestedStringMap(find(t, m.Objects, "ConfigMap/rel-demo").Object, "data")
	if err != nil {
		t.Fatal(err)
	}
	if want := map[string]string{"greeting": "bonjour", "kube": "v1.38.0-gke.100", "monitoring": "true",
		"install": "true", "lookup": "0"}; !reflect.DeepEqual(data, want) {
		t.Errorf("data = %v, want %v", data, want)
	}
	svc := find(t, m.Objects, "Service/rel-demo")
	ports, _, _ := unstructured.NestedSlice(svc.Object, "spec", "ports")
	if port := ports[0].(map[string]interface{})["port"]; port != int64(8080) {
		t.Errorf("port = %v (%T), want int64 8080, as the Kubernetes clients expect", port, port)
	}
	if svc.GetNamespace() != "ns" || find(t, m.Objects, "ServiceAccount/rel-demo").GetNamespace() != "" {
		t.Error("Render should leave namespaces as the templates give them")
	}
}

func TestRenderDefaults(t *testing.T) {
	c := renderable(t, nil)
	// Extra API versions must not leak into the next render.
	if _, err := c.Render(context.Background(), demoRelease,
		Cluster{KubeVersion: "v1.38.0", APIVersions: []string{"monitoring.coreos.com/v1"}}, nil); err != nil {
		t.Fatal(err)
	}
	m, err := c.Render(context.Background(), demoRelease, testCluster, []byte("sub:\n  enabled: true\n"))
	if err != nil {
		t.Fatal(err)
	}
	find(t, m.Objects, "ConfigMap/sub")
	data, _, _ := unstructured.NestedStringMap(find(t, m.Objects, "ConfigMap/rel-demo").Object, "data")
	if data["greeting"] != "hello" || data["monitoring"] != "false" {
		t.Errorf("data = %v, want the chart's defaults", data)
	}
}

func TestRenderErrors(t *testing.T) {
	for _, tc := range []struct {
		name    string
		extra   map[string]string
		release Release
		cluster Cluster
		// noVersion leaves cluster's version empty.
		noVersion bool
		values    string
		want      string
	}{
		{name: "no cluster version", noVersion: true, want: "cluster version"},
		{name: "old cluster", cluster: Cluster{KubeVersion: "v1.29.4"}, want: "needs Kubernetes"},
		{name: "bad cluster version", cluster: Cluster{KubeVersion: "latest"}, want: "cluster version"},
		{name: "values against the schema", values: "port: high\n", want: "schema"},
		{name: "values not YAML", values: "a: b: c\n", want: "reading the values"},
		{name: "no namespace", release: Release{Name: "rel"}, want: "no namespace"},
		{name: "bad release name", release: Release{Name: "Not_Valid", Namespace: "ns"}, want: "release name"},
		{name: "template error", extra: map[string]string{"templates/x.yaml": `{{ fail "no luck" }}`}, want: "no luck"},
		{name: "no kind", extra: map[string]string{"templates/x.yaml": "metadata:\n  name: x\n"}, want: "templates/x.yaml"},
		{name: "no name", extra: map[string]string{"templates/x.yaml": "apiVersion: v1\nkind: Secret\n"}, want: "no name"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := tc.release
			if r.Name == "" && r.Namespace == "" {
				r = demoRelease
			}
			cluster := tc.cluster
			if cluster.KubeVersion == "" && !tc.noVersion {
				cluster = testCluster
			}
			_, err := renderable(t, tc.extra).Render(context.Background(), r, cluster, []byte(tc.values))
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("err = %v, want one containing %q", err, tc.want)
			}
		})
	}
}

// TestReleases checks every component has a release with a values file.
func TestValuesWith(t *testing.T) {
	settings := map[string]interface{}{
		"global": map[string]interface{}{"domain": "argocd.example.com"},
		// A GPG key ID of only digits must stay a string.
		"configs": map[string]interface{}{"gpg": map[string]interface{}{"keys": map[string]interface{}{"1234567890123456": "k"}}},
	}
	for _, name := range []string{ArgoCD, ValkeyOperator} {
		r := Releases[name]
		out, err := r.ValuesWith(settings)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		got := map[string]interface{}{}
		if err := yaml.UnmarshalStrict(out, &got); err != nil {
			t.Fatalf("%s: %v\n%s", name, err, out)
		}
		base, _ := r.Values()
		want := map[string]interface{}{}
		if err := yaml.Unmarshal(base, &want); err != nil {
			t.Fatal(err)
		}
		for k, v := range settings {
			want[k] = v
		}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("%s: values = %v, want %v", name, got, want)
		}
		if !strings.HasPrefix(string(out), string(base[:20])) {
			t.Errorf("%s: the base values' comments are gone:\n%s", name, out)
		}
	}
	if _, err := Releases[ArgoCD].ValuesWith(map[string]interface{}{"crds": "x"}); err == nil {
		t.Error("settings that override pivot's values should be refused")
	}
	same, err := Releases[CertManager].ValuesWith(nil)
	if err != nil {
		t.Fatal(err)
	}
	if base, _ := Releases[CertManager].Values(); string(same) != string(base) {
		t.Error("no settings should leave the values as they are")
	}
}

func TestReleases(t *testing.T) {
	for name := range DefaultPins {
		r, ok := Releases[name]
		if !ok {
			t.Errorf("%s has no release", name)
			continue
		}
		raw, err := r.Values()
		if err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		if err := yaml.UnmarshalStrict(raw, &map[string]interface{}{}); err != nil {
			t.Errorf("%s values: %v", name, err)
		}
	}
	if len(Releases) != len(DefaultPins) {
		t.Errorf("%d releases for %d pinned charts", len(Releases), len(DefaultPins))
	}
}

// releaseManifests are the manifests the components' releases publish for
// DefaultVersions: what pivot run installs.
var releaseManifests = map[string]string{
	ArgoCD: "https://raw.githubusercontent.com/argoproj/argo-cd/" + git.DefaultVersions.ArgoCD + "/manifests/install.yaml",
	CertManager: "https://github.com/cert-manager/cert-manager/releases/download/" +
		git.DefaultVersions.CertManager + "/cert-manager.yaml",
	CloudNativePG: "https://github.com/cloudnative-pg/cloudnative-pg/releases/download/" +
		git.DefaultVersions.CNPG + "/cnpg-" + strings.TrimPrefix(git.DefaultVersions.CNPG, "v") + ".yaml",
	ValkeyOperator: "https://github.com/hyperspike/valkey-operator/releases/download/" +
		git.DefaultVersions.ValkeyOperator + "/install.yaml",
	ForgeOperator: "https://github.com/hyperspike/forge-operator/releases/download/" +
		git.DefaultVersions.ForgeOperator + "/install.yaml",
	Crucible: "https://github.com/hyperspike/crucible/releases/download/" +
		git.DefaultVersions.Crucible + "/install.yaml",
}

// chartImages are the images a chart runs instead of its release
// manifest's, by repository without the registry. The Argo CD chart picks
// its own Redis and Dex versions.
var chartImages = map[string]bool{"docker/library/redis": true, "dexidp/dex": true}

// TestRenderUpstream renders each pinned chart with pivot's values and
// compares it with the component's release manifest. What they disagree on
// has to be a decision, made in the values file or here.
func TestRenderUpstream(t *testing.T) {
	if os.Getenv("PIVOT_TEST_UPSTREAM") == "" {
		t.Skip("set PIVOT_TEST_UPSTREAM=1 to render the pinned charts from upstream")
	}
	sources, err := Sources()
	if err != nil {
		t.Fatal(err)
	}
	for name, p := range DefaultPins {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			c, err := PullPinned(ctx, sources[name], p)
			if err != nil {
				t.Fatal(err)
			}
			r := Releases[name]
			vals, err := r.Values()
			if err != nil {
				t.Fatal(err)
			}
			m, err := c.Render(ctx, r, testCluster, vals)
			if err != nil {
				t.Fatal(err)
			}
			switch name {
			case ArgoCDAgent:
				// It publishes no release manifest.
				checkPrincipal(t, m)
			case ExternalDNS:
				// Nor does it.
				checkExternalDNS(t, m)
			case VaultOperator, ExternalSecrets, RenovateOperator:
				// Nor do they.
				checkOwnNamespace(t, name, m)
			case Gatekeeper:
				// Its gatekeeper.yaml is generated from the chart with
				// other values, so it's checked against pivot's.
				checkGatekeeper(t, m)
			case ImageUpdater:
				// Its install.yaml isn't the chart's, which mounts
				// other things.
				checkImageUpdater(t, m)
			default:
				compareToRelease(t, r, m, download(t, releaseManifests[name]))
			}

			again, err := c.Render(ctx, r, testCluster, vals)
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(m, again) {
				t.Error("two renders differ, so Argo CD would never be in sync")
			}
		})
	}
}

// checkPrincipal checks the rendered principal: it runs the pinned release,
// and is set up with Secrets that keep the pivot CA out of what it trusts.
// checkOwnNamespace checks a chart with no release manifest runs only the
// release pivot pins, and puts its namespaced objects only in its own
// namespace, as pivot's values ask.
func checkOwnNamespace(t *testing.T, name string, m *Manifests) {
	t.Helper()
	want := map[string][]string{
		VaultOperator: {"ghcr.io/bank-vaults/vault-operator:" + git.DefaultVersions.VaultOperator},
		ExternalSecrets: {
			"ghcr.io/external-secrets/external-secrets:" + git.DefaultVersions.ExternalSecrets,
		},
		RenovateOperator: {"ghcr.io/mogenius/renovate-operator:" + git.DefaultVersions.RenovateOperator},
	}[name]
	if got := images(m.Objects); !reflect.DeepEqual(got, want) {
		t.Errorf("the chart runs %v, want %v", got, want)
	}
	for _, o := range append(append([]*unstructured.Unstructured{}, m.PreInstall...), m.Objects...) {
		if ns := o.GetNamespace(); ns != "" && ns != Releases[name].Namespace {
			t.Errorf("%s %s is in namespace %s", o.GetKind(), o.GetName(), ns)
		}
		if o.GetKind() == "PodDisruptionBudget" {
			t.Errorf("PodDisruptionBudget %s would block drains of its only replica", o.GetName())
		}
	}
}

// checkImageUpdater checks Image Updater's chart runs only the release
// pivot pins, in the controller and the init container that imports the
// bot's signing key, all in Argo CD's namespace, and that the controller's
// gpg and git find the keyring and the forge's CA.
func checkImageUpdater(t *testing.T, m *Manifests) {
	t.Helper()
	want := []string{"quay.io/argoprojlabs/argocd-image-updater:" + git.DefaultVersions.ImageUpdater}
	if got := images(m.Objects); !reflect.DeepEqual(got, want) {
		t.Errorf("the chart runs %v, want %v", got, want)
	}
	var deployments int
	for _, o := range append(append([]*unstructured.Unstructured{}, m.PreInstall...), m.Objects...) {
		if ns := o.GetNamespace(); ns != "" && ns != Releases[ImageUpdater].Namespace {
			t.Errorf("%s %s is in namespace %s", o.GetKind(), o.GetName(), ns)
		}
		if o.GetKind() != kindDeployment {
			continue
		}
		deployments++
		containers, _, _ := unstructured.NestedSlice(o.Object, "spec", "template", "spec", "containers")
		inits, _, _ := unstructured.NestedSlice(o.Object, "spec", "template", "spec", "initContainers")
		if len(containers) != 1 || len(inits) != 1 {
			t.Fatalf("%d containers and %d init containers, want 1 and 1", len(containers), len(inits))
		}
		for _, c := range []interface{}{containers[0], inits[0]} {
			c := c.(map[string]interface{})
			env := map[string]string{}
			list, _, _ := unstructured.NestedSlice(c, "env")
			for _, e := range list {
				e := e.(map[string]interface{})
				v, _ := e["value"].(string)
				env[e["name"].(string)] = v
			}
			if env["GNUPGHOME"] != "/app/gnupg" {
				t.Errorf("container %s: GNUPGHOME is %q", c["name"], env["GNUPGHOME"])
			}
			mounts := map[string]string{}
			list, _, _ = unstructured.NestedSlice(c, "volumeMounts")
			for _, v := range list {
				v := v.(map[string]interface{})
				mounts[v["mountPath"].(string)] = v["name"].(string)
			}
			if mounts["/app/gnupg"] != "gnupg" {
				t.Errorf("container %s doesn't mount the keyring at /app/gnupg: %v", c["name"], mounts)
			}
		}
	}
	if deployments != 1 {
		t.Errorf("%d Deployments, want 1", deployments)
	}
}

// checkGatekeeper checks Gatekeeper's chart runs only the release pivot
// pins, with none of the hook Jobs pivot's values turn off, no mutation
// webhook, and a PodDisruptionBudget that doesn't block drains.
func checkGatekeeper(t *testing.T, m *Manifests) {
	t.Helper()
	img := "openpolicyagent/gatekeeper:" + git.DefaultVersions.Gatekeeper
	if got, want := images(m.Objects), []string{img}; !reflect.DeepEqual(got, want) {
		t.Errorf("the chart runs %v, want %v", got, want)
	}
	if hooks := len(m.PreInstall) + len(m.PostInstall) + len(m.UpgradeOnly); hooks != 0 {
		t.Errorf("the chart has %d hooks, which Argo CD would run on every sync", hooks)
	}
	ns := Releases[Gatekeeper].Namespace
	webhooks := 0
	for _, o := range m.Objects {
		if n := o.GetNamespace(); n != "" && n != ns {
			t.Errorf("%s %s is in namespace %s", o.GetKind(), o.GetName(), n)
		}
		switch o.GetKind() {
		case "MutatingWebhookConfiguration":
			t.Errorf("mutation is on: %s", o.GetName())
		case "ValidatingWebhookConfiguration":
			webhooks++
		case "PodDisruptionBudget":
			if v, _, _ := unstructured.NestedFieldNoCopy(o.Object, "spec", "minAvailable"); v != int64(0) {
				t.Errorf("PodDisruptionBudget %s has minAvailable %v, which would block drains of its only replica", o.GetName(), v)
			}
		case kindDeployment:
			containers, _, _ := unstructured.NestedSlice(o.Object, "spec", "template", "spec", "containers")
			for _, c := range containers {
				args, _, _ := unstructured.NestedStringSlice(c.(map[string]interface{}), "args")
				for _, a := range args {
					if a == "--enable-external-data=true" {
						t.Errorf("%s runs with external data", o.GetName())
					}
				}
			}
		}
	}
	if webhooks != 1 {
		t.Errorf("%d validating webhook configurations, want 1", webhooks)
	}
}

// checkExternalDNS checks external-dns's chart runs the release pivot pins,
// with pivot's policy, all in its own namespace but for its ClusterRole.
func checkExternalDNS(t *testing.T, m *Manifests) {
	t.Helper()
	if got, want := images(m.Objects), []string{"registry.k8s.io/external-dns/external-dns:" + git.DefaultVersions.ExternalDNS}; !reflect.DeepEqual(got, want) {
		t.Errorf("the chart runs %v, want %v", got, want)
	}
	found := false
	for _, o := range m.Objects {
		if ns := o.GetNamespace(); ns != "" && ns != Releases[ExternalDNS].Namespace {
			t.Errorf("%s %s is in namespace %s", o.GetKind(), o.GetName(), ns)
		}
		if o.GetKind() != kindDeployment {
			continue
		}
		containers, _, _ := unstructured.NestedSlice(o.Object, "spec", "template", "spec", "containers")
		for _, c := range containers {
			args, _, _ := unstructured.NestedStringSlice(c.(map[string]interface{}), "args")
			for _, a := range args {
				found = found || a == "--policy=upsert-only"
			}
		}
	}
	if !found {
		t.Error("external-dns doesn't run with --policy=upsert-only")
	}
}

func checkPrincipal(t *testing.T, m *Manifests) {
	t.Helper()
	if got, want := images(m.Objects), []string{"quay.io/argoprojlabs/argocd-agent:" + git.DefaultVersions.ArgoCDAgent}; !reflect.DeepEqual(got, want) {
		t.Errorf("the chart runs %v, want %v", got, want)
	}
	params := map[string]string{}
	for _, o := range m.Objects {
		if ns := o.GetNamespace(); ns != "" && ns != Releases[ArgoCDAgent].Namespace {
			t.Errorf("%s %s is in namespace %s, not the release's", o.GetKind(), o.GetName(), ns)
		}
		if o.GetKind() == "ConfigMap" {
			params, _, _ = unstructured.NestedStringMap(o.Object, "data")
		}
	}
	for key, want := range map[string]string{
		"principal.listen.host":                          "",
		"principal.auth":                                 "mtls:subject:^CN=([^,]+)$",
		"principal.allowed-namespaces":                   "*",
		"principal.tls.secret-name":                      "argocd-agent-principal-tls",
		"principal.tls.server.root-ca-secret-name":       "argocd-agent-principal-tls",
		"principal.tls.server.allow-generate":            "false",
		"principal.tls.insecure-plaintext":               "false",
		"principal.jwt.allow-generate":                   "false",
		"principal.jwt.secret-name":                      "argocd-agent-jwt",
		"principal.resource-proxy.secret-name":           "argocd-agent-resource-proxy-tls",
		"principal.resource-proxy.ca.secret-name":        "argocd-agent-proxy-ca",
		"principal.self-registration.enabled":            "true",
		"principal.self-registration.client-cert-secret": "argocd-agent-proxy-client",
	} {
		if got, ok := params[key]; !ok || got != want {
			t.Errorf("%s = %q (set: %v), want %q", key, got, ok, want)
		}
	}
}

// The principal refuses an agent of another version, so pivot's has to be
// the one its crucible installs on workload clusters.
func TestAgentVersionIsCrucibles(t *testing.T) {
	if os.Getenv("PIVOT_TEST_UPSTREAM") == "" {
		t.Skip("set PIVOT_TEST_UPSTREAM=1 to read crucible's agent version from GitHub")
	}
	res, err := http.Get("https://raw.githubusercontent.com/hyperspike/crucible/" +
		git.DefaultVersions.Crucible + "/hack/seed-manifests.sh")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = res.Body.Close() }()
	body, err := io.ReadAll(res.Body)
	if err != nil {
		t.Fatal(err)
	}
	if want := "\nARGOCD_AGENT_VERSION=" + git.DefaultVersions.ArgoCDAgent + "\n"; !strings.Contains(string(body), want) {
		t.Errorf("crucible %s (%s) doesn't install argocd-agent %s", git.DefaultVersions.Crucible, res.Status,
			git.DefaultVersions.ArgoCDAgent)
	}
}

func compareToRelease(t *testing.T, r Release, m *Manifests, released []*unstructured.Unstructured) {
	t.Helper()
	// cert-manager's CRDs are templates, the others' may be in crds/.
	crds := func(objs []*unstructured.Unstructured) map[string]interface{} {
		out := map[string]interface{}{}
		for _, o := range objs {
			if o.GetKind() == "CustomResourceDefinition" {
				out[o.GetName()] = o.Object["spec"]
			}
		}
		return out
	}
	want, got := crds(released), crds(m.Objects)
	for name, spec := range want {
		if !reflect.DeepEqual(got[name], spec) {
			t.Errorf("CRD %s is missing from the chart or differs from the release manifest's", name)
		}
	}
	if len(got) != len(want) {
		t.Errorf("the chart has %d CRDs, the release manifest %d", len(got), len(want))
	}

	if got, want := images(m.Objects), images(released); !reflect.DeepEqual(got, want) {
		t.Errorf("the chart runs %v, the release manifest %v", got, want)
	}

	// The pivot AppProject allows only the namespaces pivot applied to.
	for _, o := range m.Objects {
		if ns := o.GetNamespace(); ns != "" && ns != r.Namespace {
			t.Errorf("%s %s is in namespace %s, not the release's", o.GetKind(), o.GetName(), ns)
		}
		// kstatus and the dynamic client need int64, not float64.
		if o.GetKind() == kindDeployment {
			if _, ok, err := unstructured.NestedInt64(o.Object, "spec", "replicas"); ok && err != nil {
				t.Errorf("Deployment %s: %v", o.GetName(), err)
			}
		}
	}

	// Hooks become Argo CD hooks, which run on every sync. Argo CD's
	// chart had one, the Job that generated its Redis's password, which
	// pivot makes now.
	if hooks := ids(append(append([]*unstructured.Unstructured{}, m.PreInstall...), m.PostInstall...)); len(hooks) > 0 {
		t.Errorf("hooks = %v, want none", hooks)
	}
	if r.Name == "argocd" {
		checkArgoRedis(t, m)
	}
}

// checkArgoRedis checks Argo CD uses the Valkey argocd-redis, with the
// password in the Secret argocd-redis, and runs no Redis of the chart's.
func checkArgoRedis(t *testing.T, m *Manifests) {
	t.Helper()
	passwords := 0
	for _, o := range m.Objects {
		switch o.GetKind() {
		case "ConfigMap":
			if o.GetName() == "argocd-cmd-params-cm" {
				if got, _, _ := unstructured.NestedString(o.Object, "data", "redis.server"); got != "argocd-redis:6379" {
					t.Errorf("redis.server = %q, want argocd-redis:6379", got)
				}
			}
		case kindDeployment, "StatefulSet":
			if strings.Contains(o.GetName(), "redis") {
				t.Errorf("the chart runs a Redis, %s %s", o.GetKind(), o.GetName())
			}
			containers, _, _ := unstructured.NestedSlice(o.Object, "spec", "template", "spec", "containers")
			for _, c := range containers {
				env, _, _ := unstructured.NestedSlice(c.(map[string]interface{}), "env")
				for _, e := range env {
					e := e.(map[string]interface{})
					if e["name"] != "REDIS_PASSWORD" {
						continue
					}
					passwords++
					name, _, _ := unstructured.NestedString(e, "valueFrom", "secretKeyRef", "name")
					key, _, _ := unstructured.NestedString(e, "valueFrom", "secretKeyRef", "key")
					if name != "argocd-redis" || key != "redis-password" {
						t.Errorf("%s takes REDIS_PASSWORD from %s/%s, want argocd-redis/redis-password",
							o.GetName(), name, key)
					}
				}
			}
		}
	}
	if passwords == 0 {
		t.Error("no component reads REDIS_PASSWORD")
	}
}

// images are the images objs' Deployments and StatefulSets run, sorted,
// without the ones in chartImages.
func images(objs []*unstructured.Unstructured) []string {
	seen := map[string]bool{}
	for _, o := range objs {
		if o.GetKind() != kindDeployment && o.GetKind() != "StatefulSet" {
			continue
		}
		for _, field := range []string{"containers", "initContainers"} {
			containers, _, _ := unstructured.NestedSlice(o.Object, "spec", "template", "spec", field)
			for _, c := range containers {
				image, _, _ := unstructured.NestedString(c.(map[string]interface{}), "image")
				_, repo, _ := strings.Cut(image, "/")
				if repo, _, _ = strings.Cut(repo, ":"); !chartImages[repo] {
					seen[image] = true
				}
			}
		}
	}
	out := make([]string, 0, len(seen))
	for image := range seen {
		out = append(out, image)
	}
	sort.Strings(out)
	return out
}

func download(t *testing.T, url string) []*unstructured.Unstructured {
	t.Helper()
	res, err := http.Get(url)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = res.Body.Close() }()
	body, err := io.ReadAll(res.Body)
	if err != nil {
		t.Fatal(err)
	}
	if res.StatusCode != http.StatusOK {
		t.Fatalf("GET %s: %s", url, res.Status)
	}
	var objs []*unstructured.Unstructured
	for _, doc := range splitManifests(string(body)) {
		if objs, err = appendObject(objs, url, doc); err != nil {
			t.Fatal(err)
		}
	}
	return objs
}
