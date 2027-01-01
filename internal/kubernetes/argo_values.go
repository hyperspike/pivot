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
	// PublicRoots, with ACME, are the roots the certificates of GiteaHost
	// and ArgoHost chain to: the ACME server's (ACME.Roots). They're nil
	// when those certificates are from the pivot CA.
	PublicRoots []byte
	// Notify, if set, is where Argo CD Notifications sends word of failed
	// syncs and degraded Applications.
	Notify *Notify
	// Profile sizes Argo CD's components; see Profile.argoValues.
	Profile Profile
	// Gateway, if set, is the Gateway argocd-server is served through, in
	// place of an Ingress.
	Gateway *GatewayRef
}

// gatewayValues are argocd-server's values for s.Gateway: an HTTPRoute on
// its listener for ArgoHost, and a BackendTLSPolicy, since argocd-server
// serves TLS itself, that checks its certificate (ArgoServerCertificate)
// for its in-cluster host against the pivot CA, in ArgoServerCA. The
// Gateway serves argocd-server-ingress-tls at ArgoHost.
func (s ArgoSettings) gatewayValues(server map[string]interface{}) {
	server["httproute"] = map[string]interface{}{
		enabledKey:    true,
		parentRefsKey: s.Gateway.parentRefs(listenerArgoCD),
		hostnamesKey:  []interface{}{s.ArgoHost},
	}
	server["backendTLSPolicy"] = map[string]interface{}{
		enabledKey: true,
		"targetRefs": []interface{}{map[string]interface{}{
			groupKey: "", KIND: "Service", NAME: "argocd-server", sectionNameKey: "https",
		}},
		"validation": map[string]interface{}{
			hostnameKey: ArgoServerHost,
			"caCertificateRefs": []interface{}{map[string]interface{}{
				groupKey: "", KIND: "ConfigMap", NAME: ArgoServerCA,
			}},
		},
	}
}

// ingressTLS sets the tls of argocd-server's Ingress: argocd-server-tls,
// or with PublicRoots the Ingress's own certificate, argocd-server-ingress-tls.
func (s ArgoSettings) ingressTLS(ingress map[string]interface{}) {
	if len(s.PublicRoots) == 0 {
		// The chart's tls takes its certificate from argocd-server-tls.
		ingress["tls"] = true
		return
	}
	ingress["extraTls"] = []interface{}{map[string]interface{}{
		"hosts":      []interface{}{s.ArgoHost},
		"secretName": argoIngressTLS,
	}}
}

// publicCA is what GiteaHost's certificate is checked against.
func (s ArgoSettings) publicCA() []byte {
	if len(s.PublicRoots) > 0 {
		return s.PublicRoots
	}
	return s.CA
}

// joinPEM joins PEM bundles, each ending in a newline.
func joinPEM(bundles ...[]byte) []byte {
	var out []byte
	for _, b := range bundles {
		if len(b) == 0 {
			continue
		}
		out = append(out, b...)
		if b[len(b)-1] != '\n' {
			out = append(out, '\n')
		}
	}
	return out
}

// Values returns s as Argo CD chart values:
//   - global.domain, which sets argocd-cm's url, and the host of
//     argocd-server's Ingress
//   - with Gateway, argocd-server's HTTPRoute and BackendTLSPolicy
//     (gatewayValues), and otherwise:
//   - argocd-server's Ingress, on forge-operator's ingress class, with the
//     argocd-server-tls certificate from the pivot CA, which also names
//     ArgoHost (ArgoServerCertificate), or with PublicRoots the ACME
//     certificate argocd-server-ingress-tls. argocd-server serves TLS
//     itself, so the ingress controller talks HTTPS to it.
//   - SSO through Gitea at https://GiteaHost, in argocd-cm's oidc.config.
//     The client credentials are references to the OAuthApps' Secrets, not
//     values. The local admin account is left enabled as a break-glass
//     login.
//   - RBAC in argocd-rbac-cm: the infra org's admin team are Argo CD
//     admins, its readers team read-only, and anyone else who signs in has
//     no access.
//   - argocd-tls-certs-cm, trusting the pivot CA for Gitea's hosts. With
//     PublicRoots, GiteaHost is trusted with them instead, and the
//     in-cluster host with both: Argo CD checks the registry's token
//     endpoint, at GiteaHost, with the in-cluster host's CAs.
//   - argocd-gpg-keys-cm, holding Keys
//   - with Notify, the notifications controller's service, triggers,
//     templates and subscription (Notify.NotificationSettings). Its
//     credentials are references to NotificationsSecret, which pivot
//     makes, so the chart doesn't.
//   - on a hub with Agents, argocd-server's --application-namespaces, so it
//     shows the Applications of every agent. It's a flag and not the
//     application.namespaces setting, which the application controller reads
//     too: an agent's Applications are its cluster's to reconcile, and the
//     hub's controller must leave them alone.
//   - what Profile sizes: with ProfileCutdown, Dex and (without Notify) the
//     notifications controller off; with ProfileHA, replicas and
//     PodDisruptionBudgets for argocd-server, the repo server and the
//     ApplicationSet controller.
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
		RootCA:          string(s.publicCA()),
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
	if !s.Forge.SSO() {
		// No one signs in through the forge, so only the local admin
		// does (docs/design/hagane.md).
		delete(configs, "cm")
		delete(configs, "rbac")
	}
	certs := map[string]interface{}{}
	if len(s.CA) > 0 {
		certs[s.InClusterHost] = string(joinPEM(s.CA, s.PublicRoots))
		if s.WorkloadGitHost != "" {
			certs[s.WorkloadGitHost] = string(s.CA)
		}
	}
	if ca := s.publicCA(); len(ca) > 0 {
		certs[s.GiteaHost] = string(ca)
	}
	if len(certs) > 0 {
		configs["tls"] = map[string]interface{}{"certificates": certs}
	}
	if len(s.Keys) > 0 {
		configs["gpg"] = map[string]interface{}{"keys": gpgKeyData(s.Keys)}
	}
	server := map[string]interface{}{}
	if s.Gateway != nil {
		s.gatewayValues(server)
	} else {
		ingress := map[string]interface{}{
			enabledKey:         true,
			"ingressClassName": ingressClass,
			ANNOTATIONS:        map[string]interface{}{nginxBackendProtocol: "HTTPS"},
		}
		s.ingressTLS(ingress)
		server["ingress"] = ingress
	}
	if s.Agents {
		server["extraArgs"] = []string{"--application-namespaces=*"}
	}
	values := map[string]interface{}{
		"global":  map[string]interface{}{"domain": s.ArgoHost},
		"configs": configs,
		SERVER:    server,
	}
	if s.Notify != nil {
		n, err := s.Notify.NotificationSettings()
		if err != nil {
			return nil, err
		}
		values["notifications"] = n
	}
	s.Profile.argoValues(values, s.Notify != nil)
	return values, nil
}
