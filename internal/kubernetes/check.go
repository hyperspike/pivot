package kubernetes

import (
	"fmt"
	"sort"
	"strings"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	"sigs.k8s.io/cli-utils/pkg/kstatus/status"
)

// Outcome is how a check came out.
type Outcome string

const (
	// Pass is a check that found what pivot needs.
	Pass Outcome = "pass"
	// Warn is a check that found something to look at, which may still
	// work, or that pivot couldn't make for certain.
	Warn Outcome = "warn"
	// Fail is a check that found something pivot run, or the cluster it
	// set up, doesn't work with.
	Fail Outcome = "fail"
)

// Check is the result of one check of pivot check.
type Check struct {
	Name    string  `json:"name"`
	Outcome Outcome `json:"outcome"`
	Detail  string  `json:"detail"`
}

func pass(name, format string, a ...interface{}) Check {
	return Check{Name: name, Outcome: Pass, Detail: fmt.Sprintf(format, a...)}
}

func warn(name, format string, a ...interface{}) Check {
	return Check{Name: name, Outcome: Warn, Detail: fmt.Sprintf(format, a...)}
}

func fail(name, format string, a ...interface{}) Check {
	return Check{Name: name, Outcome: Fail, Detail: fmt.Sprintf(format, a...)}
}

// The API groups of cert-manager and Argo CD, and of admission webhooks
// and policies.
const (
	certManagerGroup = "cert-manager.io"
	argoGroup        = "argoproj.io"
	admissionGroup   = "admissionregistration.k8s.io"
)

// Fields of an object's status.
const (
	statusField = "status"
	reasonField = "reason"
)

var (
	accessReviewsGVR  = schema.GroupVersionResource{Group: "authorization.k8s.io", Version: "v1", Resource: "selfsubjectaccessreviews"}
	storageClassesGVR = schema.GroupVersionResource{Group: "storage.k8s.io", Version: "v1", Resource: "storageclasses"}
	ingressClassesGVR = schema.GroupVersionResource{Group: "networking.k8s.io", Version: "v1", Resource: "ingressclasses"}
	namespacesGVR     = schema.GroupVersionResource{Version: "v1", Resource: "namespaces"}
	certificatesGVR   = schema.GroupVersionResource{Group: certManagerGroup, Version: "v1", Resource: "certificates"}
	clusterIssuersGVR = schema.GroupVersionResource{Group: certManagerGroup, Version: "v1", Resource: "clusterissuers"}
	forgesGVR         = schema.GroupVersionResource{Group: "hyperspike.io", Version: "v1", Resource: "forges"}
	oauthAppsGVR      = schema.GroupVersionResource{Group: "hyperspike.io", Version: "v1", Resource: "oauthapps"}
	appProjectsGVR    = schema.GroupVersionResource{Group: argoGroup, Version: "v1alpha1", Resource: "appprojects"}
	appSetsGVR        = schema.GroupVersionResource{Group: argoGroup, Version: "v1alpha1", Resource: "applicationsets"}
	applicationsGVR   = schema.GroupVersionResource{Group: argoGroup, Version: "v1alpha1", Resource: "applications"}
)

// defaultClassAnnotations mark a default StorageClass; the beta one is
// still honored.
var defaultClassAnnotations = []string{
	"storageclass.kubernetes.io/is-default-class",
	"storageclass.beta.kubernetes.io/is-default-class",
}

// Preflight checks that the cluster can run pivot run: the Kubernetes
// version, cluster-admin rights, a default StorageClass, with a Gateway the
// Gateway API and the GatewayClass, or else an IngressClass, and that no earlier run left its namespaces behind.
func (k *K8s) Preflight() []Check {
	var out []Check
	version, _, err := k.Server()
	if err != nil {
		// Nothing below can work without it.
		return append(out, fail("Kubernetes", "can't reach the API server: %v", err))
	}
	out = append(out, pass("Kubernetes", "API server %s", version))
	out = append(out, k.checkAdmin(), k.checkStorageClass())
	if k.Gateway() != nil {
		out = append(out, k.checkGatewayAPI(), k.checkGatewayClass())
	} else {
		out = append(out, k.checkIngressClass())
	}
	for _, ns := range []string{k.namespace, ARGOCD} {
		out = append(out, k.checkNoNamespace(ns))
	}
	return out
}

