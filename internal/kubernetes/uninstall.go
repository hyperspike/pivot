package kubernetes

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"github.com/pkg/errors"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"

	"hyperspike.io/pivot/internal/chart"
)

// trackingAnnotation is where Argo CD records which Application manages an
// object, as "<app>:<group>/<kind>:<namespace>/<name>".
const trackingAnnotation = "argocd.argoproj.io/tracking-id"

// instanceLabel is the Helm release a chart's objects belong to.
const instanceLabel = "app.kubernetes.io/instance"

// otherObjects names the objects pivot created that belong to no component,
// such as ones pivot applied that no Application tracks.
const otherObjects = "other"

// kindNamespace is the kind of a Namespace.
const kindNamespace = "Namespace"

// component is a part of what pivot installs, by how its objects are found.
type component struct {
	name string
	// apps are the Argo CD Applications whose objects are the component's.
	// Older infra repos' names are kept, so they're removed too.
	apps []string
	// namespaces hold the objects pivot applied for the component before
	// Argo CD tracked them.
	namespaces []string
	// crdGroups are the API groups of CRDs the component's operator
	// installs when it starts, which no Application tracks.
	crdGroups []string
	// crds are CRDs, by name, that are the component's whoever applied
	// them, and whatever their labels say.
	crds []string
}

// components are what pivot installs, in the order pivot uninstall
// removes them: the reverse of pivot run's.
func (k *K8s) components() []component {
	r := chart.Releases
	return []component{
		// First, so its webhook and policies are gone before the rest.
		// The constraints' CRDs are Gatekeeper's to make, from the
		// templates. The ValidatingAdmissionPolicies it generated go with
		// the templates and constraints that own them.
		{name: r[chart.Gatekeeper].Name, apps: []string{r[chart.Gatekeeper].Name, GatekeeperPolicies},
			namespaces: []string{r[chart.Gatekeeper].Namespace},
			crdGroups:  []string{gatekeeperConstraintsGroup}},
		// The forge's Application is named after its Forge: forgejo, or
		// gitea, as pivot v0.6.0 and earlier named every Forge.
		{name: GITEA, apps: []string{Forgejo.Name(), Gitea.Name(), Workloads}, namespaces: []string{k.namespace}},
		// Its bot and its Valkey need forge-operator and valkey-operator
		// to go, as the forge does.
		{name: r[chart.RenovateOperator].Name, apps: []string{r[chart.RenovateOperator].Name},
			namespaces: []string{r[chart.RenovateOperator].Namespace},
			crdGroups:  []string{renovateGroup}},
		// Its records stay in the DNS zone: its policy never deletes
		// them.
		{name: r[chart.ExternalDNS].Name, apps: []string{r[chart.ExternalDNS].Name},
			namespaces: []string{r[chart.ExternalDNS].Namespace}},
		// The secrets it synced stay, as Secrets: Argo CD doesn't track
		// them.
		{name: r[chart.ExternalSecrets].Name, apps: []string{r[chart.ExternalSecrets].Name},
			namespaces: []string{r[chart.ExternalSecrets].Namespace}},
		{name: r[chart.ForgeOperator].Name,
			apps:       []string{r[chart.ForgeOperator].Name, "gitea-operator"},
			namespaces: []string{r[chart.ForgeOperator].Namespace, "gitea-operator"},
			crdGroups:  []string{forgeGroup, gitdbGroup}},
		{name: r[chart.CloudNativePG].Name,
			apps:       []string{r[chart.CloudNativePG].Name, "postgres-operator"},
			namespaces: []string{r[chart.CloudNativePG].Namespace, "postgres-operator"},
			crdGroups:  []string{"acid.zalan.do"}},
		// argocd-agent's principal is stopped with Argo CD's controllers:
		// while it runs, it puts an agent's Applications back.
		// Its CRDs carry neither a tracking annotation nor a Helm
		// release label. They're named, not found by their group, which
		// Argo Rollouts and Workflows share.
		// So is Image Updater, which would commit to the repo, and
		// whose CRD the chart keeps on a helm uninstall.
		{name: r[chart.ArgoCD].Name,
			apps:       []string{r[chart.ArgoCD].Name, INIT, r[chart.ArgoCDAgent].Name, r[chart.ImageUpdater].Name},
			namespaces: []string{r[chart.ArgoCD].Namespace},
			crds: []string{"applications." + argoGroup, "applicationsets." + argoGroup, "appprojects." + argoGroup,
				"imageupdaters." + imageUpdaterGroup}},
		// Installed before Argo CD, whose cache is a Valkey.
		{name: r[chart.ValkeyOperator].Name, apps: []string{r[chart.ValkeyOperator].Name},
			namespaces: []string{r[chart.ValkeyOperator].Namespace}},
		// With OpenBao, deleting its namespace deletes the pivot CA's
		// key, its unseal keys and apps' secrets in it, for good.
		{name: r[chart.VaultOperator].Name, apps: []string{r[chart.VaultOperator].Name},
			namespaces: []string{r[chart.VaultOperator].Namespace}},
		{name: r[chart.CertManager].Name, apps: []string{r[chart.CertManager].Name},
			namespaces: []string{r[chart.CertManager].Namespace}},
	}
}

