package git

import (
	"bytes"
	"errors"
	"fmt"
	"path/filepath"
	"sort"
	"strings"

	"k8s.io/apimachinery/pkg/util/validation"
	kyaml "sigs.k8s.io/kustomize/kyaml/yaml"
	sigsyaml "sigs.k8s.io/yaml"

	kusttypes "sigs.k8s.io/kustomize/api/types"
)

// The apps AppProject and ApplicationSet hold the apps pivot app add
// scaffolds, apart from pivot's own components. The project allows only
// the infra repo, the apps' namespaces, and Namespaces as its only
// cluster-scoped kind, so an app's directory can't change the platform:
// it can't deploy to argocd or openbao, or bind a ClusterRole.
const (
	AppsProject = "apps"
	AppsAppSet  = "apps"
)

// OpenBaoFile is the file in the infra repo that holds the Vault resource
// OpenBao runs from, with --secrets openbao.
const OpenBaoFile = "openbao/openbao.yaml"

// App is an app pivot app add scaffolds: its directory in the infra repo,
// and the namespace it deploys to.
type App struct {
	Name      string
	Namespace string
}

// Validate checks that a's directory and namespace are names Kubernetes and
// Argo CD accept: its directory is also its Application's name.
func (a App) Validate() error {
	if errs := validation.IsDNS1123Label(a.Name); len(errs) > 0 {
		return fmt.Errorf("app name %q: %s", a.Name, strings.Join(errs, "; "))
	}
	if errs := validation.IsDNS1123Label(a.Namespace); len(errs) > 0 {
		return fmt.Errorf("namespace %q: %s", a.Namespace, strings.Join(errs, "; "))
	}
	return nil
}

// reservedNamespaces are namespaces no app may deploy to, whatever the
// pivot AppProject lists: Kubernetes' own.
var reservedNamespaces = map[string]bool{
	"default": true, "kube-system": true, "kube-public": true, "kube-node-lease": true,
}

// ErrNotApp is returned for an app whose directory or namespace is taken.
var ErrNotApp = errors.New("can't add the app")

// CheckApp returns an error, wrapping ErrNotApp, if app's directory is
// already an Application in initYAML, or its namespace is Kubernetes' or
// one the pivot AppProject, project, deploys to.
func CheckApp(initYAML []byte, project string, app App) error {
	paths, err := elementPaths(initYAML)
	if err != nil {
		return err
	}
	if paths[app.Name] != "" {
		return fmt.Errorf("%w: %s is already an Application, in the %s ApplicationSet", ErrNotApp, app.Name, paths[app.Name])
	}
	if reservedNamespaces[app.Namespace] || strings.HasPrefix(app.Namespace, "kube-") {
		return fmt.Errorf("%w: %s is Kubernetes' namespace", ErrNotApp, app.Namespace)
	}
	dests, found, err := destinations(initYAML, project)
	if err != nil {
		return err
	}
	if !found {
		return fmt.Errorf("%s: no %s AppProject", InitFile, project)
	}
	for _, d := range dests {
		if globMatch(d, app.Namespace) {
			return fmt.Errorf("%w: the %s AppProject deploys to %s, so it's pivot's", ErrNotApp, project, app.Namespace)
		}
	}
	return nil
}

// elementPaths returns the path of each element of every ApplicationSet's
// list generator in initYAML, with its ApplicationSet's name.
func elementPaths(initYAML []byte) (map[string]string, error) {
	out := map[string]string{}
	for _, doc := range splitDocs(initYAML) {
		var o struct {
			Kind     string `json:"kind"`
			Metadata struct {
				Name string `json:"name"`
			} `json:"metadata"`
			Spec struct {
				Generators []struct {
					List *struct {
						Elements []struct {
							Path string `json:"path"`
						} `json:"elements"`
					} `json:"list"`
				} `json:"generators"`
			} `json:"spec"`
		}
		if err := sigsyaml.Unmarshal([]byte(doc), &o); err != nil {
			return nil, fmt.Errorf("%s: %w", InitFile, err)
		}
		if o.Kind != "ApplicationSet" {
			continue
		}
		for _, g := range o.Spec.Generators {
			if g.List == nil {
				continue
			}
			for _, e := range g.List.Elements {
				out[e.Path] = o.Metadata.Name
			}
		}
	}
	return out, nil
}

// destinations returns the in-cluster namespaces, as globs, the AppProject
// project deploys to.
func destinations(initYAML []byte, project string) (out []string, found bool, err error) {
	_, found, err = editDoc(initYAML, isDoc("AppProject", project), func(rn *kyaml.RNode) (bool, error) {
		dests, err := rn.Pipe(kyaml.Lookup("spec", "destinations"))
		if err != nil || dests == nil {
			return false, err
		}
		for _, e := range dests.Content() {
			el := kyaml.NewRNode(e)
			if inCluster(field(el, "server"), field(el, "name")) {
				out = append(out, field(el, "namespace"))
			}
		}
		return false, nil
	})
	return out, found, err
}