// checkAdmin asks the API server whether pivot may do anything to any
// resource, as cluster-admin may.
func (k *K8s) checkAdmin() Check {
	const name = "cluster-admin"
	review := &unstructured.Unstructured{Object: map[string]interface{}{
		APIVERSION: "authorization.k8s.io/v1",
		KIND:       "SelfSubjectAccessReview",
		SPEC: map[string]interface{}{
			"resourceAttributes": map[string]interface{}{"verb": "*", "group": "*", "resource": "*"},
		},
	}}
	res, err := k.client.Resource(accessReviewsGVR).Create(k.ctx, review, metav1.CreateOptions{})
	if err != nil {
		return fail(name, "can't ask the API server: %v", err)
	}
	allowed, _, _ := unstructured.NestedBool(res.Object, statusField, "allowed")
	if allowed {
		return pass(name, "allowed")
	}
	reason, _, _ := unstructured.NestedString(res.Object, statusField, reasonField)
	detail := "not allowed: pivot installs CRDs, ClusterRoles and webhooks, and creates namespaces"
	if reason != "" {
		detail += " (" + reason + ")"
	}
	return fail(name, "%s", detail)
}

// checkStorageClass checks for a default StorageClass: Gitea's and its
// database's PersistentVolumeClaims name no class.
func (k *K8s) checkStorageClass() Check {
	const name = "default StorageClass"
	list, err := k.client.Resource(storageClassesGVR).List(k.ctx, metav1.ListOptions{})
	if err != nil {
		return fail(name, "can't list StorageClasses: %v", err)
	}
	var defaults, all []string
	for _, sc := range list.Items {
		all = append(all, sc.GetName())
		for _, a := range defaultClassAnnotations {
			if sc.GetAnnotations()[a] == "true" {
				defaults = append(defaults, sc.GetName())
				break
			}
		}
	}
	switch {
	case len(defaults) == 1:
		return pass(name, "%s", defaults[0])
	case len(defaults) > 1:
		sort.Strings(defaults)
		return warn(name, "more than one default (%s); Kubernetes picks the newest", strings.Join(defaults, ", "))
	case len(all) > 0:
		sort.Strings(all)
		return fail(name, "none of %s is the default, and Gitea's and Postgres's volumes name no class", strings.Join(all, ", "))
	default:
		return fail(name, "none: Gitea's and Postgres's volumes need one")
	}
}

// checkIngressClass checks for an IngressClass, which is what an ingress
// controller installs; pivot doesn't install one, and the Forge gets an
// Ingress for --remote.
func (k *K8s) checkIngressClass() Check {
	const name = "IngressClass"
	list, err := k.client.Resource(ingressClassesGVR).List(k.ctx, metav1.ListOptions{})
	if err != nil {
		return fail(name, "can't list IngressClasses: %v", err)
	}
	if len(list.Items) == 0 {
		return fail(name, "none: install an ingress controller; the Forge gets an Ingress for --remote")
	}
	names := make([]string, 0, len(list.Items))
	for _, ic := range list.Items {
		n := ic.GetName()
		if ic.GetAnnotations()["ingressclass.kubernetes.io/is-default-class"] == "true" {
			n += " (default)"
		}
		names = append(names, n)
	}
	sort.Strings(names)
	return pass(name, "%s", strings.Join(names, ", "))
}

// gatewayAPIs are the Gateway API kinds pivot run makes, or has the charts
// and forge-operator make, with a Gateway.
var gatewayAPIs = []schema.GroupVersionResource{
	gatewaysGVR, httpRoutesGVR, refGrantsGVR,
	{Group: gatewayGroup, Version: "v1", Resource: "backendtlspolicies"},
}

