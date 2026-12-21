package kubernetes

import (
	"github.com/pkg/errors"
	goyaml "gopkg.in/yaml.v2"
)

// ArgoSettings are the Argo CD settings pivot generates for this cluster.
// Values turns them into values for the Argo CD chart, which pivot installs
// Argo CD with and commits to argocd/values.yaml.
type ArgoSettings struct {
	// ArgoHost is the host Argo CD is served at.
	ArgoHost string
	// Forge is the forge Argo CD signs people in through. It only names
	// the sign-in button.
	Forge Forge
	// GiteaHost is Gitea's public host (--remote). It's the OIDC issuer,
	// and the realm Gitea's registry sends clients to for a token.
	GiteaHost string
	// InClusterHost is Gitea's in-cluster host, which Argo CD pulls the
	// infra repo and the charts from.
	InClusterHost string
	// CA is the pivot CA, which Gitea's certificates are issued from. It's
	// nil in a dry run.
	CA []byte
	// Keys are the keys Argo CD trusts to sign the infra repo's commits.
	Keys []GPGKey
	// Agents is whether workload clusters' agents connect to this hub, and
	// keep their Applications in namespaces of their own.
	Agents bool
	// WorkloadGitHost is the host workload clusters pull their repos from,
	// if this is a hub. argocd-server does too, to look up the commit to
	// sync.
	WorkloadGitHost string
}

// Values returns s as Argo CD chart values:
//   - global.domain, which sets argocd-cm's url, and the host of
//     argocd-server's Ingress
//   - argocd-server's Ingress, on forge-operator's ingress class, with the
//     argocd-server-tls certificate from the pivot CA, which also names
//     ArgoHost (ArgoServerCertificate). argocd-server serves TLS itself, so
//     the ingress controller talks HTTPS to it.
//   - SSO through Gitea at https://GiteaHost, in argocd-cm's oidc.config.
//     The client credentials are references to the OAuthApps' Secrets, not
//     values. The local admin account is left enabled as a break-glass
//     login.
//   - RBAC in argocd-rbac-cm: the infra org's admin team are Argo CD
//     admins, its readers team read-only, and anyone else who signs in has
//     no access.
//   - argocd-tls-certs-cm, trusting the pivot CA for Gitea's hosts
//   - argocd-gpg-keys-cm, holding Keys
//   - on a hub with Agents, argocd-server's --application-namespaces, so it
//     shows the Applications of every agent. It's a flag and not the
//     application.namespaces setting, which the application controller reads
//     too: an agent's Applications are its cluster's to reconcile, and the
//     hub's controller must leave them alone.
func (s ArgoSettings) Values() (map[string]interface{}, error) {
	// #nosec G117 -- clientSecret is a $secret:key reference Argo CD resolves, not a value
	oidc, err := goyaml.Marshal(oidcConfig{
		Name: s.Forge.Title(),
		// The forge's issuer is its ROOT_URL without the trailing slash
		// (Gitea 1.27 and Forgejo 17 alike), and Argo CD's go-oidc refuses
		// a provider whose discovery document names any other issuer.
		Issuer:          "https://" + s.GiteaHost,
		ClientID:        "$" + ArgoOAuthSecret + ":clientID",
		ClientSecret:    "$" + ArgoOAuthSecret + ":clientSecret",
		CLIClientID:     "$" + ArgoCLIOAuthSecret + ":clientID",
		RequestedScopes: []string{"openid", "profile", "email", "groups"},
		RootCA:          string(s.CA),
	})
	if err != nil {
		return nil, errors.Wrap(err, "")
	}
	configs := map[string]interface{}{
		"cm": map[string]interface{}{"oidc.config": string(oidc)},
		"rbac": map[string]interface{}{
			"scopes": "[groups]",
			"policy.csv": "g, " + infraOrg + ":" + AdminTeam + ", role:admin\n" +
				"g, " + infraOrg + ":" + ReadersTeam + ", role:readonly\n",
		},
	}
	if len(s.CA) > 0 {
		certs := map[string]interface{}{
			s.InClusterHost: string(s.CA),
			s.GiteaHost:     string(s.CA),
		}
		if s.WorkloadGitHost != "" {
			certs[s.WorkloadGitHost] = string(s.CA)
		}
		configs["tls"] = map[string]interface{}{"certificates": certs}
	}
	if len(s.Keys) > 0 {
		configs["gpg"] = map[string]interface{}{"keys": gpgKeyData(s.Keys)}
	}
	server := map[string]interface{}{
		"ingress": map[string]interface{}{
			"enabled":          true,
			"ingressClassName": ingressClass,
			ANNOTATIONS:        map[string]interface{}{nginxBackendProtocol: "HTTPS"},
			// The chart's tls takes its certificate from argocd-server-tls.
			"tls": true,
		},
	}
	if s.Agents {
		server["extraArgs"] = []string{"--application-namespaces=*"}
	}
	values := map[string]interface{}{
		"global":  map[string]interface{}{"domain": s.ArgoHost},
		"configs": configs,
		SERVER:    server,
	}
	return values, nil
}