func isDoc(kind, name string) func(*kyaml.RNode) bool {
	return func(rn *kyaml.RNode) bool { return rn.GetKind() == kind && rn.GetName() == name }
}

// AddApp returns initYAML with app added to the apps ApplicationSet, and
// its namespace to the apps AppProject. If the file has neither yet, they
// are added first, made from the pivot AppProject, project, and the
// ApplicationSet of directories, appSet: the apps AppProject keeps the
// pivot one's sourceIntegrity, so it syncs only the commits pivot's does.
// Only the documents it changes are rewritten.
func AddApp(initYAML []byte, project, appSet string, app App) ([]byte, error) {
	out, err := ensureApps(initYAML, project, appSet)
	if err != nil {
		return nil, err
	}
	if out, _, err = AllowInProject(out, AppsProject, Allowed{Namespaces: []string{app.Namespace}}); err != nil {
		return nil, err
	}
	out, found, err := editDoc(out, isDoc("ApplicationSet", AppsAppSet), func(rn *kyaml.RNode) (bool, error) {
		elements, err := listElements(rn)
		if err != nil {
			return false, err
		}
		el, err := orderedMap("namespace", app.Namespace, "path", app.Name)
		if err != nil {
			return false, err
		}
		return true, appendBlock(elements, el)
	})
	if err != nil {
		return nil, fmt.Errorf("%s: the %s ApplicationSet: %w", InitFile, AppsAppSet, err)
	}
	if !found {
		return nil, fmt.Errorf("%s: no %s ApplicationSet", InitFile, AppsAppSet)
	}
	return out, nil
}

// listElements returns the elements of an ApplicationSet's list generator.
func listElements(rn *kyaml.RNode) (*kyaml.RNode, error) {
	gens, err := rn.Pipe(kyaml.Lookup("spec", "generators"))
	if err != nil {
		return nil, err
	}
	if gens != nil {
		for _, g := range gens.Content() {
			if list := kyaml.NewRNode(g).Field("list"); list != nil {
				return list.Value.Pipe(kyaml.LookupCreate(kyaml.SequenceNode, "elements"))
			}
		}
	}
	return nil, errors.New("no list generator")
}

// ensureApps returns initYAML with the apps AppProject and ApplicationSet
// appended, if it doesn't have them.
func ensureApps(initYAML []byte, project, appSet string) ([]byte, error) {
	out := initYAML
	add := func(kind, name, from string, build func(*kyaml.RNode) error) error {
		if _, found, err := editDoc(out, isDoc(kind, name), func(*kyaml.RNode) (bool, error) { return false, nil }); err != nil || found {
			return err
		}
		var made *kyaml.RNode
		_, found, err := editDoc(out, isDoc(kind, from), func(rn *kyaml.RNode) (bool, error) {
			made = rn.Copy()
			return false, build(made)
		})
		if err != nil {
			return fmt.Errorf("%s: making the %s %s from %s: %w", InitFile, name, kind, from, err)
		}
		if !found {
			return fmt.Errorf("%s: no %s %s to make the %s one from", InitFile, from, kind, name)
		}
		text, err := made.String()
		if err != nil {
			return err
		}
		out = append(bytes.TrimRight(out, "\n"), []byte("\n---\n"+text)...)
		return nil
	}
	if err := add("AppProject", AppsProject, project, appsProject); err != nil {
		return nil, err
	}
	if err := add("ApplicationSet", AppsAppSet, appSet, appsAppSet); err != nil {
		return nil, err
	}
	return out, nil
}