// checkGatewayAPI checks for the Gateway API's CRDs, which a Gateway
// implementation needs installed but often leaves to the cluster's admin.
func (k *K8s) checkGatewayAPI() Check {
	const name = "Gateway API"
	var missing []string
	for _, gvr := range gatewayAPIs {
		_, err := k.client.Resource(gvr).List(k.ctx, metav1.ListOptions{Limit: 1})
		switch {
		case apierrors.IsNotFound(err):
			missing = append(missing, gvr.Resource+"."+gvr.Group+"/"+gvr.Version)
		case err != nil:
			return fail(name, "can't list %s: %v", gvr.Resource, err)
		}
	}
	if len(missing) > 0 {
		return fail(name, "missing %s: install the Gateway API's standard CRDs, v1.4 or later "+
			"(or run pivot with --expose ingress)", strings.Join(missing, ", "))
	}
	return pass(name, "Gateway, HTTPRoute, ReferenceGrant and BackendTLSPolicy")
}

// checkGatewayClass checks that the GatewayClass pivot's Gateway is of is
// there, and that its controller has accepted it.
func (k *K8s) checkGatewayClass() Check {
	name := "GatewayClass " + k.gatewayClass
	gc, err := k.client.Resource(gatewayClassesGVR).Get(k.ctx, k.gatewayClass, metav1.GetOptions{})
	switch {
	case apierrors.IsNotFound(err):
		return fail(name, "not there: install a Gateway API implementation (Cilium's with "+
			"gatewayAPI.enabled), or pass --gateway-class")
	case err != nil:
		return fail(name, "can't get it: %v", err)
	}
	controller, _, _ := unstructured.NestedString(gc.Object, SPEC, "controllerName")
	conds, _, _ := unstructured.NestedSlice(gc.Object, statusField, conditionsKey)
	for _, c := range conds {
		m, ok := c.(map[string]interface{})
		if !ok || m[TYPE] != "Accepted" {
			continue
		}
		if m[statusField] == "True" {
			return pass(name, "accepted by %s", controller)
		}
		return fail(name, "not accepted by %s: %v", controller, m["message"])
	}
	return warn(name, "%s hasn't accepted it yet", controller)
}

// checkNoNamespace warns about a namespace an earlier run, or another
// install, left: pivot run doesn't reconcile one.
func (k *K8s) checkNoNamespace(ns string) Check {
	name := "namespace " + ns
	_, err := k.client.Resource(namespacesGVR).Get(k.ctx, ns, metav1.GetOptions{})
	switch {
	case apierrors.IsNotFound(err):
		return pass(name, "not there yet")
	case err != nil:
		return fail(name, "can't check: %v", err)
	}
	return warn(name, "already exists; pivot run doesn't reconcile an earlier run "+
		"(see \"Re-running pivot\" in TUTORIAL.md)")
}

// Health checks what pivot run set up: the pivot CA, the Forge, the ACME
// issuer if there is one, Argo CD's OAuthApps, the pivot AppProject and its
// ApplicationSets, that the repo server has imported the keys Argo CD
// trusts, and that every Application in it is synced and healthy.
func (k *K8s) Health() []Check {
	out := []Check{
		k.checkCurrent("pivot CA certificate", certificatesGVR, CertManagerNamespace, CAName),
		k.checkCurrent("pivot CA issuer", clusterIssuersGVR, "", CAName),
		k.checkForge(),
	}
	out = append(out, k.checkACME()...)
	out = append(out, k.checkGateway()...)
	for _, app := range k.ArgoOAuthApps("") {
		out = append(out, k.checkCurrent("OAuthApp "+app.GetName(), oauthAppsGVR, ARGOCD, app.GetName()))
	}
	out = append(out, k.checkExists("AppProject "+Project, appProjectsGVR, ARGOCD, Project, ""))
	out = append(out, k.checkExists("ApplicationSet "+INIT, appSetsGVR, ARGOCD, INIT, ""))
	out = append(out, k.checkExists("ApplicationSet "+ChartsAppSet, appSetsGVR, ARGOCD, ChartsAppSet,
		"repos bootstrapped before charts (#164) have none"))
	out = append(out, k.checkRepoServerKeys())
	return append(out, k.checkApplications()...)
}

// checkACME checks the ACME issuer, and argocd-server's Ingress's
// certificate from it, if pivot run was given --acme-email: there are no
// checks without the issuer. A certificate that isn't ready yet is usually
// a challenge the ACME server can't complete: see its Order and Challenges.
func (k *K8s) checkACME() []Check {
	issuer, c, notFound := k.get("ACME issuer", clusterIssuersGVR, "", ACMEIssuer)
	switch {
	case notFound:
		return nil
	case c != nil:
		return []Check{*c}
	}
	return []Check{
		current("ACME issuer", issuer),
		k.checkCurrent("Argo CD's Ingress certificate", certificatesGVR, ARGOCD, argoIngressTLS),
	}
}

