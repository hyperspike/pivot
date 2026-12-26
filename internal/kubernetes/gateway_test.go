package kubernetes

import (
	"context"
	"errors"
	"reflect"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

const testWorkloadsHost = "workloads.example.com"

func TestParseExpose(t *testing.T) {
	for in, want := range map[string]Expose{"gateway": ExposeGateway, "ingress": ExposeIngress} {
		if got, err := ParseExpose(in); err != nil || got != want {
			t.Errorf("ParseExpose(%q) = %q, %v", in, got, err)
		}
	}
	if _, err := ParseExpose("route"); err == nil {
		t.Error("ParseExpose took route")
	}
}

// gatewayK8s is a dry-run K8s that serves the public hosts through a
// Cilium Gateway.
func gatewayK8s(t *testing.T) *K8s {
	t.Helper()
	k := dryK8s(t)
	if k.Gateway() != nil {
		t.Fatal("a Gateway before UseGateway")
	}
	k.UseGateway(DefaultGatewayClass)
	return k
}

// listeners maps the Gateway's listeners by name.
func listeners(t *testing.T, gw *unstructured.Unstructured) map[string]map[string]interface{} {
	t.Helper()
	list, _, _ := unstructured.NestedSlice(gw.Object, SPEC, "listeners")
	out := map[string]map[string]interface{}{}
	for _, l := range list {
		m := l.(map[string]interface{})
		out[m[NAME].(string)] = m
	}
	return out
}

// The Forge has spec.gateway, on the forge's listener, with the
// certificate its Ingress would have had, and no spec.ingress.
func TestCreateGiteaGateway(t *testing.T) {
	k := gatewayK8s(t)
	if err := k.CreateGitea(Forgejo, "pivot", "p", "r", giteaHost, false); err != nil {
		t.Fatal(err)
	}
	forge := k.list[GITEA][0]
	if _, ok, _ := unstructured.NestedMap(forge.Object, SPEC, "ingress"); ok {
		t.Error("the Forge has spec.ingress with a Gateway")
	}
	if got := ForgePublicHost(forge); got != giteaHost {
		t.Errorf("ForgePublicHost = %q", got)
	}
	refs, _, _ := unstructured.NestedSlice(forge.Object, SPEC, "gateway", parentRefsKey)
	want := []interface{}{map[string]interface{}{NAME: GatewayName, sectionNameKey: listenerForge}}
	if !reflect.DeepEqual(refs, want) {
		t.Errorf("parentRefs = %v, want %v", refs, want)
	}
	issuer, _, _ := unstructured.NestedString(forge.Object, SPEC, "gateway", "certificate", "issuer")
	if issuer != CAName {
		t.Errorf("the forge's Gateway certificate is from %q, want %s", issuer, CAName)
	}
}

func TestCreateGateway(t *testing.T) {
	k := dryK8s(t)
	if err := k.CreateGateway(GatewayHosts{Forge: giteaHost}); err != nil || len(k.list[GITEA]) != 0 {
		t.Errorf("CreateGateway with Ingresses: %v, %v", err, k.list[GITEA])
	}

	k = gatewayK8s(t)
	if err := k.CreateGateway(GatewayHosts{Forge: giteaHost, ArgoCD: testArgoHost}); err != nil {
		t.Fatal(err)
	}
	gw := k.list[GITEA][0]
	if gw.GetName() != GatewayName || gw.GetNamespace() != k.Namespace() {
		t.Errorf("Gateway %s/%s", gw.GetNamespace(), gw.GetName())
	}
	if class, _, _ := unstructured.NestedString(gw.Object, SPEC, "gatewayClassName"); class != DefaultGatewayClass {
		t.Errorf("gatewayClassName = %q", class)
	}
	ls := listeners(t, gw)
	if len(ls) != 2 || ls[listenerForge] == nil || ls[listenerArgoCD] == nil {
		t.Fatalf("listeners %v, want the forge's and Argo CD's", ls)
	}
	if ls[listenerForge][hostnameKey] != giteaHost || ls[listenerArgoCD][hostnameKey] != testArgoHost {
		t.Errorf("hostnames %v and %v", ls[listenerForge][hostnameKey], ls[listenerArgoCD][hostnameKey])
	}
	refs, _, _ := unstructured.NestedSlice(ls[listenerArgoCD], "tls", "certificateRefs")
	ref := refs[0].(map[string]interface{})
	if ref[NAME] != argoIngressTLS || ref[NAMESPACE] != ARGOCD {
		t.Errorf("Argo CD's listener serves %v", ref)
	}
	refs, _, _ = unstructured.NestedSlice(ls[listenerForge], "tls", "certificateRefs")
	if ref := refs[0].(map[string]interface{}); ref[NAME] != k.ForgeName()+"-gateway-tls" || ref[NAMESPACE] != nil {
		t.Errorf("the forge's listener serves %v, want forge-operator's certificate", ref)
	}
	from, _, _ := unstructured.NestedString(ls[listenerArgoCD], "allowedRoutes", "namespaces", "from")
	ns, _, _ := unstructured.NestedString(ls[listenerArgoCD], "allowedRoutes", "namespaces", "selector",
		"matchLabels", nsNameLabel)
	if from != "Selector" || ns != ARGOCD {
		t.Errorf("Argo CD's listener takes routes from %s %s, want argocd's alone", from, ns)
	}

	// Renovate, workloads and HTTP-01 add theirs.
	k = gatewayK8s(t)
	roots, _ := KnownRoots(LetsEncrypt)
	if err := k.UseACME(&ACME{Email: testEmail, Server: LetsEncrypt, Solver: HTTP01, Roots: roots}); err != nil {
		t.Fatal(err)
	}
	if err := k.CreateGateway(GatewayHosts{Forge: giteaHost, ArgoCD: testArgoHost,
		Renovate: "renovate.example.com", Workloads: testWorkloadsHost}); err != nil {
		t.Fatal(err)
	}
	ls = listeners(t, k.list[GITEA][0])
	for _, name := range []string{listenerRenovate, listenerWorkloads, listenerHTTP} {
		if ls[name] == nil {
			t.Errorf("no %s listener: %v", name, ls)
		}
	}
	if ls[listenerHTTP]["port"] != int64(80) || ls[listenerHTTP]["protocol"] != "HTTP" {
		t.Errorf("HTTP-01's listener %v", ls[listenerHTTP])
	}
	exprs, _, _ := unstructured.NestedSlice(ls[listenerHTTP], "allowedRoutes", "namespaces", "selector", "matchExpressions")
	got := exprs[0].(map[string]interface{})["values"]
	want := []interface{}{ARGOCD, k.Namespace(), renovateNamespace()}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("HTTP-01's listener takes challenges from %v, want %v", got, want)
	}
}

