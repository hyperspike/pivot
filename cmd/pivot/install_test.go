package main

import (
	"context"
	"os"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"hyperspike.io/pivot/internal/chart"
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
