package kubernetes

import (
	"github.com/pkg/errors"
	goyaml "gopkg.in/yaml.v2"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

const (
	// ArgoOAuthSecret holds the client credentials of the Argo CD UI's
	// OAuth2 application in the forge. It keeps its Gitea name, whatever
	// the forge, for the clusters pivot has already made.
	ArgoOAuthSecret = "argocd-gitea-oauth" // #nosec G101 -- a Secret name, not a credential
	// ArgoCLIOAuthSecret holds the client ID of the public OAuth2
	// application `argocd login --sso` signs in through.
	ArgoCLIOAuthSecret = "argocd-cli-gitea-oauth" // #nosec G101 -- a Secret name, not a credential
	// ArgoCLIRedirect is where `argocd login --sso` listens for the callback.
	ArgoCLIRedirect = "http://localhost:8085/auth/callback"
	// AdminTeam and ReadersTeam are the infra org's teams, which Gitea,
	// Forgejo and Hagane report in the groups claim as "<org>:<team>".
	AdminTeam   = "admin"
	ReadersTeam = "readers"
	infraOrg    = "infra"
	sso         = "sso"
	// forgeAPIVersion is forge-operator's API group and version.
	forgeAPIVersion = "hyperspike.io/v1"
)

func (k *K8s) oauthApp(name, secretName string, redirectURIs []string, confidential bool) *unstructured.Unstructured {
	uris := make([]interface{}, 0, len(redirectURIs))
	for _, u := range redirectURIs {
		uris = append(uris, u)
	}
	instance := map[string]interface{}{NAME: k.forge, NAMESPACE: k.namespace}
	if k.hagane {
		// On a Hagane it's an enterprise app; skipSecondaryAuthorization
		// makes it trusted, so no one is asked to consent to Argo CD.
		instance[KIND] = KindHagane
	}
	return &unstructured.Unstructured{Object: map[string]interface{}{
		APIVERSION: forgeAPIVersion,
		KIND:       "OAuthApp",
		METADATA:   map[string]interface{}{NAME: name, NAMESPACE: ARGOCD},
		SPEC: map[string]interface{}{
			instanceKey:                  instance,
			"redirectURIs":               uris,
			"confidential":               confidential,
			"skipSecondaryAuthorization": true,
			"secretName":                 secretName,
			// Argo CD only resolves $<secret>:<key> references from
			// Secrets in its namespace carrying this label.
			"secretLabels": map[string]interface{}{"app.kubernetes.io/part-of": ARGOCD},
		},
	}}
}

// ArgoOAuthApps returns the OAuthApps Argo CD signs users in to the forge
// through: a confidential client for the UI at https://argoHost, and a
// public (PKCE) client for the argocd CLI. Both live in the argocd
// namespace, so their Secrets are readable by Argo CD.
func (k *K8s) ArgoOAuthApps(argoHost string) []*unstructured.Unstructured {
	return []*unstructured.Unstructured{
		k.oauthApp(ARGOCD, ArgoOAuthSecret, []string{"https://" + argoHost + "/auth/callback"}, true),
		k.oauthApp(ARGOCD+"-cli", ArgoCLIOAuthSecret, []string{ArgoCLIRedirect}, false),
	}
}

// CreateArgoSSO creates the OAuthApps from ArgoOAuthApps. The OAuthApp CRD
// (forge-operator) and the forge must already exist.
func (k *K8s) CreateArgoSSO(argoHost string) error {
	k.list[sso] = k.ArgoOAuthApps(argoHost)
	for _, obj := range k.list[sso] {
		k.record(obj)
		if err := k.createForge("oauthapps", obj); err != nil {
			return err
		}
	}
	return nil
}

// ArgoSSOYAML returns the objects CreateArgoSSO created, as YAML for the
// infra repo.
func (k *K8s) ArgoSSOYAML() ([]byte, error) {
	if len(k.list[sso]) == 0 {
		return nil, errors.New("no objects to write, you may need to run CreateArgoSSO first")
	}
	var out []byte
	for _, obj := range k.list[sso] {
		y, err := goyaml.Marshal(obj.Object)
		if err != nil {
			return nil, errors.Wrap(err, "")
		}
		out = append(out, "---\n"...)
		out = append(out, y...)
	}
	return out, nil
}

// oidcConfig is Argo CD's oidc.config, in the order Argo CD documents it.
type oidcConfig struct {
	Name            string   `yaml:"name"`
	Issuer          string   `yaml:"issuer"`
	ClientID        string   `yaml:"clientID"`
	ClientSecret    string   `yaml:"clientSecret"`
	CLIClientID     string   `yaml:"cliClientID"`
	RequestedScopes []string `yaml:"requestedScopes"`
	RootCA          string   `yaml:"rootCA,omitempty"`
}