// keptComponents are what pivot run installs but pivot uninstall leaves:
// crucible-operator and its kinds. On a hub, its Clusters, NodePools and
// Networks are live clusters, and deleting one whose deletionPolicy is
// Delete deletes the cluster; its Seeds are how workload clusters were
// bootstrapped. Removing crucible is a decision about those clusters, so
// it's left to whoever owns them.
func keptComponents() []component {
	r := chart.Releases[chart.Crucible]
	return []component{{name: r.Name, apps: []string{r.Name},
		// The workloads' namespace stays because their Seeds are in it.
		namespaces: []string{r.Namespace, Workloads},
		crdGroups:  []string{crucibleGroup}}}
}

// crucibleGroup is the API group of crucible's kinds.
const crucibleGroup = "crucible.hyperspike.io"

// forgeGroup is the API group of forge-operator's and valkey-operator's
// custom resources.
const forgeGroup = "hyperspike.io"

// gitdbGroup is the API group of gitdb's NodeSet, a Hagane's storage, whose
// CRD forge-operator v0.12.0 and later installs when it starts, whatever
// the forge.
const gitdbGroup = "gitdb.hyperspike.io"

// Kinds of forge-operator and valkey-operator that go after the rest of
// theirs: a Forge is Gitea, and a Valkey is a cache the Forge uses.
const (
	kindForge  = "Forge"
	kindValkey = "Valkey"
)

// forgeContents are forge-operator's kinds for what's in a Forge, which go
// after it. While the Forge is there, forge-operator deletes each from it
// first, and the forge refuses some: an org that owns packages, as infra
// owns the charts, and an org's last owner. Once the Forge is gone, there's
// nothing to delete them from, and forge-operator lets them go.
var forgeContents = []string{"User", "Org", "Repo", "MigrateRepo", "OAuthApp"}

// Object is one object pivot uninstall deletes.
type Object struct {
	Group     string `json:"group,omitempty"`
	Kind      string `json:"kind"`
	Namespace string `json:"namespace,omitempty"`
	Name      string `json:"name"`
	// Finalizers are the Argo CD finalizers removed before it's deleted,
	// so Argo CD doesn't delete what the Application deployed.
	Finalizers []string `json:"finalizers,omitempty"`

	gvr schema.GroupVersionResource
}

func (o Object) String() string {
	kind := o.Kind
	if o.Group != "" {
		kind += "." + o.Group
	}
	if o.Namespace == "" {
		return kind + " " + o.Name
	}
	return kind + " " + o.Namespace + "/" + o.Name
}

// Stage is a set of objects deleted together. Each stage is gone before
// the next starts.
type Stage struct {
	Name string `json:"name"`
	// Stop are the Deployments and StatefulSets scaled to zero, in order,
	// and waited on, before any of the stage's objects are touched.
	Stop    []Object `json:"stop,omitempty"`
	Objects []Object `json:"objects"`
}

// Teardown is what pivot uninstall deletes, and in what order.
type Teardown struct {
	// UserApps are the Argo CD Applications that aren't pivot's.
	// Uninstalling pivot orphans what they deployed.
	UserApps []string `json:"userApps,omitempty"`
	Stages   []Stage  `json:"stages"`
	// Retained are the PersistentVolumes whose claims are in a namespace
	// that's deleted, but which their reclaim policy keeps.
	Retained []string `json:"retained,omitempty"`
	// Skipped are the API resources that couldn't be read, so their
	// objects weren't looked for.
	Skipped []string `json:"skipped,omitempty"`
	// Kept are the components pivot installed that pivot uninstall
	// leaves running, with their objects: crucible, on a hub.
	Kept []string `json:"kept,omitempty"`
}

