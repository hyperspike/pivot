package kubernetes

import (
	"bytes"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/pem"
	"net"

	"github.com/pkg/errors"
	goyaml "gopkg.in/yaml.v2"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

// On a hub, argocd-agent's principal runs beside Argo CD, and each workload
// cluster's agent connects to it. It needs:
//
//   - A server certificate from the agent CA, the one agents trust. Its
//     Secret is also what the principal checks agents' certificates with:
//     the principal trusts both the tls.crt and the ca.crt of the Secret
//     it's given, and cert-manager makes a certificate's ca.crt the CA that
//     issued it. AgentCAName's own Secret would add the pivot CA to that, and
//     let any certificate the pivot CA issued pose as an agent.
//   - A CA of its own for the resource proxy, which argocd-server asks for a
//     workload's live resources. A client of the proxy can name any agent, so
//     an agent's certificate mustn't be one.
//   - A key to sign its tokens with, which isn't committed.
//   - To reach Argo CD's Redis, which a NetworkPolicy of Argo CD's chart
//     keeps to Argo CD's own pods.
const (
	// PrincipalTLS is the principal's certificate and its Secret.
	PrincipalTLS = "argocd-agent-principal-tls"
	// PrincipalFile holds what PrincipalYAML returns, in the infra repo.
	PrincipalFile = "principal.yaml"
	// principalName is the principal's release, and so its Service and the
	// name its pods are labelled with.
	principalName = "argocd-agent-principal"
	// proxyCAName is the resource proxy's CA and its Secret.
	proxyCAName = "argocd-agent-proxy-ca"
	// proxyTLS is the resource proxy's certificate, for proxyHost, at the
	// name the chart looks for.
	proxyTLS  = "argocd-agent-resource-proxy-tls"
	proxyHost = "argocd-agent-resource-proxy"
	// proxyClient is argocd-server's certificate for the proxy. The
	// principal copies it into the cluster Secret of each agent.
	proxyClient = "argocd-agent-proxy-client"
	// principalJWT holds the key the principal signs tokens with.
	principalJWT    = "argocd-agent-jwt"
	principalJWTKey = "jwt.key"
	principalList   = "principal"

	// The principal reads the proxy's certificate only when it starts, and
	// doesn't refresh the client certificate it copied, so neither can be
	// short-lived. Both stay inside the hub.
	proxyCADuration   = "87600h"
	proxyCertDuration = "43800h"
)

var (
	issuersGVR         = schema.GroupVersionResource{Group: certManagerGroup, Version: "v1", Resource: "issuers"}
	networkPoliciesGVR = schema.GroupVersionResource{Group: "networking.k8s.io", Version: "v1", Resource: "networkpolicies"}
)

// argoObject is an object in the argocd namespace.
func argoObject(apiVersion, kind, name string, spec map[string]interface{}) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]interface{}{
		APIVERSION: apiVersion,
		KIND:       kind,
		METADATA:   map[string]interface{}{NAME: name, NAMESPACE: ARGOCD},
		SPEC:       spec,
	}}
}