// With a Gateway, argocd-server's certificate leaves out --argocd-host,
// which the Gateway serves argocd-server-ingress-tls for, from the pivot CA
// without ACME; CreateArgoGateway adds the ReferenceGrant and the CA.
func TestCreateArgoGateway(t *testing.T) {
	k := dryK8s(t)
	if err := k.CreateArgoGateway([]byte("ca")); err != nil || len(k.list[webhookCert]) != 0 {
		t.Errorf("CreateArgoGateway with Ingresses: %v, %v", err, k.list[webhookCert])
	}

	k = gatewayK8s(t)
	if err := k.CreateArgoWebhook(testArgoHost, "w"); err != nil {
		t.Fatal(err)
	}
	if err := k.CreateArgoGateway([]byte("ca")); err != nil {
		t.Fatal(err)
	}
	objs := k.list[webhookCert]
	if len(objs) != 4 {
		t.Fatalf("%d objects, want two certificates, the ReferenceGrant and the CA", len(objs))
	}
	server, _, _ := unstructured.NestedStringSlice(objs[0].Object, SPEC, "dnsNames")
	for _, n := range server {
		if n == testArgoHost {
			t.Errorf("argocd-server-tls names %s", n)
		}
	}
	issuer, _, _ := unstructured.NestedString(objs[1].Object, SPEC, "issuerRef", NAME)
	if objs[1].GetName() != argoIngressTLS || issuer != CAName {
		t.Errorf("the Gateway's certificate is %s from %s", objs[1].GetName(), issuer)
	}
	grant := objs[2]
	from, _, _ := unstructured.NestedSlice(grant.Object, SPEC, "from")
	to, _, _ := unstructured.NestedSlice(grant.Object, SPEC, "to")
	if grant.GetKind() != kindRefGrant || grant.GetNamespace() != ARGOCD ||
		from[0].(map[string]interface{})[NAMESPACE] != k.Namespace() ||
		to[0].(map[string]interface{})[NAME] != argoIngressTLS {
		t.Errorf("ReferenceGrant %v", grant.Object)
	}
	if ca, _, _ := unstructured.NestedString(objs[3].Object, DATA, caCertKey); objs[3].GetName() != ArgoServerCA || ca != "ca" {
		t.Errorf("CA ConfigMap %v", objs[3].Object)
	}
}