// Empty reports whether there's nothing to delete.
func (t *Teardown) Empty() bool {
	return len(t.Stages) == 0
}

// listed is an object found on the cluster and the resource it's served as.
type listed struct {
	obj *unstructured.Unstructured
	res apiResource
}

// PlanUninstall finds what pivot installed and works out the order to
// delete it in. It lists every object of every resource the cluster
// serves, so it finds what Argo CD added after pivot run as well as what
// pivot run applied. It only reads.
func (k *K8s) PlanUninstall() (*Teardown, error) {
	if k.dryRun {
		return nil, errors.New("pivot uninstall needs a cluster; it has no dry run of its own")
	}
	resources, skipped, err := k.mapper.listable()
	if err != nil {
		return nil, errors.Wrap(err, "discovering the cluster's resources")
	}
	objs, more := k.listAll(resources)
	return k.plan(objs, append(skipped, more...)), nil
}

// noisy are resources that are never pivot's and are many: events.
var noisy = map[schema.GroupResource]bool{
	{Resource: "events"}:                         true,
	{Group: "events.k8s.io", Resource: "events"}: true,
}

// listAll lists every object of resources, in every namespace. A resource
// that can't be listed is returned in skipped.
func (k *K8s) listAll(resources []apiResource) (out []listed, skipped []string) {
	for _, res := range resources {
		if noisy[res.gvr.GroupResource()] {
			continue
		}
		list, err := k.client.Resource(res.gvr).List(k.ctx, metav1.ListOptions{})
		if err != nil {
			k.log.Warnw("can't list resource", "resource", res.gvr.String(), "error", err)
			skipped = append(skipped, res.gvr.GroupResource().String())
			continue
		}
		for i := range list.Items {
			out = append(out, listed{obj: &list.Items[i], res: res})
		}
	}
	return out, skipped
}

// classifier says which component an object is pivot's for, and which
// it's kept for.
type classifier struct {
	byApp       map[string]string
	byNamespace map[string]string
	byCRDGroup  map[string]string
	byCRD       map[string]string
	kept        componentIndex
}

// componentIndex finds a component by its Applications, namespaces and CRD groups.
type componentIndex struct {
	byApp       map[string]string
	byNamespace map[string]string
	byCRDGroup  map[string]string
	byCRD       map[string]string
}

func newComponentIndex(comps []component) componentIndex {
	c := componentIndex{byApp: map[string]string{}, byNamespace: map[string]string{},
		byCRDGroup: map[string]string{}, byCRD: map[string]string{}}
	for _, comp := range comps {
		for _, a := range comp.apps {
			c.byApp[a] = comp.name
		}
		for _, ns := range comp.namespaces {
			c.byNamespace[ns] = comp.name
		}
		for _, n := range comp.crds {
			c.byCRD[n] = comp.name
		}
		for _, g := range comp.crdGroups {
			if _, ok := c.byCRDGroup[g]; !ok {
				c.byCRDGroup[g] = comp.name
			}
		}
	}
	return c
}

func (k *K8s) classifier() classifier {
	c := newComponentIndex(k.components())
	return classifier{byApp: c.byApp, byNamespace: c.byNamespace, byCRDGroup: c.byCRDGroup, byCRD: c.byCRD,
		kept: newComponentIndex(keptComponents())}
}

// keptBy returns the kept component o is part of, or "". Its kinds come
// first: a hub's own Cluster may be synced by any Application, pivot's
// init among them, and must stay whichever it is. Then whatever its
// Application, namespace or Helm release says, whether or not Argo CD
// has taken it over yet.
func (c classifier) keptBy(o *unstructured.Unstructured) string {
	if comp, ok := c.kept.byCRDGroup[o.GroupVersionKind().Group]; ok {
		return comp
	}
	if isCRD(o) {
		group, _, _ := unstructured.NestedString(o.Object, SPEC, "group")
		if comp, ok := c.kept.byCRDGroup[group]; ok {
			return comp
		}
	}
	if app, _, ok := strings.Cut(o.GetAnnotations()[trackingAnnotation], ":"); ok {
		if comp, ok := c.kept.byApp[app]; ok {
			return comp
		}
	}
	if o.GroupVersionKind().GroupKind() == (schema.GroupKind{Group: argoGroup, Kind: "Application"}) {
		if comp, ok := c.kept.byApp[o.GetName()]; ok {
			return comp
		}
	}
	ns := o.GetNamespace()
	if o.GetKind() == kindNamespace && o.GroupVersionKind().Group == "" {
		ns = o.GetName()
	}
	if comp, ok := c.kept.byNamespace[ns]; ok && managedByPivot(o) {
		return comp
	}
	if comp, ok := c.kept.byApp[o.GetLabels()[instanceLabel]]; ok && managedByPivot(o) {
		return comp
	}
	return ""
}

