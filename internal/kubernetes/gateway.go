package kubernetes

import (
	"fmt"
	"sort"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

// pivot serves its public hosts through the Gateway API by default: one
// Gateway, GatewayName, in the forge's namespace, of --gateway-class
// (Cilium's by default), with an HTTPS listener for each host.
//
//   - The forge's listener serves forge-operator's certificate,
//     <forge>-gateway-tls, and the Forge's spec.gateway attaches its
//     HTTPRoute to it. forge-operator makes the BackendTLSPolicy that has
//     the Gateway check Gitea's own certificate.
//   - Argo CD's serves argocd-server-ingress-tls, from the argocd
//     namespace, which a ReferenceGrant there lets it read. The Argo CD
//     chart makes the HTTPRoute, and the BackendTLSPolicy that has the
//     Gateway check argocd-server's certificate against the pivot CA, in
//     the ConfigMap ArgoServerCA.
//   - Renovate's, with --renovate, serves renovate-ui-tls, from Renovate's
//     namespace, likewise; its chart makes the HTTPRoute.
//   - The workloads', on a hub, serves gitea-workloads-tls, and pivot makes
//     its HTTPRoute, as it did its Ingress.
//   - With ACME's HTTP-01, a listener on port 80 takes cert-manager's
//     challenge routes.
//
// --expose ingress keeps the Ingresses of class nginx instead.

// Expose is how pivot serves its public hosts: --expose.
type Expose string

const (
	// ExposeGateway serves them through a Gateway; the default.
	ExposeGateway Expose = "gateway"
	// ExposeIngress serves them through Ingresses of class nginx.
	ExposeIngress Expose = "ingress"
)

// ParseExpose reads --expose.
func ParseExpose(s string) (Expose, error) {
	switch e := Expose(s); e {
	case ExposeGateway, ExposeIngress:
		return e, nil
	}
	return "", fmt.Errorf("unknown --expose %q: gateway or ingress", s)
}

const (
	// GatewayName is the Gateway pivot serves its hosts through.
	GatewayName = "pivot"
	// DefaultGatewayClass is Cilium's GatewayClass.
	DefaultGatewayClass = "cilium"
	// ArgoServerCA is the ConfigMap, in argocd, of the CA the Gateway
	// checks argocd-server's certificate against.
	ArgoServerCA = "argocd-server-ca"

	gatewayGroup      = "gateway.networking.k8s.io"
	gatewayAPIVersion = gatewayGroup + "/v1"
	kindGateway       = "Gateway"
	kindHTTPRoute     = "HTTPRoute"
	kindRefGrant      = "ReferenceGrant"
	// The Gateway's listeners, one for each host, and port 80's.
	listenerForge     = "forge"
	listenerArgoCD    = "argocd"
	listenerRenovate  = "renovate"
	listenerWorkloads = "workloads"
	listenerHTTP      = "http"
	nsNameLabel       = "kubernetes.io/metadata.name"
	sectionNameKey    = "sectionName"
	hostnamesKey      = "hostnames"
	parentRefsKey     = "parentRefs"
	groupKey          = "group"
	hostnameKey       = "hostname"
	fromKey           = "from"
	namespacesKey     = "namespaces"
	conditionsKey     = "conditions"
	hostKey           = "host"
	rulesKey          = "rules"
)

var (
	gatewaysGVR       = schema.GroupVersionResource{Group: gatewayGroup, Version: "v1", Resource: "gateways"}
	gatewayClassesGVR = schema.GroupVersionResource{Group: gatewayGroup, Version: "v1", Resource: "gatewayclasses"}
	httpRoutesGVR     = schema.GroupVersionResource{Group: gatewayGroup, Version: "v1", Resource: "httproutes"}
	refGrantsGVR      = schema.GroupVersionResource{Group: gatewayGroup, Version: "v1beta1", Resource: "referencegrants"}
)

// GatewayRef names the Gateway the public hosts' routes attach to.
type GatewayRef struct {
	Name      string
	Namespace string
}

// parentRef is the parentRefs entry of a route on ref's listener section.
func (ref GatewayRef) parentRef(section string) map[string]interface{} {
	return map[string]interface{}{
		groupKey: gatewayGroup, KIND: kindGateway,
		NAME: ref.Name, NAMESPACE: ref.Namespace, sectionNameKey: section,
	}
}

// parentRefs are a route's parentRefs, on ref's listener section.
func (ref GatewayRef) parentRefs(section string) []interface{} {
	return []interface{}{ref.parentRef(section)}
}

// UseGateway serves the public hosts through a Gateway of class; an empty
// class keeps the Ingresses. Call it before anything is created.
func (k *K8s) UseGateway(class string) {
	k.gatewayClass = class
}

// Gateway is the Gateway the public hosts' routes attach to, or nil when
// they are served by Ingresses.
func (k *K8s) Gateway() *GatewayRef {
	if k.gatewayClass == "" {
		return nil
	}
	return &GatewayRef{Name: GatewayName, Namespace: k.namespace}
}

// GatewayHosts are the hosts the Gateway has a listener for. Renovate and
// Workloads are empty without --renovate and off a hub.
type GatewayHosts struct {
	Forge     string
	ArgoCD    string
	Renovate  string
	Workloads string
}

// gatewayObject is the Gateway for h, in the forge's namespace.
func (k *K8s) gatewayObject(h GatewayHosts) *unstructured.Unstructured {
	same := map[string]interface{}{namespacesKey: map[string]interface{}{fromKey: "Same"}}
	from := func(ns string) map[string]interface{} {
		return map[string]interface{}{namespacesKey: map[string]interface{}{
			fromKey:    "Selector",
			"selector": map[string]interface{}{"matchLabels": map[string]interface{}{nsNameLabel: ns}},
		}}
	}
	https := func(name, host, secret, secretNS string, allowed map[string]interface{}) map[string]interface{} {
		ref := map[string]interface{}{groupKey: "", KIND: kindSecret, NAME: secret}
		if secretNS != "" {
			ref[NAMESPACE] = secretNS
		}
		return map[string]interface{}{
			NAME: name, "protocol": "HTTPS", portKey: int64(443), hostnameKey: host,
			"tls": map[string]interface{}{
				"mode": "Terminate", "certificateRefs": []interface{}{ref},
			},
			"allowedRoutes": allowed,
		}
	}
	// forge-operator issues the Forge's listener certificate as
	// <forge>-gateway-tls, and the Hagane's as its public <forge>-tls.
	forgeTLS := k.forge + "-gateway-tls"
	if k.hagane {
		forgeTLS = k.forge + "-tls"
	}
	listeners := []interface{}{
		https(listenerForge, h.Forge, forgeTLS, "", same),
		https(listenerArgoCD, h.ArgoCD, argoIngressTLS, ARGOCD, from(ARGOCD)),
	}
	// Where cert-manager's HTTP-01 challenges are: beside each certificate.
	challenges := []string{k.namespace, ARGOCD}
	if h.Renovate != "" {
		listeners = append(listeners,
			https(listenerRenovate, h.Renovate, renovateUICert, renovateNamespace(), from(renovateNamespace())))
		challenges = append(challenges, renovateNamespace())
	}
	if h.Workloads != "" {
		listeners = append(listeners, https(listenerWorkloads, h.Workloads, WorkloadGitIngress+"-tls", "", same))
	}
	if k.acme != nil && k.acme.Solver != DNS01 {
		sort.Strings(challenges)
		values := make([]interface{}, 0, len(challenges))
		for _, ns := range challenges {
			values = append(values, ns)
		}
		listeners = append(listeners, map[string]interface{}{
			NAME: listenerHTTP, "protocol": "HTTP", portKey: int64(80),
			"allowedRoutes": map[string]interface{}{namespacesKey: map[string]interface{}{
				fromKey: "Selector",
				"selector": map[string]interface{}{"matchExpressions": []interface{}{map[string]interface{}{
					"key": nsNameLabel, "operator": "In", "values": values,
				}}},
			}},
		})
	}
	return &unstructured.Unstructured{Object: map[string]interface{}{
		APIVERSION: gatewayAPIVersion,
		KIND:       kindGateway,
		METADATA:   map[string]interface{}{NAME: GatewayName, NAMESPACE: k.namespace},
		SPEC: map[string]interface{}{
			"gatewayClassName": k.gatewayClass,
			"listeners":        listeners,
		},
	}}
}

// CreateGateway creates the Gateway for h, which goes in the forge's
// directory. Call it after CreateGitea, whose file it adds to.
func (k *K8s) CreateGateway(h GatewayHosts) error {
	if k.gatewayClass == "" {
		return nil
	}
	gw := k.gatewayObject(h)
	if err := k.create(gatewaysGVR, gw); err != nil {
		return err
	}
	k.list[GITEA] = append(k.list[GITEA], gw)
	return nil
}

// secretGrant is the ReferenceGrant, in namespace, that lets the Gateway
// in gatewayNS serve the Secret secret.
func secretGrant(namespace, secret, gatewayNS string) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]interface{}{
		APIVERSION: gatewayGroup + "/v1beta1",
		KIND:       kindRefGrant,
		METADATA:   map[string]interface{}{NAME: GatewayName + "-gateway", NAMESPACE: namespace},
		SPEC: map[string]interface{}{
			fromKey: []interface{}{map[string]interface{}{
				groupKey: gatewayGroup, KIND: kindGateway, NAMESPACE: gatewayNS,
			}},
			"to": []interface{}{map[string]interface{}{
				groupKey: "", KIND: kindSecret, NAME: secret,
			}},
		},
	}}
}