func TestArgoValuesGateway(t *testing.T) {
	gw := &GatewayRef{Name: GatewayName, Namespace: DefaultNamespace}
	v, err := ArgoSettings{ArgoHost: testArgoHost, GiteaHost: giteaHost, Gateway: gw}.Values()
	if err != nil {
		t.Fatal(err)
	}
	server := v[SERVER].(map[string]interface{})
	if _, ok := server["ingress"]; ok {
		t.Error("argocd-server has an Ingress with a Gateway")
	}
	hosts, _, _ := unstructured.NestedSlice(server, "httproute", hostnamesKey)
	refs, _, _ := unstructured.NestedSlice(server, "httproute", parentRefsKey)
	if !reflect.DeepEqual(hosts, []interface{}{testArgoHost}) ||
		!reflect.DeepEqual(refs, gw.parentRefs(listenerArgoCD)) {
		t.Errorf("httproute %v", server["httproute"])
	}
	host, _, _ := unstructured.NestedString(server, "backendTLSPolicy", "validation", "hostname")
	cas, _, _ := unstructured.NestedSlice(server, "backendTLSPolicy", "validation", "caCertificateRefs")
	if host != ArgoServerHost || cas[0].(map[string]interface{})[NAME] != ArgoServerCA {
		t.Errorf("backendTLSPolicy %v", server["backendTLSPolicy"])
	}
}

func TestRenovateSettingsGateway(t *testing.T) {
	gw := &GatewayRef{Name: GatewayName, Namespace: DefaultNamespace}
	s := Renovate{Host: "renovate.example.com", Remote: giteaHost, Gateway: gw}.Settings("id")
	if _, ok := s["ingress"]; ok {
		t.Error("the UI has an Ingress with a Gateway")
	}
	route := s["route"].(map[string]interface{})
	if !reflect.DeepEqual(route[hostnamesKey], []interface{}{"renovate.example.com"}) ||
		!reflect.DeepEqual(route[parentRefsKey], gw.parentRefs(listenerRenovate)) {
		t.Errorf("route %v", route)
	}
	if _, ok := (Renovate{Host: "renovate.example.com"}).Settings("id")["ingress"]; !ok {
		t.Error("no Ingress without a Gateway")
	}
}