// component returns the component o belongs to, otherObjects for one pivot
// created that belongs to none, or "" for one that isn't pivot's. An object
// an Application tracks is that Application's component's, or nobody's if
// the Application isn't pivot's. A CRD a component names is that
// component's. Otherwise it's pivot's if pivot applied
// or created it, and its namespace, or its Helm release, says whose.
func (c classifier) component(o *unstructured.Unstructured) string {
	if c.keptBy(o) != "" {
		return ""
	}
	if app, _, ok := strings.Cut(o.GetAnnotations()[trackingAnnotation], ":"); ok && app != "" {
		return c.byApp[app]
	}
	// Argo CD's CRDs are its own, so its Applications go with it, first.
	if comp, ok := c.byCRD[o.GetName()]; ok && isCRD(o) {
		return comp
	}
	if !managedByPivot(o) {
		if isCRD(o) {
			group, _, _ := unstructured.NestedString(o.Object, SPEC, "group")
			return c.byCRDGroup[group]
		}
		return ""
	}
	ns := o.GetNamespace()
	if o.GetKind() == kindNamespace && o.GroupVersionKind().Group == "" {
		ns = o.GetName()
	}
	if ns != "" {
		if comp, ok := c.byNamespace[ns]; ok {
			return comp
		}
		return otherObjects
	}
	if comp, ok := c.byApp[o.GetLabels()[instanceLabel]]; ok {
		return comp
	}
	return otherObjects
}

// managedByPivot reports whether pivot applied or created o. pivot applies
// and creates as fieldManager. An object with nothing but its name has no
// field manager entry, so pivot marks it with managedAnnotation instead.
func managedByPivot(o *unstructured.Unstructured) bool {
	if o.GetAnnotations()[managedAnnotation] == fieldManager {
		return true
	}
	for _, f := range o.GetManagedFields() {
		if f.Manager == fieldManager {
			return true
		}
	}
	return false
}

func isCRD(o *unstructured.Unstructured) bool {
	return o.GroupVersionKind().GroupKind() == schema.GroupKind{Group: "apiextensions.k8s.io", Kind: kindCRD}
}

// argoFinalizers are the finalizers that make Argo CD delete what an
// Application deployed, or run hooks, when it's deleted.
var argoFinalizers = []string{
	"resources-finalizer.argocd.argoproj.io",
	"post-delete-finalizer.argocd.argoproj.io",
	"pre-delete-finalizer.argocd.argoproj.io",
}

func isArgoFinalizer(f string) bool {
	for _, a := range argoFinalizers {
		if f == a || strings.HasPrefix(f, a+"/") {
			return true
		}
	}
	return false
}

// pivotAppNames are the Applications pivot creates, or older pivots did.
func (k *K8s) pivotAppNames() map[string]bool {
	out := map[string]bool{}
	for _, comp := range k.components() {
		for _, a := range comp.apps {
			out[a] = true
		}
	}
	return out
}

