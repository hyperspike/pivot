package kubernetes

import (
	"github.com/pkg/errors"
	goyaml "gopkg.in/yaml.v2"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// A hub's crucible-operator issues each workload cluster's argocd-agent a
// client certificate from AgentCAName, and gives the agent that CA to
// verify the principal with. The CA is an intermediate of the pivot CA,
// so crucible-operator, which reads its key, never holds the pivot CA's:
// a leaked agent CA lets someone pose as an agent or the principal, not
// as Gitea or argocd-server.
//
// Each agent keeps the CA's certificate as its trust anchor, so it lasts
// long and keeps its key when cert-manager renews it. An agent's own
// certificate lasts a year, and each renewal hands it the current CA, so
// every agent has the renewed CA long before the old one expires.
const (
	// AgentCAName is the agent CA's Certificate and Secret, in the argocd
	// namespace: crucible-operator's default --agent-ca-secret, and where
	// argocd-agent's principal reads its CA.
	AgentCAName = "argocd-agent-ca"
	// agentCADuration is five years; cert-manager renews it a third of
	// the way before it expires.
	agentCADuration = "43800h"
	agentCAList     = "agent-ca"

	// durationKey and usagesKey are a Certificate's spec.duration and
	// spec.usages, and usageSign the usage all of pivot's have.
	durationKey = "duration"
	usagesKey   = "usages"
	usageSign   = "digital signature"
)

// AgentCACertificate is the agent CA: a CA Certificate issued by the pivot
// CA, whose key is kept when it's renewed.
func AgentCACertificate() *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]interface{}{
		APIVERSION: certManagerGroup + "/v1",
		KIND:       kindCertificate,
		METADATA:   map[string]interface{}{NAME: AgentCAName, NAMESPACE: ARGOCD},
		SPEC: map[string]interface{}{
			"isCA":        true,
			"commonName":  AgentCAName,
			secretNameKey: AgentCAName,
			durationKey:   agentCADuration,
			"privateKey": map[string]interface{}{
				"algorithm":      "ECDSA",
				"size":           int64(256),
				"rotationPolicy": "Never",
			},
			usagesKey:   []interface{}{"cert sign", "crl sign", usageSign},
			"issuerRef": clusterIssuerRef(CAName),
		},
	}}
}

// CreateAgentCA issues the agent CA from the pivot CA. The pivot CA and the
// argocd namespace must exist. crucible-operator reads the Secret when it
// launches a seed, so CreateAgentCA doesn't wait for it to be issued.
func (k *K8s) CreateAgentCA() error {
	cert := AgentCACertificate()
	k.list[agentCAList] = []*unstructured.Unstructured{cert}
	k.record(cert)
	return k.retry("cert-manager webhook", func() error { return k.create(certificatesGVR, cert) })
}

// AgentCAYAML returns the agent CA's Certificate, for the infra repo.
func (k *K8s) AgentCAYAML() ([]byte, error) {
	if len(k.list[agentCAList]) == 0 {
		return nil, errors.New("no objects to write, you may need to run CreateAgentCA first")
	}
	y, err := goyaml.Marshal(k.list[agentCAList][0].Object)
	return append([]byte("---\n"), y...), errors.Wrap(err, "")
}
