package kubernetes

import (
	"encoding/base64"
	"encoding/json"

	"github.com/pkg/errors"
	goyaml "gopkg.in/yaml.v2"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
)

// Gitea tells Argo CD about each push to the infra repo, so a merge is
// applied within seconds instead of at Argo CD's next poll (#230).
//
//   - argocd-server gets a certificate from the pivot CA, in the
//     argocd-server-tls Secret it serves with when that exists. Its
//     Ingress serves the same one at --argocd-host, or with ACME another,
//     argocd-server-ingress-tls, from the ACME server. The Gateway always
//     serves argocd-server-ingress-tls, from the ACME server or the pivot
//     CA.
//   - The Forge trusts the pivot CA for its own requests
//     (spec.trustCertIssuer), and lets webhooks reach ArgoServerHost
//     (spec.webhookHosts).
//   - The infra Repo has a gogs webhook to ArgoWebhookURL, signed with a
//     secret that's also argocd-secret's webhook.gogs.secret. Argo CD reads
//     the Gogs format for Gitea; a gogs hook sends only X-Gogs-Event, so
//     Argo CD can't take it for a GitHub one.
//
// The secret is never committed: pivot creates ArgoWebhookSecret and
// patches argocd-secret directly, as it does the password Secrets.
const (
	// ArgoServerHost is argocd-server's in-cluster host.
	ArgoServerHost = "argocd-server." + ARGOCD + ".svc"
	// ArgoWebhookURL is Argo CD's webhook endpoint.
	ArgoWebhookURL = "https://" + ArgoServerHost + "/api/webhook"
	// ArgoWebhookSecret, in the pivot namespace, holds the secret Gitea
	// signs the infra repo's webhook with.
	ArgoWebhookSecret = "argocd-webhook" // #nosec G101 -- a Secret name, not a credential
	// argoServerTLS is the Secret argocd-server serves with when it exists,
	// in place of its self-signed certificate.
	argoServerTLS = "argocd-server-tls"
	// argoSecret and argoWebhookKey are where Argo CD reads the secret
	// Gitea and Gogs webhooks are signed with.
	argoSecret     = "argocd-secret"
	argoWebhookKey = "webhook.gogs.secret"
	webhookKey     = "secret"
	webhookCert    = "webhook"
)

// ArgoServerCertificate is argocd-server's certificate from the pivot CA,
// for its in-cluster names, so Gitea can verify it, and for argoHost, where
// its Ingress serves it. With an empty argoHost it names only the
// in-cluster names, for when the Ingress has a certificate of its own.
func ArgoServerCertificate(argoHost string) *unstructured.Unstructured {
	names := []interface{}{
		"argocd-server",
		"argocd-server." + ARGOCD,
		ArgoServerHost,
	}
	if argoHost != "" {
		names = append(names, argoHost)
	}
	return &unstructured.Unstructured{Object: map[string]interface{}{
		APIVERSION: certManagerGroup + "/v1",
		KIND:       kindCertificate,
		METADATA:   map[string]interface{}{NAME: argoServerTLS, NAMESPACE: ARGOCD},
		SPEC: map[string]interface{}{
			secretNameKey: argoServerTLS,
			"issuerRef":   clusterIssuerRef(CAName),
			"dnsNames":    names,
		},
	}}
}

// argoWebhook is the infra Repo's webhook to Argo CD.
func argoWebhook() map[string]interface{} {
	return map[string]interface{}{
		"url":         ArgoWebhookURL,
		TYPE:          "gogs",
		"contentType": "json",
		"events":      []interface{}{"push"},
		"secretRef":   map[string]interface{}{NAME: ArgoWebhookSecret, "key": webhookKey},
	}
}

// LegacyWebhookHosts is the [webhook] ALLOWED_HOST_LIST pivot used to set
// in the Forge's spec.config, before forge-operator wrote it from
// spec.webhookHosts. Gitea 28 ignores it: pivot upgrade moves it.
const LegacyWebhookHosts = "external," + ArgoServerHost

// WebhookHosts are the Forge's spec.webhookHosts: argocd-server, which
// forge-operator admits in the form the forge release reads.
func WebhookHosts() []interface{} {
	return []interface{}{ArgoServerHost}
}

