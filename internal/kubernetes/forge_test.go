package kubernetes

import (
	"testing"

	goyaml "gopkg.in/yaml.v2"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

func TestParseForge(t *testing.T) {
	for in, want := range map[string]Forge{"forgejo": Forgejo, "gitea": Gitea} {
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

// The Forge's image is what tells forge-operator which forge to run, and
// its name is what pivot's other commands find it by, so it's gitea for
// both.
func TestCreateGiteaImage(t *testing.T) {
	for forge, want := range map[Forge]string{Forgejo: ForgejoImage, Gitea: ""} {
		k := dryK8s(t)
		if err := k.CreateGitea(forge, "pivot", "p", "r", "git.local.net", false); err != nil {
			t.Fatal(err)
		}
		obj := k.list[GITEA][0]
		if obj.GetKind() != "Forge" || obj.GetName() != GITEA {
			t.Fatalf("%s: first object is %s/%s, want Forge/%s", forge, obj.GetKind(), obj.GetName(), GITEA)
		}
		img, found, _ := unstructured.NestedString(obj.Object, SPEC, "image")
		if img != want || found != (want != "") {
			t.Errorf("%s: spec.image = %q (set: %v), want %q", forge, img, found, want)
		}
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
