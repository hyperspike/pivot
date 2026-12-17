package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/spf13/viper"
	"go.uber.org/zap"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"hyperspike.io/pivot/internal/chart"
	"hyperspike.io/pivot/internal/git"
	"hyperspike.io/pivot/internal/kubernetes"
)

func TestChartApps(t *testing.T) {
	charts := map[string]*chart.Chart{
		chart.CloudNativePG: testChart(t, "cloudnative-pg"),
		chart.ArgoCD:        testChart(t, "argo-cd"),
	}
	apps, err := chartApps(charts)
	if err != nil {
		t.Fatal(err)
	}
	if len(apps) != 2 {
		t.Fatalf("apps = %v", apps)
	}
	// In component name order, with the release's name and namespace.
	if a := apps[0]; a.Name != "argocd" || a.Namespace != "argocd" || a.Chart != "argo-cd" {
		t.Errorf("apps[0] = %+v", a)
	}
	if a := apps[1]; a.Name != "cloudnative-pg" || a.Namespace != "cnpg-system" || a.Chart != "cloudnative-pg" {
		t.Errorf("apps[1] = %+v", a)
	}
	// Pinned to what pivot pushes.
	art, err := charts[chart.ArgoCD].Artifact()
	if err != nil {
		t.Fatal(err)
	}
	if apps[0].Digest != art.Digest.String() {
		t.Errorf("digest = %s, want %s", apps[0].Digest, art.Digest)
	}
}

// TestArgoValuesUpstream renders the pinned Argo CD chart with the values
// pivot generates, and checks they reach the ConfigMaps Argo CD reads.
func TestArgoValuesUpstream(t *testing.T) {
	if os.Getenv("PIVOT_TEST_UPSTREAM") == "" {
		t.Skip("set PIVOT_TEST_UPSTREAM=1 to render the pinned Argo CD chart from upstream")
	}
	sources, err := chart.Sources()
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	c, err := chart.PullPinned(ctx, sources[chart.ArgoCD], chart.DefaultPins[chart.ArgoCD])
	if err != nil {
		t.Fatal(err)
	}
	ca := "-----BEGIN CERTIFICATE-----\nabc\n-----END CERTIFICATE-----\n"
	key := kubernetes.GPGKey{ID: "1234567890123456", Public: []byte("-----BEGIN PGP PUBLIC KEY BLOCK-----\nk\n")}
	values, err := argoValues(kubernetes.ArgoSettings{
		ArgoHost:      "argocd.example.com",
		GiteaHost:     "git.example.com",
		InClusterHost: "gitea.pivot.svc",
		CA:            []byte(ca),
		Keys:          []kubernetes.GPGKey{key},
	})
	if err != nil {
		t.Fatal(err)
	}
	m, err := c.Render(ctx, chart.Releases[chart.ArgoCD], chart.Cluster{KubeVersion: kubernetes.DryRunKubeVersion}, values)
	if err != nil {
		t.Fatal(err)
	}
	data := func(name string) map[string]string {
		for _, o := range m.Objects {
			if o.GetKind() == "ConfigMap" && o.GetName() == name {
				d, _, _ := unstructured.NestedStringMap(o.Object, "data")
				return d
			}
		}
		t.Fatalf("no ConfigMap %s", name)
		return nil
	}
	cm := data("argocd-cm")
	if cm["url"] != "https://argocd.example.com" {
		t.Errorf("argocd-cm url = %q", cm["url"])
	}
	if cm["oidc.config"] == "" {
		t.Error("argocd-cm has no oidc.config")
	}
	if rbac := data("argocd-rbac-cm"); rbac["scopes"] != "[groups]" || rbac["policy.csv"] == "" {
		t.Errorf("argocd-rbac-cm = %v", rbac)
	}
	if tls := data("argocd-tls-certs-cm"); tls["gitea.pivot.svc"] != ca || tls["git.example.com"] != ca {
		t.Errorf("argocd-tls-certs-cm = %v", tls)
	}
	if gpg := data("argocd-gpg-keys-cm"); gpg[key.ID] != string(key.Public) {
		t.Errorf("argocd-gpg-keys-cm = %v", gpg)
	}
}

