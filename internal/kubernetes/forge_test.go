package kubernetes

import (
	"strings"
	"testing"

	goyaml "gopkg.in/yaml.v2"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
)

func TestParseForge(t *testing.T) {
	for in, want := range map[string]Forge{"forgejo": Forgejo, "gitea": Gitea, "hagane": Hagane} {
		if got, err := ParseForge(in); err != nil || got != want {
			t.Errorf("ParseForge(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
	for _, in := range []string{"", "Forgejo", "gogs"} {
		if _, err := ParseForge(in); err == nil {
			t.Errorf("ParseForge(%q) succeeded", in)
		}
	}
	if Forges[0] != Forgejo {
		t.Errorf("default forge = %q, want forgejo", Forges[0])
	}
}

// The Forge's image is what tells forge-operator which forge to run. Its
// name is the forge's, and it has ForgeLabel, which pivot's other commands
// find it by.
func TestCreateGiteaImage(t *testing.T) {
	for forge, want := range map[Forge]string{Forgejo: ForgejoImage, Gitea: ""} {
		k := dryK8s(t)
		if err := k.UseForge(forge.Name()); err != nil {
			t.Fatal(err)
		}
		if err := k.CreateGitea(forge, "pivot", "p", "r", "git.local.net", false); err != nil {
			t.Fatal(err)
		}
		obj := k.list[GITEA][0]
		if obj.GetKind() != "Forge" || obj.GetName() != string(forge) {
			t.Fatalf("%s: first object is %s/%s, want Forge/%s", forge, obj.GetKind(), obj.GetName(), forge)
		}
		if obj.GetLabels()[ForgeLabel] != forgeLabelValue {
			t.Errorf("%s: labels = %v, want %s", forge, obj.GetLabels(), ForgeLabel)
		}
		img, found, _ := unstructured.NestedString(obj.Object, SPEC, "image")
		if img != want || found != (want != "") {
			t.Errorf("%s: spec.image = %q (set: %v), want %q", forge, img, found, want)
		}
	}
}

// Everything that points at the Forge follows its name: the forge's users,
// orgs and OAuthApps, the workload Ingress, Argo CD's repo and chart URLs,
// and the Application of its directory. A Gitea bootstrap looks as it did.
func TestForgeNameReferences(t *testing.T) {
	for _, forge := range []Forge{Forgejo, Gitea} {
		name := forge.Name()
		k := dryK8s(t)
		if err := k.UseForge(name); err != nil {
			t.Fatal(err)
		}
		if err := k.CreateGitea(forge, "pivot", "p", "r", "git.local.net", false); err != nil {
			t.Fatal(err)
		}
		if err := k.CreateWorkloadGit(WorkloadGit{Host: "workloads.local.net"}, "pivot", "r", nil); err != nil {
			t.Fatal(err)
		}
		if err := k.CreateArgoSSO("argocd.local.net"); err != nil {
			t.Fatal(err)
		}
		for _, o := range append(append([]*unstructured.Unstructured{}, k.list[GITEA]...), k.list[sso]...) {
			switch o.GetKind() {
			case "User", "Org", "OAuthApp":
				if got, _, _ := unstructured.NestedString(o.Object, SPEC, "instance", NAME); got != name {
					t.Errorf("%s: %s %s's instance is %q", name, o.GetKind(), o.GetName(), got)
				}
			case "Ingress":
				y, _ := goyaml.Marshal(o.Object)
				if !strings.Contains(string(y), "name: "+name+"\n") {
					t.Errorf("%s: the Ingress doesn't route to Service %s:\n%s", name, name, y)
				}
			}
		}
		host := name + ".pivot.svc"
		if k.ForgeHost() != host || k.RepoURL() != "https://git.local.net/infra/infra" ||
			k.ChartURL("argo-cd") != "oci://"+host+"/infra/argo-cd" || k.ForgePod() != name+"-0" {
			t.Errorf("%s: host %s, repo %s, chart %s, pod %s", name, k.ForgeHost(), k.RepoURL(),
				k.ChartURL("argo-cd"), k.ForgePod())
		}
		apps, _ := goyaml.Marshal(k.dirApps().Object)
		if !strings.Contains(string(apps), "path: "+name+"\n") {
			t.Errorf("%s: no Application for %s/:\n%s", name, name, apps)
		}
	}
	if ForgeFile(Forgejo.Name()) != "forgejo/forgejo.yaml" || ForgeFile(GITEA) != "gitea/gitea.yaml" {
		t.Errorf("ForgeFile: %s, %s", ForgeFile(Forgejo.Name()), ForgeFile(GITEA))
	}
}

func TestUseForgeRefusesBadNames(t *testing.T) {
	k := dryK8s(t)
	for _, name := range []string{"", "Forgejo", "a/b", "gitea."} {
		if err := k.UseForge(name); err == nil {
			t.Errorf("UseForge(%q) succeeded", name)
		}
	}
	if k.ForgeName() != GITEA {
		t.Errorf("ForgeName = %q after refusals, want the default %q", k.ForgeName(), GITEA)
	}
}

func forgeObj(name string, labeled bool) *unstructured.Unstructured {
	o := obj(forgeAPIVersion, "Forge", DefaultNamespace, name, nil)
	if labeled {
		o.SetLabels(map[string]string{ForgeLabel: forgeLabelValue})
	}
	return o
}

func TestFindForge(t *testing.T) {
	for _, tc := range []struct {
		name   string
		forges []*unstructured.Unstructured
		want   string
		err    string
	}{
		{name: "forgejo, labeled", forges: []*unstructured.Unstructured{forgeObj("forgejo", true)}, want: "forgejo"},
		{name: "gitea, labeled", forges: []*unstructured.Unstructured{forgeObj(GITEA, true)}, want: GITEA},
		// pivot v0.6.0 and earlier: gitea, with no label, whatever ran.
		{name: "v0.6.0", forges: []*unstructured.Unstructured{forgeObj(GITEA, false)}, want: GITEA},
		{name: "v0.6.0 and another", forges: []*unstructured.Unstructured{
			forgeObj(GITEA, false), forgeObj("mine", false)}, want: GITEA},
		{name: "labeled and another", forges: []*unstructured.Unstructured{
			forgeObj("forgejo", true), forgeObj(GITEA, false), forgeObj("mine", false)}, want: "forgejo"},
		{name: "one, not pivot's name", forges: []*unstructured.Unstructured{forgeObj("mine", false)}, want: "mine"},
		{name: "none", err: "no Forge in namespace pivot; pass the --namespace"},
		{name: "two labeled", forges: []*unstructured.Unstructured{forgeObj("forgejo", true), forgeObj(GITEA, true)},
			err: "more than one Forge has the label " + ForgeLabel + ": forgejo, gitea"},
		{name: "two, neither pivot's", forges: []*unstructured.Unstructured{forgeObj("a", false), forgeObj("b", false)},
			err: "more than one Forge, a, b, and none has the label"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			objs := []runtime.Object{forgeObj("elsewhere", true)}
			objs[0].(*unstructured.Unstructured).SetNamespace("other")
			for _, f := range tc.forges {
				objs = append(objs, f)
			}
			k, _ := checkK8s(t, objs...)
			got, err := k.FindForge()
			if tc.err != "" {
				if err == nil || !strings.Contains(err.Error(), tc.err) {
					t.Fatalf("got %q, %v; want an error containing %q", got, err, tc.err)
				}
				if k.ForgeName() != GITEA {
					t.Errorf("ForgeName = %q after an error", k.ForgeName())
				}
				return
			}
			if err != nil || got != tc.want || k.ForgeName() != tc.want {
				t.Errorf("got %q (ForgeName %q), %v; want %q", got, k.ForgeName(), err, tc.want)
			}
		})
	}
}

func TestArgoSignInNamesTheForge(t *testing.T) {
	for forge, want := range map[Forge]string{Forgejo: "Forgejo", Gitea: "Gitea"} {
		v, err := ArgoSettings{ArgoHost: "a", GiteaHost: "g", InClusterHost: "i", Forge: forge}.Values()
		if err != nil {
			t.Fatal(err)
		}
		cfg := oidcConfig{}
		oidc := v["configs"].(map[string]interface{})["cm"].(map[string]interface{})["oidc.config"].(string)
		if err := goyaml.Unmarshal([]byte(oidc), &cfg); err != nil {
			t.Fatal(err)
		}
		if cfg.Name != want {
			t.Errorf("%s: oidc.config name = %q, want %q", forge, cfg.Name, want)
		}
	}
}

// What ForgejoUpgrade says of tags it can't compare and of images that
// aren't Forgejo's own.
const (
	notWhole    = "isn't a whole release"
	notOfficial = "isn't the official image"
)

func TestForgejoUpgrade(t *testing.T) {
	const repo = "codeberg.org/forgejo/forgejo:"
	for image, want := range map[string]struct{ to, note string }{
		// Older official releases move to the pinned one, in their variant.
		repo + "11.0.1":          {to: ForgejoImage},
		repo + "16.2.0-rootless": {to: ForgejoImage + "-rootless"},
		repo + "17.0.2":          {to: ForgejoImage},
		repo + "17.0.3":          {to: ForgejoImage},
		repo + "17.0.4":          {to: ForgejoImage},
		// Up to date, or newer: left.
		repo + "17.0.5":          {note: "up to date"},
		repo + "17.0.5-rootless": {note: "up to date"},
		repo + "17.0.6":          {note: "not downgraded"},
		repo + "18.0.0-rootless": {note: "not downgraded"},
		// Gitea, which forge-operator upgrades.
		"": {note: "runs Gitea"},
		// Tags that aren't a whole release.
		repo + "17":                {note: notWhole},
		repo + "17.0":              {note: notWhole},
		repo + "latest":            {note: notWhole},
		repo + "11.0.1-rootless-x": {note: notWhole},
		repo + "v11.0.1":           {note: notWhole},
		// Mirrors, other registries, digests, and other forges.
		repo + "11.0.1@sha256:0000000000000000000000000000000000000000000000000000000000000000": {note: notOfficial},
		"codeberg.org/forgejo/forgejo@sha256:0000000000000000000000000000000000000000000000000000000000000000": {
			note: notOfficial},
		"codeberg.org/forgejo/forgejo":                             {note: notOfficial},
		"registry.example.com/codeberg.org/forgejo/forgejo:11.0.1": {note: notOfficial},
		"registry.example.com/forgejo/forgejo:11.0.1":              {note: notOfficial},
		"data.forgejo.org/forgejo/forgejo:11.0.1":                  {note: notOfficial},
		"codeberg.org/forgejo-experimental/forgejo:11.0.1":         {note: notOfficial},
		"docker.gitea.com/gitea:1.22.0":                            {note: notOfficial},
		"gitea/gitea:1.22.0-rootless":                              {note: notOfficial},
	} {
		to, note := ForgejoUpgrade(image)
		if to != want.to || !strings.Contains(note, want.note) || (to == "") == (note == "") {
			t.Errorf("ForgejoUpgrade(%q) = %q, %q; want %q, a note with %q", image, to, note, want.to, want.note)
		}
		// Never another forge, or another registry.
		if to != "" && !strings.HasPrefix(to, repo) {
			t.Errorf("ForgejoUpgrade(%q) = %q, not the official Forgejo image", image, to)
		}
	}
}