// plan works out the Teardown from the objects on the cluster. The order:
//
//  1. Argo CD's controllers, scaled to zero, then its Applications,
//     ApplicationSets and AppProjects without their finalizers, so Argo CD
//     stops reconciling and deletes nothing of what they deployed.
//  2. forge-operator's custom resources that run beside the Forge, such as
//     a Runner, then the Forge, then what was in it (forgeContents), then
//     Gitea's namespace, while forge-operator, valkey-operator and
//     CloudNativePG still run to finalize them.
//  3. The rest of the operators' custom resources, such as the Valkey and
//     the database, while their operators still run.
//  4. Each component, in the reverse of pivot run's order, with its
//     webhook configurations first and its namespaces last.
//  5. cert-manager's custom resources, such as the pivot CA, then
//     cert-manager.
//  6. Anything else pivot created, then the components' CRDs: deleting a
//     CRD deletes every object of its kind, so they go last.
func (k *K8s) plan(objs []listed, skipped []string) *Teardown {
	c := k.classifier()
	argo := chart.Releases[chart.ArgoCD].Name
	certManager := chart.Releases[chart.CertManager].Name
	forge := chart.Releases[chart.ForgeOperator].Name

	// The components' CRDs, by the group and resource their objects are
	// served as.
	crdOf := map[schema.GroupResource]string{}
	var crds []Object
	for _, l := range objs {
		if !isCRD(l.obj) {
			continue
		}
		comp := c.component(l.obj)
		if comp == "" {
			continue
		}
		group, _, _ := unstructured.NestedString(l.obj.Object, SPEC, "group")
		plural, _, _ := unstructured.NestedString(l.obj.Object, SPEC, "names", "plural")
		crdOf[schema.GroupResource{Group: group, Resource: plural}] = comp
		crds = append(crds, object(l))
	}

	// Each component's custom resources and other objects.
	custom := map[string][]listed{}
	own := map[string][]Object{}
	var apps []string
	kept := map[string]bool{}
	for _, l := range objs {
		if comp := c.keptBy(l.obj); comp != "" {
			kept[comp] = true
			continue
		}
		if isCRD(l.obj) {
			continue
		}
		gr := l.res.gvr.GroupResource()
		if gr == (schema.GroupResource{Group: argoGroup, Resource: "applications"}) {
			apps = append(apps, l.obj.GetName())
		}
		if comp, ok := crdOf[gr]; ok {
			custom[comp] = append(custom[comp], l)
			continue
		}
		if comp := c.component(l.obj); comp != "" {
			own[comp] = append(own[comp], object(l))
		}
	}

	t := &Teardown{Skipped: skipped}
	for comp := range kept {
		t.Kept = append(t.Kept, comp)
	}
	sort.Strings(t.Kept)
	pivotApps := k.pivotAppNames()
	for _, a := range apps {
		if !pivotApps[a] {
			t.UserApps = append(t.UserApps, a)
		}
	}
	sort.Strings(t.UserApps)
	add := func(name string, objs []Object) {
		if len(objs) > 0 {
			t.Stages = append(t.Stages, Stage{Name: name, Objects: ordered(objs)})
		}
	}
	// pick takes the custom resources of comp that keep says to.
	pick := func(comp string, keep func(*unstructured.Unstructured) bool) []Object {
		var out, rest []listed
		for _, l := range custom[comp] {
			if keep(l.obj) {
				out = append(out, l)
			} else {
				rest = append(rest, l)
			}
		}
		custom[comp] = rest
		objs := make([]Object, 0, len(out))
		for _, l := range out {
			o := object(l)
			for _, f := range l.obj.GetFinalizers() {
				if isArgoFinalizer(f) {
					o.Finalizers = append(o.Finalizers, f)
				}
			}
			objs = append(objs, o)
		}
		return objs
	}
	all := func(*unstructured.Unstructured) bool { return true }
	kind := func(kinds ...string) func(*unstructured.Unstructured) bool {
		return func(o *unstructured.Unstructured) bool { return includes(kinds, o.GetKind()) }
	}
	notKind := func(kinds ...string) func(*unstructured.Unstructured) bool {
		return func(o *unstructured.Unstructured) bool { return !includes(kinds, o.GetKind()) }
	}

	// Argo CD's controllers are stopped first: while they run, the
	// ApplicationSet controller can put a finalizer back on an Application
	// it generated, and the application controller would then delete what
	// that Application deployed.
	if objs := pick(argo, all); len(objs) > 0 {
		var stop []Object
		for _, o := range own[argo] {
			if o.Group == "apps" && (o.Kind == "Deployment" || o.Kind == "StatefulSet") {
				stop = append(stop, o)
			}
		}
		t.Stages = append(t.Stages, Stage{
			Name:    "Stop Argo CD: its Applications, ApplicationSets and AppProjects",
			Stop:    stopOrder(stop),
			Objects: ordered(objs),
		})
	}
	add("Gitea's runners and other custom resources",
		pick(forge, notKind(append([]string{kindForge, kindValkey}, forgeContents...)...)))
	add("Gitea", pick(forge, kind(kindForge)))
	add("Gitea's users, orgs, repos and OAuth apps", pick(forge, kind(forgeContents...)))
	add("Gitea's namespace", own[GITEA])
	var rest []Object
	for _, comp := range k.components() {
		if comp.name != argo && comp.name != certManager {
			rest = append(rest, pick(comp.name, all)...)
		}
	}
	rest = append(rest, pick(otherObjects, all)...)
	add("The operators' remaining custom resources", rest)
	for _, comp := range k.components() {
		switch comp.name {
		case GITEA:
		case certManager:
			add("cert-manager's custom resources, such as the pivot CA", pick(certManager, all))
			add(comp.name, own[comp.name])
		default:
			add(comp.name, own[comp.name])
		}
	}
	add("Other objects pivot created", own[otherObjects])
	add("The components' CustomResourceDefinitions", crds)
	t.Retained = retained(objs, t.Stages)
	return t
}