func TestWorkloadGitGateway(t *testing.T) {
	k := gatewayK8s(t)
	w := WorkloadGit{Host: testWorkloadsHost, AllowFrom: []string{"10.0.0.0/8"}}
	if err := k.CreateWorkloadGit(w, "pivot", "r", nil); !errors.Is(err, ErrAllowFromGateway) {
		t.Errorf("CreateWorkloadGit with --workload-allow-from: %v", err)
	}
	if err := k.CreateGitea(Forgejo, "pivot", "p", "r", giteaHost, false); err != nil {
		t.Fatal(err)
	}
	w.AllowFrom = nil
	if err := k.CreateWorkloadGit(w, "pivot", "r", nil); err != nil {
		t.Fatal(err)
	}
	route := k.list[GITEA][len(k.list[GITEA])-1]
	if route.GetKind() != kindHTTPRoute || route.GetName() != WorkloadGitIngress {
		t.Fatalf("%s %s, want the HTTPRoute", route.GetKind(), route.GetName())
	}
	hosts, _, _ := unstructured.NestedStringSlice(route.Object, SPEC, hostnamesKey)
	rules, _, _ := unstructured.NestedSlice(route.Object, SPEC, "rules")
	rule := rules[0].(map[string]interface{})
	path, _, _ := unstructured.NestedString(rule["matches"].([]interface{})[0].(map[string]interface{}), PATH, "value")
	backend := rule["backendRefs"].([]interface{})[0].(map[string]interface{})
	if !reflect.DeepEqual(hosts, []string{w.Host}) || path != "/"+Workloads ||
		backend[NAME] != k.ForgeName() || backend["port"] != int64(forgeHTTPSPort) {
		t.Errorf("HTTPRoute %v", route.Object[SPEC])
	}
}

func TestACMEIssuerGateway(t *testing.T) {
	gw := &GatewayRef{Name: GatewayName, Namespace: DefaultNamespace}
	issuer := ACMEIssuerObject(&ACME{Email: "e", Server: LetsEncrypt, Solver: HTTP01}, gw)
	solvers, _, _ := unstructured.NestedSlice(issuer.Object, SPEC, "acme", "solvers")
	refs, _, _ := unstructured.NestedSlice(solvers[0].(map[string]interface{}), "http01", "gatewayHTTPRoute", parentRefsKey)
	if !reflect.DeepEqual(refs, gw.parentRefs(listenerHTTP)) {
		t.Errorf("solver %v", solvers[0])
	}
}

func TestCheckGatewayClass(t *testing.T) {
	k, _ := checkK8s(t)
	k.UseGateway(DefaultGatewayClass)
	if c := k.checkGatewayClass(); c.Outcome != Fail {
		t.Errorf("no GatewayClass: %v", c)
	}
	accepted := map[string]interface{}{
		SPEC:   map[string]interface{}{"controllerName": "io.cilium/gateway-controller"},
		STATUS: conditions(cond("Accepted", "True", "")),
	}
	k, _ = checkK8s(t, obj(gatewayAPIVersion, "GatewayClass", "", DefaultGatewayClass, accepted))
	k.UseGateway(DefaultGatewayClass)
	if c := k.checkGatewayClass(); c.Outcome != Pass {
		t.Errorf("an accepted GatewayClass: %v", c)
	}
}

func TestCheckGateway(t *testing.T) {
	k, _ := checkK8s(t)
	if got := k.checkGateway(); len(got) != 0 {
		t.Errorf("checks without a Gateway: %v", got)
	}
	status := conditions(cond("Programmed", "True", ""))
	status["listeners"] = []interface{}{
		map[string]interface{}{NAME: listenerForge, conditionsKey: []interface{}{cond("Programmed", "True", "")}},
		map[string]interface{}{NAME: listenerArgoCD, conditionsKey: []interface{}{cond("Programmed", "False", "no cert")}},
	}
	// Made through gatewaysGVR: the fake client would guess "gatewaies".
	k, client := checkK8s(t)
	if _, err := client.Resource(gatewaysGVR).Namespace(k.Namespace()).Create(context.Background(),
		obj(gatewayAPIVersion, kindGateway, k.Namespace(), GatewayName, map[string]interface{}{STATUS: status}),
		metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	got := k.checkGateway()
	if len(got) != 3 || got[0].Outcome != Pass || got[1].Outcome != Pass || got[2].Outcome != Fail {
		t.Errorf("checks %v, want the Gateway and its forge listener to pass and Argo CD's to fail", got)
	}
}
