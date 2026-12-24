package chart

import (
	"bytes"
	"context"
	"embed"
	"errors"
	"fmt"
	"path"
	"sort"
	"strings"

	"helm.sh/helm/v4/pkg/chart/common"
	"helm.sh/helm/v4/pkg/chart/common/util"
	"helm.sh/helm/v4/pkg/chart/v2/loader"
	chartutil "helm.sh/helm/v4/pkg/chart/v2/util"
	"helm.sh/helm/v4/pkg/engine"
	release "helm.sh/helm/v4/pkg/release/v1"
	releaseutil "helm.sh/helm/v4/pkg/release/v1/util"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/yaml"
)

// Release is how pivot installs a component's chart. Argo CD has to render
// the chart with the same release name, namespace and values, or its first
// sync changes what pivot applied.
type Release struct {
	// Name is the Helm release name. It's also the component's directory in
	// the infra repo and its Argo CD Application, whose name is Argo CD's
	// default release name.
	Name string
	// Namespace is the namespace the chart is installed in.
	Namespace string
	// NamespaceLabels are labels the namespace needs, which pivot sets on
	// the Namespace it commits in the component's directory.
	NamespaceLabels map[string]string
}

// Releases are the components' releases, by the name pivot calls the
// component.
var Releases = map[string]Release{
	ArgoCD:         {Name: "argocd", Namespace: "argocd"},
	CertManager:    {Name: CertManager, Namespace: CertManager},
	CloudNativePG:  {Name: CloudNativePG, Namespace: "cnpg-system"},
	ValkeyOperator: {Name: ValkeyOperator, Namespace: ValkeyOperator},
	ForgeOperator:  {Name: ForgeOperator, Namespace: ForgeOperator},
	// The hub's Identity for crucible-operator binds its ServiceAccount,
	// crucible-system/crucible-controller-manager, which this release name
	// and namespace give it.
	Crucible: {Name: Crucible, Namespace: "crucible-system"},
	// The principal works on Argo CD's objects, in Argo CD's namespace.
	ArgoCDAgent: {Name: ArgoCDAgent, Namespace: "argocd"},
	// Image Updater reads the Applications, and the Secrets its
	// ImageUpdaters name, in its own namespace: Argo CD's.
	ImageUpdater: {Name: ImageUpdater, Namespace: "argocd"},
	ExternalDNS:  {Name: ExternalDNS, Namespace: ExternalDNS},
	// On its own: it may read and change every Secret in its namespace.
	RenovateOperator: {Name: RenovateOperator, Namespace: RenovateOperator},
	// vault-operator runs OpenBao in its own namespace, and the directory,
	// Application and namespace are named for what it runs.
	VaultOperator:   {Name: "openbao", Namespace: "openbao"},
	ExternalSecrets: {Name: ExternalSecrets, Namespace: ExternalSecrets},
	// Gatekeeper's own namespace has to be exempt from its webhook, which
	// --exempt-namespace allows only for the namespace it's installed in.
	Gatekeeper: {Name: Gatekeeper, Namespace: "gatekeeper-system", NamespaceLabels: map[string]string{
		"admission.gatekeeper.sh/ignore": "no-self-managing",
		// What the chart's post-install hook would label it with.
		"pod-security.kubernetes.io/enforce": "restricted",
		"pod-security.kubernetes.io/warn":    "restricted",
		"pod-security.kubernetes.io/audit":   "restricted",
	}},
}

//go:embed values/*.yaml
var values embed.FS

// Values is the values file pivot installs the release with.
func (r Release) Values() ([]byte, error) {
	return values.ReadFile("values/" + r.Name + ".yaml")
}