// object is the Object for l.
func object(l listed) Object {
	return Object{
		Group:     l.res.gvr.Group,
		Kind:      l.obj.GetKind(),
		Namespace: l.obj.GetNamespace(),
		Name:      l.obj.GetName(),
		gvr:       l.res.gvr,
	}
}

// ordered sorts a stage's objects in the order they're deleted: admission
// webhook configurations first, so a backend that's going can't block the
// rest; namespaces last; and the rest by kind and name.
func ordered(objs []Object) []Object {
	rank := func(o Object) int {
		switch {
		case o.Group == admissionGroup && strings.HasSuffix(o.Kind, "WebhookConfiguration"):
			return 0
		case o.Group == "" && o.Kind == kindNamespace:
			return 2
		}
		return 1
	}
	sort.SliceStable(objs, func(i, j int) bool {
		if ri, rj := rank(objs[i]), rank(objs[j]); ri != rj {
			return ri < rj
		}
		return objs[i].String() < objs[j].String()
	})
	return objs
}

// stopOrder sorts Argo CD's workloads in the order they're scaled to zero:
// the application controller first, since self-heal scales the others back.
func stopOrder(objs []Object) []Object {
	objs = ordered(objs)
	sort.SliceStable(objs, func(i, j int) bool { return selfHeals(objs[i]) && !selfHeals(objs[j]) })
	return objs
}

// selfHeals reports whether o is Argo CD's application controller.
func selfHeals(o Object) bool {
	return strings.HasSuffix(o.Name, "-application-controller")
}

// retained lists the PersistentVolumes bound to claims in a namespace the
// stages delete whose reclaim policy keeps them.
func retained(objs []listed, stages []Stage) []string {
	deleted := map[string]bool{}
	for _, s := range stages {
		for _, o := range s.Objects {
			if o.Group == "" && o.Kind == kindNamespace {
				deleted[o.Name] = true
			}
		}
	}
	var out []string
	for _, l := range objs {
		if l.res.gvr.GroupResource() != (schema.GroupResource{Resource: "persistentvolumes"}) {
			continue
		}
		ns, _, _ := unstructured.NestedString(l.obj.Object, SPEC, "claimRef", NAMESPACE)
		claim, _, _ := unstructured.NestedString(l.obj.Object, SPEC, "claimRef", NAME)
		policy, _, _ := unstructured.NestedString(l.obj.Object, SPEC, "persistentVolumeReclaimPolicy")
		if deleted[ns] && policy == "Retain" {
			out = append(out, fmt.Sprintf("%s (claim %s/%s)", l.obj.GetName(), ns, claim))
		}
	}
	sort.Strings(out)
	return out
}

// Uninstall deletes t's stages in order. It waits for each stage's objects
// to be gone, their dependents and finalizers too, before it starts the
// next, so an operator is still running while the objects it finalizes are
// deleted. started is called as each stage starts.
func (k *K8s) Uninstall(t *Teardown, started func(Stage)) error {
	for _, s := range t.Stages {
		if started != nil {
			started(s)
		}
		for _, o := range s.Stop {
			if err := k.scaleToZero(o); err != nil {
				return errors.Wrapf(err, "%s: scaling %s to zero", s.Name, o)
			}
			// It can scale the rest back up until its pod is gone.
			if selfHeals(o) {
				if err := k.waitStopped(o); err != nil {
					return errors.Wrapf(err, "%s", s.Name)
				}
			}
		}
		for _, o := range s.Stop {
			if err := k.waitStopped(o); err != nil {
				return errors.Wrapf(err, "%s", s.Name)
			}
		}
		// Every finalizer first, so deleting one object can't have the
		// garbage collector delete another, that it owns, with its
		// finalizers still on.
		for _, o := range s.Objects {
			if len(o.Finalizers) > 0 {
				if err := k.dropFinalizers(k.resource(o), o); err != nil {
					return errors.Wrapf(err, "%s: %s", s.Name, o)
				}
			}
		}
		for _, o := range s.Objects {
			if err := k.deleteObject(o); err != nil {
				return errors.Wrapf(err, "%s: deleting %s", s.Name, o)
			}
		}
		for _, o := range s.Objects {
			if err := k.waitGone(o); err != nil {
				return errors.Wrapf(err, "%s", s.Name)
			}
		}
	}
	return nil
}