// A hub gets the argocd-agent CA in Argo CD's directory, and crucible in
// its own, with its values and README row. A dry run has no chart to
// render, so it only commits.
func TestInstallCrucible(t *testing.T) {
	ctx := context.Background()
	log := zap.NewNop().Sugar()
	dir := filepath.Join(t.TempDir(), "infra")
	v := git.DefaultVersions
	repo, err := git.CreateRepo(ctx, log, dir, v)
	if err != nil {
		t.Fatal(err)
	}
	k8s, err := kubernetes.NewK8s(ctx, log, "", "", true)
	if err != nil {
		t.Fatal(err)
	}
	in := &installer{log: log, k8s: k8s, repo: repo, charts: map[string]*chart.Chart{}, dryRun: true}
	argoValues, err := chart.Releases[chart.ArgoCD].Values()
	if err != nil {
		t.Fatal(err)
	}
	if err := in.install(ctx, chart.ArgoCD, argoValues); err != nil {
		t.Fatal(err)
	}
	if err := installCrucible(ctx, in, "agents.example.com"); err != nil {
		t.Fatal(err)
	}

	read := func(path string) string {
		t.Helper()
		b, err := os.ReadFile(filepath.Join(dir, path))
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	if k := read("argocd/kustomization.yaml"); !strings.Contains(k, "argocd-agent-ca.yaml") {
		t.Errorf("argocd/kustomization.yaml doesn't list the agent CA:\n%s", k)
	}
	if ca := read("argocd/argocd-agent-ca.yaml"); !strings.Contains(ca, "kind: Certificate") ||
		!strings.Contains(ca, "isCA: true") || !strings.Contains(ca, "name: pivot-ca") {
		t.Errorf("argocd-agent-ca.yaml isn't a CA issued by the pivot CA:\n%s", ca)
	}
	// The principal shares Argo CD's namespace, which only Argo CD's
	// directory may hold.
	if k := read("argocd-agent-principal/kustomization.yaml"); !strings.Contains(k, "principal.yaml") ||
		strings.Contains(k, "namespace.yaml") {
		t.Errorf("argocd-agent-principal/kustomization.yaml:\n%s", k)
	}
	if _, err := os.Stat(filepath.Join(dir, "argocd-agent-principal", "namespace.yaml")); !os.IsNotExist(err) {
		t.Errorf("argocd-agent-principal has a namespace.yaml: %v", err)
	}
	if p := read("argocd-agent-principal/principal.yaml"); !strings.Contains(p, "agents.example.com") ||
		strings.Contains(p, "PRIVATE KEY") {
		t.Errorf("principal.yaml isn't for the agent host, or holds a key:\n%s", p)
	}
	if v := read("argocd-agent-principal/values.yaml"); !strings.Contains(v, git.DefaultVersions.ArgoCDAgent) {
		t.Errorf("the principal's values don't set its release:\n%s", v)
	}
	want, err := chart.Releases[chart.Crucible].Values()
	if err != nil {
		t.Fatal(err)
	}
	if got := read("crucible/values.yaml"); got != string(want) {
		t.Errorf("crucible/values.yaml = %q, want pivot's values", got)
	}
	if k := read("crucible/kustomization.yaml"); !strings.Contains(k, "crucible-system") {
		t.Errorf("crucible/kustomization.yaml isn't for crucible-system:\n%s", k)
	}
	if !strings.Contains(read("README.md"), "[crucible](https://github.com/hyperspike/crucible)") {
		t.Error("README.md doesn't list crucible")
	}
}

// Without --crucible, pivot neither pulls nor installs crucible.
func TestCrucibleOptional(t *testing.T) {
	v, err := git.Versions{}.Resolve()
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := componentVersions(v)[chart.Crucible]; ok {
		t.Error("crucible is a component without --crucible")
	}
	pins, _ := pinnedCharts(v)
	if _, ok := pins[chart.Crucible]; ok {
		t.Error("crucible's chart is pulled without --crucible")
	}
	if _, ok := pins[chart.ArgoCDAgent]; ok {
		t.Error("argocd-agent's chart is pulled without --crucible")
	}
	v.Crucible = git.DefaultVersions.Crucible
	if pins, _ := pinnedCharts(v); pins[chart.Crucible] != chart.DefaultPins[chart.Crucible] {
		t.Error("crucible's pinned chart isn't pulled with --crucible")
	}
}

func TestCrucibleVersion(t *testing.T) {
	t.Cleanup(viper.Reset)
	if got := agentVersion(); got != "" {
		t.Errorf("argocd-agent without --crucible: %q, want none", got)
	}
	viper.Set("PIVOT_CRUCIBLE_VERSION", "v0.2.0")
	if got := crucibleVersion(); got != "" {
		t.Errorf("without --crucible: %q, want none", got)
	}
	viper.Set("PIVOT_CRUCIBLE", true)
	if got := crucibleVersion(); got != "v0.2.0" {
		t.Errorf("with --crucible-version: %q", got)
	}
	viper.Set("PIVOT_CRUCIBLE_VERSION", "")
	if got := crucibleVersion(); got != git.DefaultVersions.Crucible {
		t.Errorf("with --crucible: %q, want %s", got, git.DefaultVersions.Crucible)
	}
	if got := agentVersion(); got != git.DefaultVersions.ArgoCDAgent {
		t.Errorf("argocd-agent with --crucible: %q, want %s", got, git.DefaultVersions.ArgoCDAgent)
	}
	// The chart's appVersion is another release than the one it installs.
	if pins, unpinned := pinnedCharts(git.DefaultVersions); len(unpinned) != 0 || pins[chart.ArgoCDAgent].Version == "" {
		t.Errorf("a hub's charts aren't all pinned: %v", unpinned)
	}
}