// checkGateway checks that the Gateway's implementation has programmed it,
// and each of its listeners, if pivot run made one: there are no checks
// for Ingresses. A listener that isn't is usually missing its certificate's
// Secret, or the ReferenceGrant that lets the Gateway read it.
func (k *K8s) checkGateway() []Check {
	gw, c, notFound := k.get("Gateway "+GatewayName, gatewaysGVR, k.namespace, GatewayName)
	switch {
	case notFound:
		return nil
	case c != nil:
		return []Check{*c}
	}
	out := []Check{condition("Gateway "+GatewayName, gw.Object, "Programmed")}
	listeners, _, _ := unstructured.NestedSlice(gw.Object, statusField, "listeners")
	for _, l := range listeners {
		m, ok := l.(map[string]interface{})
		if !ok {
			continue
		}
		out = append(out, condition(fmt.Sprintf("Gateway listener %v", m[NAME]), m, "Programmed"))
	}
	return out
}

// condition is a Check of obj's condition of type cond, under
// status.conditions, or for a Gateway's listener status, conditions.
func condition(name string, obj map[string]interface{}, cond string) Check {
	conds, _, _ := unstructured.NestedSlice(obj, statusField, conditionsKey)
	if conds == nil {
		conds, _, _ = unstructured.NestedSlice(obj, conditionsKey)
	}
	for _, c := range conds {
		m, ok := c.(map[string]interface{})
		if !ok || m[TYPE] != cond {
			continue
		}
		if m[statusField] == "True" {
			return pass(name, "%s", cond)
		}
		return fail(name, "not %s: %v: %v", cond, m["reason"], m["message"])
	}
	return warn(name, "no %s condition yet", cond)
}

// get returns the object, or a Check that says why it couldn't, and
// whether that's because it isn't there.
func (k *K8s) get(name string, gvr schema.GroupVersionResource, namespace, obj string) (*unstructured.Unstructured, *Check, bool) {
	var res dynamic.ResourceInterface = k.client.Resource(gvr)
	if namespace != "" {
		res = k.client.Resource(gvr).Namespace(namespace)
	}
	o, err := res.Get(k.ctx, obj, metav1.GetOptions{})
	if err == nil {
		return o, nil, false
	}
	where := obj
	if namespace != "" {
		where = namespace + "/" + obj
	}
	var c Check
	notFound := apierrors.IsNotFound(err)
	if notFound {
		c = fail(name, "%s not found", where)
	} else {
		c = fail(name, "can't read %s: %v", where, err)
	}
	return nil, &c, notFound
}

// checkExists checks that an object exists. If missing is set, an object
// that isn't there is only a warning, for that reason.
func (k *K8s) checkExists(name string, gvr schema.GroupVersionResource, namespace, obj, missing string) Check {
	if _, c, notFound := k.get(name, gvr, namespace, obj); c != nil {
		if missing != "" && notFound {
			return warn(name, "%s; %s", c.Detail, missing)
		}
		return *c
	}
	return pass(name, "exists")
}

// checkCurrent checks that kstatus finds an object current: reconciled,
// and Ready where it has that condition.
func (k *K8s) checkCurrent(name string, gvr schema.GroupVersionResource, namespace, obj string) Check {
	o, c, _ := k.get(name, gvr, namespace, obj)
	if c != nil {
		return *c
	}
	return current(name, o)
}

func current(name string, o *unstructured.Unstructured) Check {
	res, err := status.Compute(o)
	if err != nil {
		return fail(name, "can't read its status: %v", err)
	}
	if res.Status == status.CurrentStatus {
		return pass(name, "ready")
	}
	detail := string(res.Status)
	if res.Message != "" {
		detail += ": " + res.Message
	}
	return fail(name, "%s", detail)
}

