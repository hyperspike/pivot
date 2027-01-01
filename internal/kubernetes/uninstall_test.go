package kubernetes

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/rest"
	k8stesting "k8s.io/client-go/testing"

	"hyperspike.io/pivot/internal/chart"
)

// res is an apiResource for tests.
func res(group, version, resource, kind string, namespaced bool) apiResource {
	return apiResource{gvr: schema.GroupVersionResource{Group: group, Version: version, Resource: resource},
		kind: kind, namespaced: namespaced}
}

var (
	crdRes       = res("apiextensions.k8s.io", "v1", "customresourcedefinitions", kindCRD, false)
	nsRes        = res("", "v1", "namespaces", "Namespace", false)
	secretRes    = res("", "v1", "secrets", "Secret", true)
	pvRes        = res("", "v1", "persistentvolumes", "PersistentVolume", false)
	deployRes    = res("apps", "v1", "deployments", "Deployment", true)
	roleRes      = res("rbac.authorization.k8s.io", "v1", "clusterroles", "ClusterRole", false)
	webhookRes   = res(admissionGroup, "v1", "validatingwebhookconfigurations", "ValidatingWebhookConfiguration", false)
	appRes       = res(argoGroup, "v1alpha1", "applications", "Application", true)
	appSetRes    = res(argoGroup, "v1alpha1", "applicationsets", "ApplicationSet", true)
	forgeRes     = res(forgeGroup, "v1", "forges", kindForge, true)
	repoRes      = res(forgeGroup, "v1", "repoes", "Repo", true)
	valkeyRes    = res(forgeGroup, "v1", "valkeys", kindValkey, true)
	nodeSetRes   = res(gitdbGroup, "v1alpha1", "nodesets", "NodeSet", true)
	clusterRes   = res("postgresql.cnpg.io", "v1", "clusters", "Cluster", true)
	certRes      = res(certManagerGroup, "v1", "certificates", "Certificate", true)
	issuerRes    = res(certManagerGroup, "v1", "clusterissuers", kindClusterIssuer, false)
	widgetRes    = res("example.com", "v1", "widgets", "Widget", true)
	pivotManaged = []metav1.ManagedFieldsEntry{{Manager: fieldManager, Operation: metav1.ManagedFieldsOperationApply}}
)

// item is an object of r on the cluster.
func item(r apiResource, namespace, name string, opts ...func(*unstructured.Unstructured)) listed {
	apiVersion := r.gvr.GroupVersion().String()
	o := obj(apiVersion, r.kind, namespace, name, nil)
	for _, opt := range opts {
		opt(o)
	}
	return listed{obj: o, res: r}
}

func tracked(app string) func(*unstructured.Unstructured) {
	return func(o *unstructured.Unstructured) {
		a := o.GetAnnotations()
		if a == nil {
			a = map[string]string{}
		}
		a[trackingAnnotation] = app + ":" + o.GroupVersionKind().Group + "/" + o.GetKind() + ":" +
			o.GetNamespace() + "/" + o.GetName()
		o.SetAnnotations(a)
	}
}

func byPivot(o *unstructured.Unstructured) { o.SetManagedFields(pivotManaged) }

// release labels an object as part of the Helm release v.
func release(v string) func(*unstructured.Unstructured) {
	return func(o *unstructured.Unstructured) { o.SetLabels(map[string]string{instanceLabel: v}) }
}

func finalizers(f ...string) func(*unstructured.Unstructured) {
	return func(o *unstructured.Unstructured) { o.SetFinalizers(f) }
}

// crd is the CRD of r.
func crd(r apiResource, opts ...func(*unstructured.Unstructured)) listed {
	l := item(crdRes, "", r.gvr.Resource+"."+r.gvr.Group, opts...)
	l.obj.Object[SPEC] = map[string]interface{}{
		"group": r.gvr.Group,
		"names": map[string]interface{}{"plural": r.gvr.Resource, KIND: r.kind},
	}
	return l
}

func pv(name, claimNamespace, policy string) listed {
	l := item(pvRes, "", name)
	l.obj.Object[SPEC] = map[string]interface{}{
		"persistentVolumeReclaimPolicy": policy,
		"claimRef":                      map[string]interface{}{NAMESPACE: claimNamespace, NAME: "data"},
	}
	return l
}