// ValuesWith is the values file pivot installs the release with and
// commits to the infra repo: Values, then settings, the values pivot
// generates for the cluster, under a comment that says so. Neither may set
// a top-level key the other does, so the file reads the same way to every
// YAML parser, and a later run can regenerate settings without touching
// the rest.
func (r Release) ValuesWith(settings map[string]interface{}) ([]byte, error) {
	base, err := r.Values()
	if err != nil {
		return nil, err
	}
	if len(settings) == 0 {
		return base, nil
	}
	keys := map[string]interface{}{}
	if err := yaml.Unmarshal(base, &keys); err != nil {
		return nil, fmt.Errorf("release %s values: %w", r.Name, err)
	}
	for k := range settings {
		if _, ok := keys[k]; ok {
			return nil, fmt.Errorf("release %s: pivot's values set %q, which it generates", r.Name, k)
		}
	}
	gen, err := yaml.Marshal(settings)
	if err != nil {
		return nil, fmt.Errorf("release %s values: %w", r.Name, err)
	}
	prefix, err := r.SettingsPrefix()
	if err != nil {
		return nil, err
	}
	return append(prefix, gen...), nil
}

// SettingsPrefix is what ValuesWith writes before the settings it adds:
// pivot's values for r, then SettingsComment.
func (r Release) SettingsPrefix() ([]byte, error) {
	base, err := r.Values()
	if err != nil {
		return nil, err
	}
	keys := map[string]interface{}{}
	if err := yaml.Unmarshal(base, &keys); err != nil {
		return nil, fmt.Errorf("release %s values: %w", r.Name, err)
	}
	text := string(base)
	if len(keys) == 0 {
		// Only comments, and maybe "{}", which can't be followed by keys.
		text = comments(text)
	}
	return []byte(strings.TrimRight(text, "\n") + "\n\n" + SettingsComment), nil
}

// SettingsComment starts the values ValuesWith adds for the cluster.
const SettingsComment = "# Set by pivot run for this cluster.\n"

// comments returns only the comment lines of a YAML file.
func comments(s string) string {
	var b strings.Builder
	for _, line := range strings.Split(s, "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), "#") {
			b.WriteString(line + "\n")
		}
	}
	return b.String()
}

// Cluster is what a chart's templates may ask about the cluster.
type Cluster struct {
	// KubeVersion is the API server's version, e.g. "v1.38.0". It's
	// required: Helm's fallback depends on how the binary was built.
	KubeVersion string
	// APIVersions are the group versions, and "group/version/Kind"s, the
	// cluster serves besides Kubernetes' own.
	APIVersions []string
}

// Manifests are a rendered chart's objects, in the order to apply them.
// Namespaced objects whose template gives no namespace are left without
// one: they belong in the release's.
type Manifests struct {
	// PreInstall are the pre-install hooks. Any Jobs among them have to
	// complete before Objects are applied.
	PreInstall []*unstructured.Unstructured
	// Objects are the CRDs and everything else that isn't a hook.
	Objects []*unstructured.Unstructured
	// PostInstall are the post-install hooks, for once Objects are ready.
	PostInstall []*unstructured.Unstructured
	// UpgradeOnly are the hooks that run on pre-upgrade or post-upgrade,
	// but on neither install event. Installing doesn't apply them; Argo CD
	// runs them as PreSync and PostSync hooks on every sync, so whatever
	// lets it sync the chart must allow them too.
	UpgradeOnly []*unstructured.Unstructured
}

// Render renders the chart as r with vals, a values file, the way `helm
// template --include-crds` does and so Argo CD too. Templates can't read
// the cluster (lookup finds nothing) or resolve host names.
//
// It uses Helm's template engine rather than its install action, which
// would bring in Helm's release storage and Kubernetes clients.
func (c *Chart) Render(ctx context.Context, r Release, cluster Cluster, vals []byte) (*Manifests, error) {
	m, err := c.render(ctx, r, cluster, vals)
	if err != nil {
		return nil, fmt.Errorf("rendering chart %s %s: %w", c.Name, c.Version, err)
	}
	return m, nil
}