// argoServerCA is the ConfigMap of the CA the Gateway checks
// argocd-server's certificate against; ca is empty in a dry run.
func argoServerCA(ca []byte) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]interface{}{
		APIVERSION: "v1",
		KIND:       "ConfigMap",
		METADATA:   map[string]interface{}{NAME: ArgoServerCA, NAMESPACE: ARGOCD},
		DATA:       map[string]interface{}{caCertKey: string(ca)},
	}}
}

// CertManagerGatewaySettings are the values pivot generates for
// cert-manager with a Gateway: its Gateway API support, which HTTP-01's
// gatewayHTTPRoute solver needs. It needs the Gateway API's CRDs, so it's
// off for --expose ingress.
func CertManagerGatewaySettings() map[string]interface{} {
	return map[string]interface{}{configKey: map[string]interface{}{
		APIVERSION:         "controller.config.cert-manager.io/v1alpha1",
		KIND:               "ControllerConfiguration",
		"enableGatewayAPI": true,
	}}
}

// ForgePublicHost is forge's public host: its spec.gateway.host, or with an
// Ingress its spec.ingress.host. It's empty if it has neither.
func ForgePublicHost(forge *unstructured.Unstructured) string {
	if host, _, _ := unstructured.NestedString(forge.Object, SPEC, "gateway", hostKey); host != "" {
		return host
	}
	host, _, _ := unstructured.NestedString(forge.Object, SPEC, "ingress", hostKey)
	return host
}