func (k *K8s) resource(o Object) dynamic.ResourceInterface {
	if o.Namespace == "" {
		return k.client.Resource(o.gvr)
	}
	return k.client.Resource(o.gvr).Namespace(o.Namespace)
}

// scaleToZero sets o's replicas to zero. One that's gone is fine.
func (k *K8s) scaleToZero(o Object) error {
	k.log.Infow("Scaling to zero", NAMESPACE, o.Namespace, KIND, o.Kind, NAME, o.Name)
	_, err := k.resource(o).Patch(k.ctx, o.Name, types.MergePatchType, []byte(`{"spec":{"replicas":0}}`),
		metav1.PatchOptions{FieldManager: fieldManager})
	if apierrors.IsNotFound(err) {
		return nil
	}
	return err
}

// waitStopped waits until o, scaled to zero, has no pods left.
func (k *K8s) waitStopped(o Object) error {
	res := k.resource(o)
	return k.retry(o.String()+" to stop", func() error {
		live, err := res.Get(k.ctx, o.Name, metav1.GetOptions{})
		if apierrors.IsNotFound(err) {
			return nil
		}
		if err != nil {
			return err
		}
		if n, _, _ := unstructured.NestedInt64(live.Object, statusField, "replicas"); n > 0 {
			return fmt.Errorf("%s still has %d pod(s)", o, n)
		}
		return nil
	})
}

// deleteObject deletes o in the foreground, so it's gone only once what
// it owns is. One that's already gone is fine.
func (k *K8s) deleteObject(o Object) error {
	res := k.resource(o)
	k.log.Infow("Deleting resource", NAMESPACE, o.Namespace, KIND, o.Kind, NAME, o.Name)
	policy := metav1.DeletePropagationForeground
	err := res.Delete(k.ctx, o.Name, metav1.DeleteOptions{PropagationPolicy: &policy})
	if apierrors.IsNotFound(err) {
		return nil
	}
	return err
}

// dropFinalizers removes Argo CD's finalizers from the live o, keeping
// any others.
func (k *K8s) dropFinalizers(res dynamic.ResourceInterface, o Object) error {
	live, err := res.Get(k.ctx, o.Name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return err
	}
	keep := []string{}
	for _, f := range live.GetFinalizers() {
		if !isArgoFinalizer(f) {
			keep = append(keep, f)
		}
	}
	if len(keep) == len(live.GetFinalizers()) {
		return nil
	}
	// The resourceVersion makes the patch fail, rather than drop a
	// finalizer added since, if the object changed.
	patch, err := json.Marshal(map[string]interface{}{METADATA: map[string]interface{}{
		"finalizers":      keep,
		"resourceVersion": live.GetResourceVersion(),
	}})
	if err != nil {
		return err
	}
	_, err = res.Patch(k.ctx, o.Name, types.MergePatchType, patch, metav1.PatchOptions{FieldManager: fieldManager})
	return errors.Wrap(err, "removing Argo CD's finalizers")
}

// waitGone waits until o is deleted. If it isn't in time, the error says
// what it's waiting on.
func (k *K8s) waitGone(o Object) error {
	res := k.resource(o)
	return k.retry(o.String()+" to be deleted", func() error {
		live, err := res.Get(k.ctx, o.Name, metav1.GetOptions{})
		if apierrors.IsNotFound(err) {
			return nil
		}
		if err != nil {
			return err
		}
		if f := live.GetFinalizers(); len(f) > 0 {
			return fmt.Errorf("%s is still there, waiting on finalizers %s", o, strings.Join(f, ", "))
		}
		return fmt.Errorf("%s is still there", o)
	})
}