// stages renders t's stages as "name: object, object" for comparison.
func stages(t *Teardown) []string {
	out := make([]string, 0, len(t.Stages))
	for _, s := range t.Stages {
		objs := make([]string, 0, len(s.Objects))
		for _, o := range s.Objects {
			objs = append(objs, o.String())
		}
		out = append(out, s.Name+": "+strings.Join(objs, ", "))
	}
	return out
}

func TestPlanUninstall(t *testing.T) {
	k := dryK8s(t)
	objs := []listed{
		// CRDs: tracked by a component, installed by an operator at
		// startup, applied by pivot before Argo CD took over, and a
		// user app's, which isn't pivot's.
		crd(appRes, tracked("argocd")),
		crd(appSetRes, tracked("argocd")),
		crd(forgeRes),
		crd(repoRes),
		crd(nodeSetRes),
		crd(valkeyRes, tracked("valkey-operator")),
		crd(clusterRes, tracked("cloudnative-pg")),
		crd(certRes, byPivot, release("cert-manager")),
		crd(issuerRes, tracked("cert-manager")),
		crd(widgetRes, tracked("myapp")),

		// Argo CD's objects; the user's app's Application is orphaned.
		item(appRes, "argocd", "init", byPivot, finalizers("resources-finalizer.argocd.argoproj.io")),
		item(appRes, "argocd", "gitea"),
		item(appRes, "argocd", "myapp", finalizers("resources-finalizer.argocd.argoproj.io/background", "other")),
		item(appSetRes, "argocd", "charts", tracked("init")),

		// Gitea and its custom resources.
		item(forgeRes, DefaultNamespace, "gitea", tracked("gitea")),
		item(repoRes, DefaultNamespace, "infra", tracked("gitea")),
		item(valkeyRes, DefaultNamespace, "gitea-valkey"),
		item(clusterRes, DefaultNamespace, "gitea-db"),
		item(nsRes, "", DefaultNamespace, byPivot),
		item(secretRes, DefaultNamespace, "pivot-password", byPivot),

		// Components' objects: tracked, and applied by pivot before.
		item(nsRes, "", "argocd", tracked("argocd")),
		item(deployRes, "argocd", "argocd-server", tracked("argocd")),
		item(webhookRes, "", "cnpg-validating-webhook-configuration", tracked("cloudnative-pg")),
		item(deployRes, "cnpg-system", "cnpg-cloudnative-pg", byPivot),
		item(nsRes, "", "cnpg-system", byPivot),
		item(roleRes, "", "cert-manager-controller", byPivot, release("cert-manager")),
		item(certRes, "cert-manager", "pivot-ca", tracked("cert-manager")),
		item(issuerRes, "", "pivot-ca", byPivot),
		item(roleRes, "", "stray", byPivot),

		// Not pivot's: a user app's objects, and the cluster's own.
		item(nsRes, "", "myapp", tracked("myapp")),
		item(widgetRes, "myapp", "w", tracked("myapp")),
		item(certRes, "myapp", "myapp-tls"),
		item(secretRes, "kube-system", "bootstrap-token"),
		item(deployRes, "argocd", "untracked"),

		pv("pv-retained", DefaultNamespace, "Retain"),
		pv("pv-deleted", DefaultNamespace, "Delete"),
		pv("pv-elsewhere", "myapp", "Retain"),
	}
	plan := k.plan(objs, []string{"metrics.k8s.io/v1beta1"})

	want := []string{
		"Stop Argo CD: its Applications, ApplicationSets and AppProjects: " +
			"Application.argoproj.io argocd/gitea, Application.argoproj.io argocd/init, " +
			"Application.argoproj.io argocd/myapp, ApplicationSet.argoproj.io argocd/charts",
		"Gitea: Forge.hyperspike.io pivot/gitea",
		"Gitea's users, orgs, repos and OAuth apps: Repo.hyperspike.io pivot/infra",
		"Gitea's namespace: Secret pivot/pivot-password, Namespace pivot",
		"The operators' remaining custom resources: " +
			"Cluster.postgresql.cnpg.io pivot/gitea-db, Valkey.hyperspike.io pivot/gitea-valkey",
		"cloudnative-pg: ValidatingWebhookConfiguration.admissionregistration.k8s.io cnpg-validating-webhook-configuration, " +
			"Deployment.apps cnpg-system/cnpg-cloudnative-pg, Namespace cnpg-system",
		"argocd: Deployment.apps argocd/argocd-server, Namespace argocd",
		"cert-manager's custom resources, such as the pivot CA: " +
			"Certificate.cert-manager.io cert-manager/pivot-ca, Certificate.cert-manager.io myapp/myapp-tls, " +
			"ClusterIssuer.cert-manager.io pivot-ca",
		"cert-manager: ClusterRole.rbac.authorization.k8s.io cert-manager-controller",
		"Other objects pivot created: ClusterRole.rbac.authorization.k8s.io stray",
		"The components' CustomResourceDefinitions: " +
			"CustomResourceDefinition.apiextensions.k8s.io applications.argoproj.io, " +
			"CustomResourceDefinition.apiextensions.k8s.io applicationsets.argoproj.io, " +
			"CustomResourceDefinition.apiextensions.k8s.io certificates.cert-manager.io, " +
			"CustomResourceDefinition.apiextensions.k8s.io clusterissuers.cert-manager.io, " +
			"CustomResourceDefinition.apiextensions.k8s.io clusters.postgresql.cnpg.io, " +
			"CustomResourceDefinition.apiextensions.k8s.io forges.hyperspike.io, " +
			"CustomResourceDefinition.apiextensions.k8s.io nodesets.gitdb.hyperspike.io, " +
			"CustomResourceDefinition.apiextensions.k8s.io repoes.hyperspike.io, " +
			"CustomResourceDefinition.apiextensions.k8s.io valkeys.hyperspike.io",
	}
	if got := stages(plan); !reflect.DeepEqual(got, want) {
		t.Errorf("stages:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	if want := []string{"myapp"}; !reflect.DeepEqual(plan.UserApps, want) {
		t.Errorf("UserApps = %v, want %v", plan.UserApps, want)
	}
	if want := []string{"pv-retained (claim pivot/data)"}; !reflect.DeepEqual(plan.Retained, want) {
		t.Errorf("Retained = %v, want %v", plan.Retained, want)
	}
	if want := []string{"metrics.k8s.io/v1beta1"}; !reflect.DeepEqual(plan.Skipped, want) {
		t.Errorf("Skipped = %v, want %v", plan.Skipped, want)
	}
	wantStop := []Object{{Group: "apps", Kind: "Deployment", Namespace: "argocd", Name: "argocd-server", gvr: deployRes.gvr}}
	if !reflect.DeepEqual(plan.Stages[0].Stop, wantStop) {
		t.Errorf("Stop = %v, want %v", plan.Stages[0].Stop, wantStop)
	}
	// Only Argo CD's own finalizers are dropped.
	for _, o := range plan.Stages[0].Objects {
		var want []string
		switch o.Name {
		case "init":
			want = []string{"resources-finalizer.argocd.argoproj.io"}
		case "myapp":
			want = []string{"resources-finalizer.argocd.argoproj.io/background"}
		}
		if !reflect.DeepEqual(o.Finalizers, want) {
			t.Errorf("%s: Finalizers = %v, want %v", o, o.Finalizers, want)
		}
	}
}

// What's in the forge goes after it, since the forge refuses to delete some
// of it; what runs beside it, and a Gitea, which deletes its Forge, go before.
func TestPlanUninstallForgeContents(t *testing.T) {
	forgeKind := func(plural, kind string) apiResource { return res(forgeGroup, "v1", plural, kind, true) }
	kinds := []apiResource{forgeRes, repoRes, forgeKind("users", "User"), forgeKind("orgs", "Org"),
		forgeKind("migraterepoes", "MigrateRepo"), forgeKind("oauthapps", "OAuthApp"),
		forgeKind("runners", "Runner"), forgeKind("gitea", "Gitea")}
	objs := make([]listed, 0, 2*len(kinds))
	for _, r := range kinds {
		objs = append(objs, crd(r), item(r, DefaultNamespace, "x"))
	}
	got := stages(dryK8s(t).plan(objs, nil))
	want := []string{
		"Gitea's runners and other custom resources: Gitea.hyperspike.io pivot/x, Runner.hyperspike.io pivot/x",
		"Gitea: Forge.hyperspike.io pivot/x",
		"Gitea's users, orgs, repos and OAuth apps: MigrateRepo.hyperspike.io pivot/x, OAuthApp.hyperspike.io pivot/x, " +
			"Org.hyperspike.io pivot/x, Repo.hyperspike.io pivot/x, User.hyperspike.io pivot/x",
	}
	if len(got) < 3 || !reflect.DeepEqual(got[:3], want) {
		t.Errorf("stages:\n%s\nwant first:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

// The application controller is stopped, and gone, before the others are
// scaled down: its self-heal would scale them back up.
func TestUninstallStopOrder(t *testing.T) {
	statefulSetRes := res("apps", "v1", "statefulsets", "StatefulSet", true)
	objs := []listed{
		item(deployRes, "argocd", "argocd-applicationset-controller", tracked("argocd")),
		item(deployRes, "argocd", "argocd-server", tracked("argocd")),
		item(statefulSetRes, "argocd", "argocd-application-controller", tracked("argocd")),
		crd(appRes, tracked("argocd")),
		item(appRes, "argocd", "init"),
	}
	live := make([]*unstructured.Unstructured, 0, len(objs))
	for _, l := range objs {
		live = append(live, l.obj)
	}
	k, client := uninstallK8s(t, live[0], live[1], live[2], live[4])
	plan := k.plan(objs, nil)
	if err := k.Uninstall(&Teardown{Stages: plan.Stages[:1]}, nil); err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, a := range client.Actions() {
		switch a := a.(type) {
		case k8stesting.PatchAction:
			got = append(got, "scale "+a.GetName())
		case k8stesting.GetAction:
			got = append(got, "wait "+a.GetName())
		}
		if len(got) == 3 {
			break
		}
	}
	want := []string{"scale argocd-application-controller", "wait argocd-application-controller",
		"scale argocd-applicationset-controller"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("first actions = %v, want %v", got, want)
	}
}

// On a cluster bootstrapped with Forgejo, the forge's Application is
// forgejo: pivot's, not a user's, so it's stopped with the rest.
func TestPlanUninstallForgejo(t *testing.T) {
	k := dryK8s(t)
	objs := []listed{
		crd(appRes, tracked("argocd")),
		crd(forgeRes),
		crd(repoRes),
		item(appRes, "argocd", "init", byPivot),
		item(appRes, "argocd", "forgejo"),
		item(forgeRes, DefaultNamespace, "forgejo", tracked("forgejo")),
		item(repoRes, DefaultNamespace, "infra", tracked("forgejo")),
		item(nsRes, "", DefaultNamespace, byPivot),
	}
	plan := k.plan(objs, nil)
	want := []string{
		"Stop Argo CD: its Applications, ApplicationSets and AppProjects: " +
			"Application.argoproj.io argocd/forgejo, Application.argoproj.io argocd/init",
		"Gitea: Forge.hyperspike.io pivot/forgejo",
		"Gitea's users, orgs, repos and OAuth apps: Repo.hyperspike.io pivot/infra",
		"Gitea's namespace: Namespace pivot",
		"The components' CustomResourceDefinitions: " +
			"CustomResourceDefinition.apiextensions.k8s.io applications.argoproj.io, " +
			"CustomResourceDefinition.apiextensions.k8s.io forges.hyperspike.io, " +
			"CustomResourceDefinition.apiextensions.k8s.io repoes.hyperspike.io",
	}
	if got := stages(plan); !reflect.DeepEqual(got, want) {
		t.Errorf("stages:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	if len(plan.UserApps) != 0 {
		t.Errorf("UserApps = %v, want none", plan.UserApps)
	}
}

func TestPlanUninstallNothing(t *testing.T) {
	k := dryK8s(t)
	plan := k.plan([]listed{item(secretRes, "kube-system", "token"), item(nsRes, "", "default")}, nil)
	if !plan.Empty() || len(plan.UserApps) > 0 {
		t.Errorf("plan = %+v, want empty", plan)
	}
}

func TestPlanUninstallNamespace(t *testing.T) {
	// pivot run --namespace gitea puts Gitea in gitea, not pivot.
	k, err := NewK8s(t.Context(), dryK8s(t).log, "", "gitea", true)
	if err != nil {
		t.Fatal(err)
	}
	plan := k.plan([]listed{
		item(nsRes, "", "gitea", byPivot),
		item(nsRes, "", DefaultNamespace, byPivot),
	}, nil)
	want := []string{"Gitea's namespace: Namespace gitea", "Other objects pivot created: Namespace pivot"}
	if got := stages(plan); !reflect.DeepEqual(got, want) {
		t.Errorf("stages = %q, want %q", got, want)
	}
}

// uninstallK8s is a K8s whose client is a fake holding objs.
func uninstallK8s(t *testing.T, objs ...runtime.Object) (*K8s, *dynamicfake.FakeDynamicClient) {
	t.Helper()
	listKinds := map[schema.GroupVersionResource]string{}
	for _, r := range []apiResource{nsRes, secretRes, appRes, forgeRes, crdRes, deployRes,
		res("", "v1", "events", "Event", true)} {
		listKinds[r.gvr] = r.kind + "List"
	}
	client := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), listKinds, objs...)
	k := dryK8s(t)
	k.dryRun = false
	k.client = client
	fastRetry(t)
	return k, client
}

func TestUninstall(t *testing.T) {
	app := item(appRes, "argocd", "init", finalizers("resources-finalizer.argocd.argoproj.io", "keep.example.com")).obj
	app.SetResourceVersion("7")
	forge := item(forgeRes, DefaultNamespace, "gitea").obj
	ns := item(nsRes, "", DefaultNamespace).obj
	controller := item(deployRes, "argocd", "argocd-applicationset-controller").obj
	controller.Object["spec"] = map[string]interface{}{"replicas": int64(1)}
	k, client := uninstallK8s(t, app, forge, ns, controller)

	plan := &Teardown{Stages: []Stage{
		{Name: "argo", Stop: []Object{{Group: "apps", Kind: "Deployment", Namespace: "argocd",
			Name: "argocd-applicationset-controller", gvr: deployRes.gvr}}, Objects: []Object{{Group: argoGroup, Kind: "Application", Namespace: "argocd", Name: "init",
			Finalizers: []string{"resources-finalizer.argocd.argoproj.io"}, gvr: appRes.gvr}}},
		{Name: GITEA, Objects: []Object{
			{Group: forgeGroup, Kind: kindForge, Namespace: DefaultNamespace, Name: "gitea", gvr: forgeRes.gvr},
			{Kind: "Namespace", Name: DefaultNamespace, gvr: nsRes.gvr},
			// Already gone.
			{Kind: "Namespace", Name: "gone", gvr: nsRes.gvr},
		}},
	}}
	// The Application keeps its other finalizer until it's deleted, as an
	// API server would.
	var patched []string
	client.PrependReactor("patch", "applications", func(a k8stesting.Action) (bool, runtime.Object, error) {
		patched = append(patched, string(a.(k8stesting.PatchAction).GetPatch()))
		return false, nil, nil
	})
	var started []string
	if err := k.Uninstall(plan, func(s Stage) { started = append(started, s.Name) }); err != nil {
		t.Fatal(err)
	}
	if want := []string{"argo", "gitea"}; !reflect.DeepEqual(started, want) {
		t.Errorf("started = %v, want %v", started, want)
	}
	wantPatch := `{"metadata":{"finalizers":["keep.example.com"],"resourceVersion":"7"}}`
	if len(patched) != 1 || patched[0] != wantPatch {
		t.Errorf("patches = %q, want [%s]", patched, wantPatch)
	}
	// The controller is stopped before anything of Argo CD's is touched.
	var verbs []string
	for _, a := range client.Actions() {
		if a.GetVerb() == "patch" || a.GetVerb() == "delete" {
			verbs = append(verbs, a.GetVerb()+" "+a.GetResource().Resource)
		}
	}
	if len(verbs) < 3 || verbs[0] != "patch deployments" || verbs[1] != "patch applications" ||
		verbs[2] != "delete applications" {
		t.Errorf("first writes = %v, want the scale-down, then the finalizers, then the delete", verbs)
	}
	scaled, err := client.Resource(deployRes.gvr).Namespace("argocd").Get(t.Context(),
		"argocd-applicationset-controller", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if n, _, _ := unstructured.NestedInt64(scaled.Object, "spec", "replicas"); n != 0 {
		t.Errorf("replicas = %d, want 0", n)
	}
	// Deleted in order, each in the foreground.
	var deleted []string
	for _, a := range client.Actions() {
		d, ok := a.(k8stesting.DeleteAction)
		if !ok {
			continue
		}
		deleted = append(deleted, d.GetResource().Resource+"/"+d.GetName())
		if p := d.GetDeleteOptions().PropagationPolicy; p == nil || *p != metav1.DeletePropagationForeground {
			t.Errorf("%s/%s deleted with propagation %v", d.GetResource().Resource, d.GetName(), p)
		}
	}
	if want := []string{"applications/init", "forges/gitea", "namespaces/pivot", "namespaces/gone"}; !reflect.DeepEqual(deleted, want) {
		t.Errorf("deleted = %v, want %v", deleted, want)
	}
}

func TestUninstallStuck(t *testing.T) {
	forge := item(forgeRes, DefaultNamespace, "gitea", finalizers("forge.hyperspike.io/finalizer")).obj
	ns := item(nsRes, "", DefaultNamespace).obj
	k, client := uninstallK8s(t, forge, ns)
	// The finalizer's controller is gone, so the Forge never goes.
	client.PrependReactor("delete", "forges", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, nil
	})
	plan := &Teardown{Stages: []Stage{
		{Name: "Gitea", Objects: []Object{{Group: forgeGroup, Kind: kindForge, Namespace: DefaultNamespace, Name: "gitea", gvr: forgeRes.gvr}}},
		{Name: "next", Objects: []Object{{Kind: "Namespace", Name: DefaultNamespace, gvr: nsRes.gvr}}},
	}}
	err := k.Uninstall(plan, nil)
	if err == nil || !strings.Contains(err.Error(), "forge.hyperspike.io/finalizer") || !strings.Contains(err.Error(), "Gitea") {
		t.Fatalf("err = %v, want one naming the stage and the finalizer", err)
	}
	// The next stage didn't start.
	if _, err := client.Resource(nsRes.gvr).Get(t.Context(), DefaultNamespace, metav1.GetOptions{}); err != nil {
		t.Errorf("namespace pivot: %v, want it kept", err)
	}
}

func TestListAll(t *testing.T) {
	k, client := uninstallK8s(t,
		item(nsRes, "", DefaultNamespace).obj,
		item(secretRes, DefaultNamespace, "a").obj,
		item(secretRes, "kube-system", "b").obj,
		item(res("", "v1", "events", "Event", true), DefaultNamespace, "e").obj,
	)
	client.PrependReactor("list", "forges", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, errors.New("forbidden")
	})
	got, skipped := k.listAll([]apiResource{nsRes, secretRes, forgeRes, res("", "v1", "events", "Event", true)})
	names := make([]string, 0, len(got))
	for _, l := range got {
		names = append(names, l.res.gvr.Resource+":"+l.obj.GetNamespace()+"/"+l.obj.GetName())
	}
	want := []string{"namespaces:/pivot", "secrets:kube-system/b", "secrets:pivot/a"}
	if !reflect.DeepEqual(names, want) {
		t.Errorf("listed %v, want %v", names, want)
	}
	if want := []string{"forges.hyperspike.io"}; !reflect.DeepEqual(skipped, want) {
		t.Errorf("skipped = %v, want %v", skipped, want)
	}
}

func TestListable(t *testing.T) {
	docs := map[string]string{
		"/api": `{"kind":"APIVersions","versions":["v1"]}`,
		"/apis": `{"kind":"APIGroupList","groups":[
			{"name":"apps","versions":[{"groupVersion":"apps/v1","version":"v1"}],
			 "preferredVersion":{"groupVersion":"apps/v1","version":"v1"}},
			{"name":"example.com","versions":[
				{"groupVersion":"example.com/v2","version":"v2"},{"groupVersion":"example.com/v1","version":"v1"}],
			 "preferredVersion":{"groupVersion":"example.com/v2","version":"v2"}},
			{"name":"metrics.k8s.io","versions":[{"groupVersion":"metrics.k8s.io/v1beta1","version":"v1beta1"}],
			 "preferredVersion":{"groupVersion":"metrics.k8s.io/v1beta1","version":"v1beta1"}}]}`,
		"/api/v1": `{"kind":"APIResourceList","groupVersion":"v1","resources":[
			{"name":"namespaces","namespaced":false,"kind":"Namespace","verbs":["list","get","delete"]},
			{"name":"namespaces/status","namespaced":false,"kind":"Namespace","verbs":["get"]},
			{"name":"bindings","namespaced":true,"kind":"Binding","verbs":["create"]}]}`,
		"/apis/apps/v1": `{"kind":"APIResourceList","groupVersion":"apps/v1","resources":[
			{"name":"deployments","namespaced":true,"kind":"Deployment","verbs":["list","delete"]}]}`,
		"/apis/example.com/v2": `{"kind":"APIResourceList","groupVersion":"example.com/v2","resources":[
			{"name":"widgets","namespaced":true,"kind":"Widget","verbs":["list","delete"]}]}`,
		// Not the preferred version, but the only one with gadgets.
		"/apis/example.com/v1": `{"kind":"APIResourceList","groupVersion":"example.com/v1","resources":[
			{"name":"widgets","namespaced":true,"kind":"Widget","verbs":["list","delete"]},
			{"name":"gadgets","namespaced":true,"kind":"Gadget","verbs":["list","delete"]}]}`,
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, ok := docs[r.URL.Path]
		if !ok {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	m, err := newRESTMapper(&rest.Config{Host: srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	got, skipped, err := m.listable()
	if err != nil {
		t.Fatal(err)
	}
	want := []apiResource{
		res("", "v1", "namespaces", "Namespace", false),
		res("apps", "v1", "deployments", "Deployment", true),
		res("example.com", "v2", "widgets", "Widget", true),
		res("example.com", "v1", "gadgets", "Gadget", true),
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("listable = %+v, want %+v", got, want)
	}
	if want := []string{"metrics.k8s.io/v1beta1"}; !reflect.DeepEqual(skipped, want) {
		t.Errorf("skipped = %v, want %v", skipped, want)
	}
}

func TestIsArgoFinalizer(t *testing.T) {
	for f, want := range map[string]bool{
		"resources-finalizer.argocd.argoproj.io":            true,
		"resources-finalizer.argocd.argoproj.io/foreground": true,
		"post-delete-finalizer.argocd.argoproj.io/cleanup":  true,
		"resources-finalizer.argocd.argoproj.io.evil":       false,
		"foregroundDeletion":                                false,
	} {
		if got := isArgoFinalizer(f); got != want {
			t.Errorf("isArgoFinalizer(%q) = %v, want %v", f, got, want)
		}
	}
}

// argocd-agent's principal is stopped before an agent's Applications are
// deleted from the hub: while it runs, it puts them back.
func TestPlanUninstallStopsPrincipal(t *testing.T) {
	k := dryK8s(t)
	plan := k.plan([]listed{
		crd(appRes, tracked("argocd")),
		item(deployRes, "argocd", "argocd-agent-principal", tracked("argocd-agent-principal")),
		item(roleRes, "", "argocd-agent-principal", byPivot, release("argocd-agent-principal")),
		item(appRes, "argocd", "argocd-agent-principal", byPivot),
		item(appRes, "prod-a", "web"),
		item(nsRes, "", "argocd", byPivot),
	}, nil)
	if len(plan.Stages) == 0 || len(plan.Stages[0].Stop) != 1 || plan.Stages[0].Stop[0].Name != "argocd-agent-principal" {
		t.Fatalf("the first stage doesn't stop the principal:\n%s", strings.Join(stages(plan), "\n"))
	}
	if !reflect.DeepEqual(plan.UserApps, []string{"web"}) {
		t.Errorf("UserApps = %v, want only the agent's", plan.UserApps)
	}
	if all := strings.Join(stages(plan), "\n"); !strings.Contains(all, "ClusterRole.rbac.authorization.k8s.io argocd-agent-principal") {
		t.Errorf("the principal's ClusterRole isn't deleted:\n%s", all)
	}
}

// On a hub, pivot uninstall leaves crucible and everything of its: its
// Clusters are live clusters. That holds before Argo CD has tracked what
// pivot applied, and for a hub Cluster any Application syncs.
func TestPlanUninstallKeepsCrucible(t *testing.T) {
	k := dryK8s(t)
	crucibleCluster := res(crucibleGroup, "v1alpha1", "clusters", "Cluster", true)
	seed := res(crucibleGroup, "v1alpha1", "seeds", "Seed", true)
	plan := k.plan([]listed{
		crd(appRes, tracked("argocd")),
		// Applied by pivot run, not yet tracked by Argo CD.
		crd(crucibleCluster, byPivot, release("crucible")),
		crd(seed, tracked("crucible")),
		item(nsRes, "", "crucible-system", byPivot),
		item(roleRes, "", "crucible-manager-role", byPivot, release("crucible")),
		item(deployRes, "crucible-system", "crucible-controller-manager", tracked("crucible"), byPivot),
		// The hub's own Cluster, committed where pivot's init syncs it.
		item(crucibleCluster, "crucible-system", "hub", tracked("init")),
		item(seed, "crucible-system", "prod-a"),
		item(appRes, "argocd", "crucible", finalizers("resources-finalizer.argocd.argoproj.io")),
		item(appRes, "argocd", "init", byPivot),
		// Seeds are in the workloads' namespace, so it stays.
		item(nsRes, "", "workloads", byPivot),
		item(seed, "workloads", "prod-b"),
		// pivot's, so deleted.
		item(certRes, "argocd", "argocd-agent-ca", byPivot),
		item(nsRes, "", "argocd", byPivot),
	}, nil)
	if want := []string{"crucible"}; !reflect.DeepEqual(plan.Kept, want) {
		t.Errorf("Kept = %v, want %v", plan.Kept, want)
	}
	if len(plan.UserApps) != 0 {
		t.Errorf("UserApps = %v; crucible is kept, not a user's", plan.UserApps)
	}
	all := strings.Join(stages(plan), "\n")
	for _, s := range []string{"crucible", "Cluster", "Seed", "seeds", "workloads"} {
		if strings.Contains(all, s) {
			t.Errorf("plan deletes something of crucible's (%s):\n%s", s, all)
		}
	}
	for _, s := range []string{"Application.argoproj.io argocd/init", "Namespace argocd", "argocd-agent-ca"} {
		if !strings.Contains(all, s) {
			t.Errorf("plan doesn't delete %s:\n%s", s, all)
		}
	}
}

// byPivotBare is an object pivot applied or created with nothing but its name:
// the API server keeps no field manager entry for it, only pivot's mark.
func byPivotBare(o *unstructured.Unstructured) {
	o.SetAnnotations(map[string]string{managedAnnotation: fieldManager})
}

// A --secrets openbao run that failed before Argo CD took over leaves
// OpenBao's namespace, with its unseal keys, and its ServiceAccount, both
// bare. They're pivot's by its mark; a bare namespace without it isn't.
func TestPlanUninstallBareObjects(t *testing.T) {
	k := dryK8s(t)
	saRes := res("", "v1", "serviceaccounts", "ServiceAccount", true)
	bao := chart.Releases[chart.VaultOperator]
	objs := []listed{
		item(nsRes, "", bao.Namespace, byPivotBare),
		item(saRes, bao.Namespace, "openbao", byPivotBare),
		item(secretRes, bao.Namespace, "openbao-unseal-keys", byPivot),
		item(nsRes, "", "someone-elses"),
		item(saRes, "someone-elses", "default"),
	}
	want := []string{bao.Name + ": " +
		"Secret " + bao.Namespace + "/openbao-unseal-keys, " +
		"ServiceAccount " + bao.Namespace + "/openbao, " +
		"Namespace " + bao.Namespace}
	if got := stages(k.plan(objs, nil)); !reflect.DeepEqual(got, want) {
		t.Errorf("stages:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

// Argo CD's CRDs, as its chart leaves them on a live cluster, have no
// tracking annotation and no Helm release label. They're still Argo CD's,
// so its Applications go in the first stage, with Argo CD stopped, before
// the forge is deleted. Another argoproj.io CRD, Argo Rollouts', isn't.
func TestPlanUninstallArgoCRDsByName(t *testing.T) {
	k := dryK8s(t)
	rolloutRes := res(argoGroup, "v1alpha1", "rollouts", "Rollout", true)
	objs := []listed{
		crd(appRes, byPivot),
		crd(rolloutRes),
		item(appRes, "argocd", "init", byPivot, finalizers("resources-finalizer.argocd.argoproj.io")),
		item(rolloutRes, "shop", "web"),
		item(deployRes, "argocd", "argocd-server", tracked("argocd")),
		item(forgeRes, DefaultNamespace, "forgejo", tracked("forgejo")),
		crd(forgeRes),
	}
	got := stages(k.plan(objs, nil))
	if len(got) == 0 || !strings.HasPrefix(got[0], "Stop Argo CD") ||
		!strings.Contains(got[0], "Application.argoproj.io argocd/init") {
		t.Fatalf("stages:\n%s\nwant Argo CD stopped, and its Applications deleted, first", strings.Join(got, "\n"))
	}
	all := strings.Join(got, "\n")
	if strings.Contains(all, "rollouts.argoproj.io") || strings.Contains(all, "shop/web") {
		t.Errorf("Argo Rollouts' CRD or a Rollout is in the plan:\n%s", all)
	}
	if !strings.Contains(got[len(got)-1], "applications.argoproj.io") {
		t.Errorf("Argo CD's CRD isn't deleted last:\n%s", all)
	}
}