// PrincipalObjects are what the principal needs beside its chart, in the
// order to create them. agentHost is the DNS name or IP address workload
// clusters reach it at.
func PrincipalObjects(agentHost string) []*unstructured.Unstructured {
	const certManagerV1 = certManagerGroup + "/v1"
	issuer := func(name string, spec map[string]interface{}) *unstructured.Unstructured {
		return argoObject(certManagerV1, "Issuer", name, spec)
	}
	caIssuer := func(secret string) *unstructured.Unstructured {
		return issuer(secret, map[string]interface{}{"ca": map[string]interface{}{secretNameKey: secret}})
	}
	issuerRef := func(name string) map[string]interface{} {
		return map[string]interface{}{NAME: name, KIND: "Issuer", "group": certManagerGroup}
	}
	cert := func(name, issuer string, spec map[string]interface{}) *unstructured.Unstructured {
		spec[secretNameKey] = name
		spec["issuerRef"] = issuerRef(issuer)
		spec["privateKey"] = map[string]interface{}{
			"algorithm": "ECDSA", "size": int64(256), "rotationPolicy": "Always",
		}
		return argoObject(certManagerV1, "Certificate", name, spec)
	}
	// names are the names a Service of the hub's is reached at.
	names := func(service string) []interface{} {
		return []interface{}{service, service + "." + ARGOCD, service + "." + ARGOCD + ".svc"}
	}

	server := map[string]interface{}{usagesKey: []interface{}{usageSign, "server auth"}}
	if net.ParseIP(agentHost) != nil {
		server["ipAddresses"] = []interface{}{agentHost}
		server["dnsNames"] = names(principalName)
	} else {
		server["dnsNames"] = append([]interface{}{agentHost}, names(principalName)...)
	}

	const selfSigned = proxyCAName + "-selfsigned"
	return []*unstructured.Unstructured{
		caIssuer(AgentCAName),
		cert(PrincipalTLS, AgentCAName, server),
		issuer(selfSigned, map[string]interface{}{"selfSigned": map[string]interface{}{}}),
		cert(proxyCAName, selfSigned, map[string]interface{}{
			"isCA":       true,
			"commonName": proxyCAName,
			durationKey:  proxyCADuration,
			usagesKey:    []interface{}{"cert sign", "crl sign", usageSign},
		}),
		caIssuer(proxyCAName),
		cert(proxyTLS, proxyCAName, map[string]interface{}{
			"dnsNames":  names(proxyHost),
			durationKey: proxyCertDuration,
			usagesKey:   []interface{}{usageSign, "server auth"},
		}),
		cert(proxyClient, proxyCAName, map[string]interface{}{
			"commonName": "argocd-server",
			durationKey:  proxyCertDuration,
			usagesKey:    []interface{}{usageSign, "client auth"},
		}),
		argoObject("networking.k8s.io/v1", "NetworkPolicy", "argocd-agent-principal-redis", map[string]interface{}{
			"podSelector": map[string]interface{}{"matchLabels": map[string]interface{}{
				"app.kubernetes.io/name": "argocd-redis",
			}},
			"policyTypes": []interface{}{"Ingress"},
			"ingress": []interface{}{map[string]interface{}{
				"from": []interface{}{map[string]interface{}{
					"podSelector": map[string]interface{}{"matchLabels": map[string]interface{}{
						"app.kubernetes.io/name": principalName,
					}},
				}},
				"ports": []interface{}{map[string]interface{}{"port": int64(6379), "protocol": "TCP"}},
			}},
		}),
	}
}

// CreatePrincipal creates what the principal needs beside its chart, for
// agents that reach it at agentHost. The agent CA must be created first. It
// doesn't wait for the certificates: the principal restarts until they're
// there.
func (k *K8s) CreatePrincipal(agentHost string) error {
	if agentHost == "" {
		return errors.New("no host for workload clusters' agents to connect to")
	}
	objs := PrincipalObjects(agentHost)
	k.list[principalList] = objs
	gvrs := map[string]schema.GroupVersionResource{
		"Issuer": issuersGVR, "Certificate": certificatesGVR, "NetworkPolicy": networkPoliciesGVR,
	}
	for _, obj := range objs {
		k.record(obj)
		gvr := gvrs[obj.GetKind()]
		if err := k.retry("cert-manager webhook", func() error { return k.create(gvr, obj) }); err != nil {
			return err
		}
	}
	key, err := signingKeyPEM()
	if err != nil {
		return err
	}
	return k.create(secretsGVR, &unstructured.Unstructured{Object: map[string]interface{}{
		APIVERSION:   "v1",
		KIND:         "Secret",
		METADATA:     map[string]interface{}{NAME: principalJWT, NAMESPACE: ARGOCD},
		TYPE:         "Opaque",
		"stringData": map[string]interface{}{principalJWTKey: string(key)},
	}})
}

// signingKeyPEM generates a key for the principal to sign its tokens with:
// RSA in PKCS#8, as argocd-agentctl jwt create-key makes.
func signingKeyPEM() ([]byte, error) {
	key, err := rsa.GenerateKey(rand.Reader, 4096)
	if err != nil {
		return nil, errors.Wrap(err, "generating the principal's signing key")
	}
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return nil, errors.Wrap(err, "encoding the principal's signing key")
	}
	return pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}), nil
}

// PrincipalYAML returns the objects CreatePrincipal created that belong in
// the infra repo: all but the signing key.
func (k *K8s) PrincipalYAML() ([]byte, error) {
	if len(k.list[principalList]) == 0 {
		return nil, errors.New("no objects to write, you may need to run CreatePrincipal first")
	}
	var b bytes.Buffer
	for _, obj := range k.list[principalList] {
		y, err := goyaml.Marshal(obj.Object)
		if err != nil {
			return nil, errors.Wrap(err, "")
		}
		b.WriteString("---\n")
		b.Write(y)
	}
	return b.Bytes(), nil
}
