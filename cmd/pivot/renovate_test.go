package main

import (
	"context"
	"os"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"hyperspike.io/pivot/internal/chart"
	"hyperspike.io/pivot/internal/kubernetes"
)

func TestCheckRenovateHost(t *testing.T) {
	for host, ok := range map[string]bool{
		"renovate.local.net":     true,
		"":                       false,
		"git.local.net":          false,
		"git.local.net:8443":     false,
		"argocd.local.net":       false,
		"renovate.git.local.net": true,
	} {
		if err := checkRenovateHost(host, "git.local.net", "argocd.local.net"); (err == nil) != ok {
			t.Errorf("%q: %v", host, err)
		}
	}
}

// The pinned chart renders with the values pivot run gives it, with every
// Secret it reads one that pivot or forge-operator makes, no cluster-wide
// access, and no environment variable set twice, which a server-side apply
// refuses.
func TestRenovateChartUpstream(t *testing.T) {
	if os.Getenv("PIVOT_TEST_UPSTREAM") == "" {
		t.Skip("set PIVOT_TEST_UPSTREAM=1 to render the pinned chart from upstream")
	}
	ctx := context.Background()
	sources, err := chart.Sources()
	if err != nil {
		t.Fatal(err)
	}
	c, err := chart.PullPinned(ctx, sources[chart.RenovateOperator], chart.DefaultPins[chart.RenovateOperator])
	if err != nil {
		t.Fatal(err)
	}
	r := chart.Releases[chart.RenovateOperator]
	s := kubernetes.Renovate{Host: "renovate.local.net", Remote: "git.local.net", Forge: kubernetes.Forgejo,
		CA: []byte("CA")}
	values, err := r.ValuesWith(s.Settings("client-id"))
	if err != nil {
		t.Fatal(err)
	}
	m, err := c.Render(ctx, r, chart.Cluster{KubeVersion: "v1.34.0"}, values)
	if err != nil {
		t.Fatal(err)
	}
	if n := len(m.PreInstall) + len(m.PostInstall) + len(m.UpgradeOnly); n != 0 {
		t.Errorf("%d hooks, which Argo CD would run on every sync", n)
	}
	kinds := map[string]int{}
	for _, o := range m.Objects {
		kinds[o.GetKind()]++
		if o.GetKind() != "Deployment" {
			continue
		}
		containers, _, _ := unstructured.NestedSlice(o.Object, "spec", "template", "spec", "containers")
		env, _, _ := unstructured.NestedSlice(containers[0].(map[string]interface{}), "env")
		seen := map[string]bool{}
		for _, e := range env {
			e := e.(map[string]interface{})
			name := e["name"].(string)
			if seen[name] {
				t.Errorf("%s is set twice", name)
			}
			seen[name] = true
			secret, ok, _ := unstructured.NestedString(e, "valueFrom", "secretKeyRef", "name")
			if ok && secret != "renovate-valkey" && secret != "renovate-oauth" {
				t.Errorf("%s is from Secret %s", name, secret)
			}
		}
		for _, name := range []string{"OIDC_SESSION_SECRET", "OIDC_CA_CERT_PATH", "VALKEY_PASSWORD", "WATCH_NAMESPACE"} {
			if !seen[name] {
				t.Errorf("no %s", name)
			}
		}
	}
	if kinds["ClusterRole"]+kinds["ClusterRoleBinding"] != 0 {
		t.Errorf("cluster-wide access: %v", kinds)
	}
	if kinds["CustomResourceDefinition"] != 5 || kinds["Ingress"] != 1 || kinds["Deployment"] != 1 {
		t.Errorf("kinds %v", kinds)
	}
}