func (c *Chart) render(ctx context.Context, r Release, cluster Cluster, vals []byte) (*Manifests, error) {
	if err := chartutil.ValidateReleaseName(r.Name); err != nil {
		return nil, err
	}
	if r.Namespace == "" {
		return nil, errors.New("the release has no namespace")
	}
	ch, err := loader.LoadArchive(bytes.NewReader(c.Archive))
	if err != nil {
		return nil, err
	}
	kube, err := common.ParseKubeVersion(cluster.KubeVersion)
	if err != nil {
		return nil, fmt.Errorf("cluster version %q: %w", cluster.KubeVersion, err)
	}
	caps := common.DefaultCapabilities.Copy()
	caps.KubeVersion = *kube
	// A new slice: Copy shares the default one.
	caps.APIVersions = append(append(common.VersionSet{}, caps.APIVersions...), cluster.APIVersions...)
	if want := ch.Metadata.KubeVersion; want != "" && !chartutil.IsCompatibleRange(want, caps.KubeVersion.String()) {
		return nil, fmt.Errorf("the chart needs Kubernetes %s, and the cluster runs %s", want, caps.KubeVersion.Version)
	}

	v, err := loader.LoadValues(bytes.NewReader(vals))
	if err != nil {
		return nil, fmt.Errorf("reading the values: %w", err)
	}
	// Drops the subcharts the values turn off.
	if err := chartutil.ProcessDependencies(ch, v); err != nil {
		return nil, err
	}
	top, err := util.ToRenderValues(ch, v, common.ReleaseOptions{
		Name: r.Name, Namespace: r.Namespace, Revision: 1, IsInstall: true,
	}, caps)
	if err != nil {
		return nil, err
	}
	files, err := engine.Engine{}.RenderWithContext(ctx, ch, top)
	if err != nil {
		return nil, err
	}
	for name := range files {
		if path.Base(name) == "NOTES.txt" {
			delete(files, name)
		}
	}
	hooks, manifests, err := releaseutil.SortManifests(files, nil, releaseutil.InstallOrder)
	if err != nil {
		return nil, err
	}

	out := &Manifests{}
	for _, crd := range ch.CRDObjects() {
		for _, doc := range splitManifests(string(crd.File.Data)) {
			if out.Objects, err = appendObject(out.Objects, crd.Filename, doc); err != nil {
				return nil, err
			}
		}
	}
	for _, m := range manifests {
		if out.Objects, err = appendObject(out.Objects, m.Name, m.Content); err != nil {
			return nil, err
		}
	}
	// SortManifests orders hooks by kind; Helm runs them by weight first.
	sort.SliceStable(hooks, func(i, j int) bool { return hooks[i].Weight < hooks[j].Weight })
	for _, h := range hooks {
		// A hook can run on several events. The others are for deletes,
		// rollbacks and tests.
		var install, upgrade bool
		for _, e := range h.Events {
			switch e {
			case release.HookPreInstall:
				install = true
				out.PreInstall, err = appendObject(out.PreInstall, h.Path, h.Manifest)
			case release.HookPostInstall:
				install = true
				out.PostInstall, err = appendObject(out.PostInstall, h.Path, h.Manifest)
			case release.HookPreUpgrade, release.HookPostUpgrade:
				upgrade = true
			}
			if err != nil {
				return nil, err
			}
		}
		if upgrade && !install {
			if out.UpgradeOnly, err = appendObject(out.UpgradeOnly, h.Path, h.Manifest); err != nil {
				return nil, err
			}
		}
	}
	return out, nil
}

// splitManifests splits a multi-document YAML file, keeping its order.
func splitManifests(file string) []string {
	docs := releaseutil.SplitManifests(file)
	keys := make([]string, 0, len(docs))
	for k := range docs {
		keys = append(keys, k)
	}
	sort.Sort(releaseutil.BySplitManifestsOrder(keys))
	out := make([]string, 0, len(keys))
	for _, k := range keys {
		out = append(out, docs[k])
	}
	return out
}

// appendObject appends the object in doc, a YAML document from file, to
// objs. A document that's empty or only comments is skipped.
func appendObject(objs []*unstructured.Unstructured, file, doc string) ([]*unstructured.Unstructured, error) {
	raw, err := yaml.YAMLToJSON([]byte(doc))
	if err != nil {
		return nil, fmt.Errorf("%s: %w", file, err)
	}
	if s := strings.TrimSpace(string(raw)); s == "null" || s == "{}" {
		return objs, nil
	}
	obj := &unstructured.Unstructured{}
	if err := obj.UnmarshalJSON(raw); err != nil {
		return nil, fmt.Errorf("%s: %w", file, err)
	}
	if obj.GetName() == "" {
		return nil, fmt.Errorf("%s: %s has no name", file, obj.GetKind())
	}
	return append(objs, obj), nil
}