// checkForge checks the Forge pivot created, and that it signs commits:
// Argo CD only syncs merges Gitea signed. It finds the Forge first; see
// FindForge.
func (k *K8s) checkForge() Check {
	if _, err := k.FindForge(); err != nil {
		return fail("Forge", "%v", err)
	}
	name := "Forge " + k.namespace + "/" + k.forge
	o, c, _ := k.get(name, forgesGVR, k.namespace, k.forge)
	if c != nil {
		return *c
	}
	if c := current(name, o); c.Outcome != Pass {
		return c
	}
	conds, _, _ := unstructured.NestedSlice(o.Object, statusField, "conditions")
	for _, raw := range conds {
		cond, ok := raw.(map[string]interface{})
		if !ok || cond[TYPE] != "SigningReady" {
			continue
		}
		if cond[statusField] != "True" {
			msg, _ := cond["message"].(string)
			return fail(name, "ready, but not signing commits, so Argo CD won't sync merges: %s", msg)
		}
		return pass(name, "ready and signing commits")
	}
	return warn(name, "ready, but has no SigningReady condition; is forge-operator older than pivot expects?")
}

// checkApplications checks that every Application in the pivot
// AppProject is synced and healthy.
func (k *K8s) checkApplications() []Check {
	list, err := k.client.Resource(applicationsGVR).Namespace(ARGOCD).List(k.ctx, metav1.ListOptions{})
	if apierrors.IsNotFound(err) {
		return []Check{fail("Applications", "the cluster has no Applications API: Argo CD isn't installed")}
	}
	if err != nil {
		return []Check{fail("Applications", "can't list them: %v", err)}
	}
	apps := list.Items
	sort.Slice(apps, func(i, j int) bool { return apps[i].GetName() < apps[j].GetName() })
	var out []Check
	for i := range apps {
		app := &apps[i]
		if project, _, _ := unstructured.NestedString(app.Object, SPEC, "project"); project != Project {
			continue
		}
		out = append(out, application(app))
	}
	if len(out) == 0 {
		return []Check{fail("Applications", "none in the %s AppProject; Argo CD hasn't taken over", Project)}
	}
	return out
}

// application checks one Application's sync and health status.
func application(app *unstructured.Unstructured) Check {
	name := "Application " + app.GetName()
	sync, _, _ := unstructured.NestedString(app.Object, statusField, "sync", statusField)
	health, _, _ := unstructured.NestedString(app.Object, statusField, "health", statusField)
	if sync == "Synced" && health == "Healthy" {
		return pass(name, "Synced, Healthy")
	}
	if sync == "" {
		sync = "Unknown"
	}
	if health == "" {
		health = "Unknown"
	}
	detail := sync + ", " + health
	// Why, where Argo CD says: a condition such as ComparisonError, the
	// last sync's message, or the health message.
	var why []string
	errored := false
	conds, _, _ := unstructured.NestedSlice(app.Object, statusField, "conditions")
	for _, raw := range conds {
		cond, ok := raw.(map[string]interface{})
		if !ok {
			continue
		}
		typ, _ := cond[TYPE].(string)
		// Argo CD's condition types end in Error or Warning; only an
		// error means the Application is broken.
		if !strings.HasSuffix(typ, "Warning") {
			errored = true
		}
		if msg, _ := cond["message"].(string); msg != "" {
			why = append(why, typ+": "+msg)
		}
	}
	phase, _, _ := unstructured.NestedString(app.Object, statusField, "operationState", "phase")
	if phase != "" && phase != "Succeeded" {
		msg, _, _ := unstructured.NestedString(app.Object, statusField, "operationState", "message")
		why = append(why, "last sync "+phase+": "+msg)
	}
	if msg, _, _ := unstructured.NestedString(app.Object, statusField, "health", "message"); msg != "" {
		why = append(why, msg)
	}
	if len(why) > 0 {
		detail += ": " + strings.Join(why, "; ")
	}
	// Progressing, or OutOfSync but Healthy, is normal right after a
	// merge; Degraded, Missing, an error condition or a failed sync isn't.
	settling := health == "Progressing" || sync == "OutOfSync" && health == "Healthy"
	syncOK := phase == "" || phase == "Succeeded" || phase == "Running"
	if settling && syncOK && !errored {
		return warn(name, "%s", detail)
	}
	return fail(name, "%s", detail)
}