// CreateArgoWebhook issues argocd-server's certificate, for its in-cluster
// names and argoHost (with ACME, the certificate for argoHost is its
// Ingress's own, from ACMEIssuer), and stores secret where Gitea signs the
// infra repo's webhook with it. Argo CD's namespace and the pivot namespace
// must exist; the Repo that uses the secret is created after. Argo CD
// needn't be installed yet: TrustArgoWebhook gives it the secret once it is.
func (k *K8s) CreateArgoWebhook(argoHost, secret string) error {
	certs := []*unstructured.Unstructured{ArgoServerCertificate(argoHost)}
	// The Gateway serves a certificate of its own at argoHost, as the
	// Ingress does with ACME: the Gateway is in another namespace, which
	// a ReferenceGrant lets read only that Secret, not argocd-server's.
	if k.acme != nil || k.Gateway() != nil {
		certs = []*unstructured.Unstructured{ArgoServerCertificate(""), argoIngressCertificate(argoHost, k.publicIssuer())}
	}
	k.list[webhookCert] = certs
	for _, cert := range certs {
		k.record(cert)
		if err := k.retry("cert-manager webhook", func() error { return k.create(certificatesGVR, cert) }); err != nil {
			return err
		}
	}
	s := &unstructured.Unstructured{Object: map[string]interface{}{
		APIVERSION: "v1",
		KIND:       "Secret",
		METADATA:   map[string]interface{}{NAME: ArgoWebhookSecret, NAMESPACE: k.namespace},
		TYPE:       "Opaque",
		"stringData": map[string]interface{}{
			webhookKey: secret,
		},
	}}
	return k.create(secretsGVR, s)
}

// TrustArgoWebhook stores secret in argocd-secret, where Argo CD checks the
// infra repo's webhook with it. Argo CD must be installed.
func (k *K8s) TrustArgoWebhook(secret string) error {
	if k.dryRun {
		k.log.Infow("Dry run: Patching resource", NAMESPACE, ARGOCD, KIND, "Secret", NAME, argoSecret)
		return nil
	}
	// A merge patch adds the key and leaves the rest, such as the
	// server.secretkey Argo CD generates. Argo CD's own sync applies
	// server-side and doesn't own the key, so self-heal leaves it.
	patch, err := json.Marshal(map[string]interface{}{DATA: map[string]interface{}{
		argoWebhookKey: base64.StdEncoding.EncodeToString([]byte(secret)),
	}})
	if err != nil {
		return errors.Wrap(err, "")
	}
	_, err = k.client.Resource(secretsGVR).Namespace(ARGOCD).Patch(
		k.ctx, argoSecret, types.MergePatchType, patch, metav1.PatchOptions{FieldManager: fieldManager})
	return errors.Wrapf(err, "patching %s/%s", ARGOCD, argoSecret)
}

// ArgoWebhookYAML returns the objects CreateArgoWebhook created that belong
// in the infra repo: argocd-server's certificate, and with ACME its
// Ingress's.
func (k *K8s) ArgoWebhookYAML() ([]byte, error) {
	if len(k.list[webhookCert]) == 0 {
		return nil, errors.New("no objects to write, you may need to run CreateArgoWebhook first")
	}
	var out []byte
	for _, cert := range k.list[webhookCert] {
		y, err := goyaml.Marshal(cert.Object)
		if err != nil {
			return nil, errors.Wrap(err, "")
		}
		out = append(append(out, "---\n"...), y...)
	}
	return out, nil
}

// CreateArgoGateway lets the Gateway serve argocd-server-ingress-tls, with
// a ReferenceGrant, and check argocd-server's certificate against ca, the
// pivot CA, in ArgoServerCA, which the Argo CD chart's BackendTLSPolicy
// names. Without a Gateway it does nothing. Call it after
// CreateArgoWebhook, whose file it adds to; ca is nil in a dry run.
func (k *K8s) CreateArgoGateway(ca []byte) error {
	gw := k.Gateway()
	if gw == nil {
		return nil
	}
	grant := secretGrant(ARGOCD, argoIngressTLS, gw.Namespace)
	if err := k.create(refGrantsGVR, grant); err != nil {
		return err
	}
	cm := argoServerCA(ca)
	if err := k.create(configMapsGVR, cm); err != nil {
		return err
	}
	k.list[webhookCert] = append(k.list[webhookCert], grant, cm)
	return nil
}