// appsProject turns a copy of the pivot AppProject into the apps one: the
// git repos it syncs from, not the charts' registries; no destinations
// yet; Namespaces as its only cluster-scoped kind. sourceIntegrity stays.
func appsProject(rn *kyaml.RNode) error {
	if err := rn.SetName(AppsProject); err != nil {
		return err
	}
	spec, err := rn.Pipe(kyaml.Lookup("spec"))
	if err != nil || spec == nil {
		return fmt.Errorf("no spec: %w", err)
	}
	if spec.Field("sourceIntegrity") == nil {
		return errors.New("no sourceIntegrity: Argo CD would sync unsigned commits")
	}
	var repos []string
	if r := spec.Field("sourceRepos"); r != nil {
		for _, e := range r.Value.Content() {
			if !strings.HasPrefix(e.Value, "oci://") {
				repos = append(repos, e.Value)
			}
		}
	}
	if len(repos) == 0 {
		return errors.New("no git repo in sourceRepos")
	}
	set := func(name string, v *kyaml.RNode) error { return spec.PipeE(kyaml.SetField(name, v)) }
	if err := set("description", kyaml.NewStringRNode("Apps added with pivot app add")); err != nil {
		return err
	}
	if err := set("sourceRepos", kyaml.NewListRNode(repos...)); err != nil {
		return err
	}
	if err := set("destinations", kyaml.NewListRNode()); err != nil {
		return err
	}
	ns, err := orderedMap("group", "", "kind", "Namespace")
	if err != nil {
		return err
	}
	list := kyaml.NewListRNode()
	if err := list.PipeE(kyaml.Append(ns.YNode())); err != nil {
		return err
	}
	if err := set("clusterResourceWhitelist", list); err != nil {
		return err
	}
	sortFields(spec)
	return nil
}

// appsAppSet turns a copy of the ApplicationSet of directories into the
// apps one: no elements yet, and Applications in the apps AppProject that
// deploy to their element's namespace.
func appsAppSet(rn *kyaml.RNode) error {
	if err := rn.SetName(AppsAppSet); err != nil {
		return err
	}
	elements, err := listElements(rn)
	if err != nil {
		return err
	}
	elements.YNode().Content = nil
	spec, err := rn.Pipe(kyaml.Lookup("spec", "template", "spec"))
	if err != nil || spec == nil {
		return fmt.Errorf("no template spec: %w", err)
	}
	if err := spec.PipeE(kyaml.SetField("project", kyaml.NewStringRNode(AppsProject))); err != nil {
		return err
	}
	return spec.PipeE(kyaml.Lookup("destination"), kyaml.SetField("namespace", kyaml.NewStringRNode("{{.namespace}}")))
}

// sortFields sorts a map node's fields by key, as pivot run writes them.
func sortFields(rn *kyaml.RNode) {
	c := rn.YNode().Content
	pairs := make([][2]*kyaml.Node, 0, len(c)/2)
	for i := 0; i+1 < len(c); i += 2 {
		pairs = append(pairs, [2]*kyaml.Node{c[i], c[i+1]})
	}
	sort.SliceStable(pairs, func(i, j int) bool { return pairs[i][0].Value < pairs[j][0].Value })
	c = c[:0]
	for _, p := range pairs {
		c = append(c, p[0], p[1])
	}
	rn.YNode().Content = c
}

// AddCANamespace returns data, file in the repo, with namespace added to
// the caNamespaces of the Vault resource in it: vault-operator copies
// OpenBao's TLS Secret, whose ca.crt a SecretStore checks OpenBao with,
// to each. changed is false if it's there already.
func AddCANamespace(data []byte, file, namespace string) (out []byte, changed bool, err error) {
	out, found, err := editDoc(data, func(rn *kyaml.RNode) bool { return rn.GetKind() == "Vault" },
		func(rn *kyaml.RNode) (bool, error) {
			list, err := rn.Pipe(kyaml.LookupCreate(kyaml.SequenceNode, "spec", "caNamespaces"))
			if err != nil {
				return false, err
			}
			for _, e := range list.Content() {
				if globMatch(e.Value, namespace) {
					return false, nil
				}
			}
			changed = true
			return true, appendBlock(list, kyaml.NewStringRNode(namespace))
		})
	if err != nil {
		return nil, false, fmt.Errorf("%s: %w", file, err)
	}
	if !found {
		return nil, false, fmt.Errorf("%s: no Vault resource", file)
	}
	return out, changed, nil
}

// AppFiles are the files of app's new directory, by their path in the
// repo: its Namespace, the objects (if any) in their own files, and a
// kustomization of them all that sets the namespace.
func AppFiles(app App, objects map[string][]byte) (map[string][]byte, error) {
	ns, err := sigsyaml.Marshal(map[string]interface{}{
		"apiVersion": "v1",
		"kind":       "Namespace",
		"metadata":   map[string]interface{}{"name": app.Namespace},
	})
	if err != nil {
		return nil, err
	}
	files := map[string][]byte{filepath.Join(app.Name, "namespace.yaml"): ns}
	resources := []string{"namespace.yaml"}
	names := make([]string, 0, len(objects))
	for name := range objects {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		files[filepath.Join(app.Name, name)] = objects[name]
		resources = append(resources, name)
	}
	k, err := sigsyaml.Marshal(&kusttypes.Kustomization{Namespace: app.Namespace, Resources: resources})
	if err != nil {
		return nil, err
	}
	files[filepath.Join(app.Name, "kustomization.yaml")] = k
	return files, nil
}
