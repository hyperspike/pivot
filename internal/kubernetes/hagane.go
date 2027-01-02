package kubernetes

import (
	"fmt"
	"strings"
	"time"

	"github.com/pkg/errors"
	goyaml "gopkg.in/yaml.v2"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

// Hagane mode: pivot run --forge hagane. See docs/design/hagane.md for what
// differs from Forgejo and why.

// haganesGVR is forge-operator's Hagane kind.
var (
	haganesGVR = schema.GroupVersionResource{Group: "hyperspike.io", Version: "v1", Resource: "haganes"}
	usersGVR   = schema.GroupVersionResource{Group: "hyperspike.io", Version: "v1", Resource: "users"}
)

const (
	// HaganeBootstrapToken is the name of the pivot bot's token, which
	// pivot run pushes git and charts with, and opens pull requests with.
	HaganeBootstrapToken = "bootstrap"
	// HaganeChartsRepo is the repo in the infra org whose registry holds the
	// charts: Hagane's registry is per repo, <host>/<owner>/<repo>/<image>,
	// not per owner as Gitea's is.
	HaganeChartsRepo = "charts"
	// HaganeHTTPPort is the port hagane serve listens on in its pod, plain
	// HTTP; the Ingress terminates TLS.
	HaganeHTTPPort = "8080"
	// haganeContainer is serve's container in its pod.
	haganeContainer = "hagane"
	// haganeServeLabel marks the pods running hagane serve.
	haganeServeLabel = "hyperspike.io/hagane-serve"

	// argoGitCredsToken and argoChartCredsToken are the argocd bot's
	// tokens, which forge-operator writes as Argo CD credential templates
	// and rewrites at each rotation (Hagane's tokens last 30 days at most).
	argoGitCredsToken   = "git"
	argoChartCredsToken = "charts"
)

// UseHagane makes the K8s run Hagane mode: CreateHagane rather than
// CreateGitea, and Argo CD's repository credentials from forge-operator.
func (k *K8s) UseHagane() {
	k.hagane = true
}

// IsHagane is whether the K8s runs Hagane mode.
func (k *K8s) IsHagane() bool {
	return k.hagane
}

// HaganeBootstrapSecret is the Secret, in the forge's namespace, of the pivot
// bot's bootstrap token: forge-operator's default name for user's token.
func HaganeBootstrapSecret(user string) string {
	return user + "-" + HaganeBootstrapToken + "-token"
}

// haganeObject returns the Hagane: one gitdb node, in gitdb's single-node
// profile; a registry for the charts; the same Ingress the Forge has; and
// OpenPGP signing of the commits gitdb makes, merges above all. Its size
// is the profile's: see Profile.haganeCellRouters.
func (k *K8s) haganeObject(domain string) *unstructured.Unstructured {
	h := &unstructured.Unstructured{Object: map[string]interface{}{
		APIVERSION: forgeAPIVersion,
		KIND:       KindHagane,
		METADATA: map[string]interface{}{
			NAME:      k.forge,
			NAMESPACE: k.namespace,
			LABELS:    map[string]interface{}{ForgeLabel: forgeLabelValue},
		},
		SPEC: map[string]interface{}{
			"version": HaganeVersion,
			"ingress": map[string]interface{}{
				hostKey: domain,
				// As the Forge's: image layers and large pushes are
				// over ingress-nginx's 1 MB default.
				"annotations": map[string]interface{}{IngressBodySizeAnnotation: "0"},
				"certificate": map[string]interface{}{
					"issuer":     k.publicIssuer(),
					"issuerKind": kindClusterIssuer,
				},
			},
			"gitdb": map[string]interface{}{
				"version":  GitdbVersion,
				"replicas": int64(1),
			},
			// The charts pivot pushes, which Argo CD pulls.
			"registry": map[string]interface{}{},
			"signing":  map[string]interface{}{"format": "openpgp"},
			// argocd-server, which the infra repo's webhook goes to,
			// and whose certificate is from the pivot CA.
			"webhookHosts": WebhookHosts(),
			"trustCA":      map[string]interface{}{NAME: haganeTrustCA},
		},
	}}
	if n := k.profile.haganeCellRouters(); n > 0 {
		gitdb := h.Object[SPEC].(map[string]interface{})["gitdb"].(map[string]interface{})
		gitdb["routers"] = n
	}
	return h
}

// haganeTrustCA is the Secret, beside the Hagane, of the pivot CA's
// certificate, which the Hagane trusts for its webhooks to argocd-server.
const haganeTrustCA = "pivot-ca"

// haganeTrustCASecret holds ca, the pivot CA's certificate: public, so it's
// committed with the Hagane.
func (k *K8s) haganeTrustCASecret(ca []byte) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]interface{}{
		APIVERSION:    "v1",
		KIND:          kindSecret,
		METADATA:      map[string]interface{}{NAME: haganeTrustCA, NAMESPACE: k.namespace},
		TYPE:          secretOpaque,
		stringDataKey: map[string]interface{}{"ca.crt": string(ca)},
	}}
}

// haganeExposure moves spec's ingress to a gateway, as CreateGitea does for
// the Forge, when the K8s serves through a Gateway: an HTTPRoute on its
// listener for domain, with the same certificate.
func (k *K8s) haganeExposure(h *unstructured.Unstructured, domain string) {
	gw := k.Gateway()
	if gw == nil {
		return
	}
	spec := h.Object[SPEC].(map[string]interface{})
	ingress := spec["ingress"].(map[string]interface{})
	delete(spec, "ingress")
	spec["gateway"] = map[string]interface{}{
		parentRefsKey: []interface{}{map[string]interface{}{NAME: gw.Name, sectionNameKey: listenerForge}},
		"host":        domain,
		"certificate": ingress["certificate"],
	}
}

// haganeBot returns a bot User on the Hagane, in namespace, with tokens.
func (k *K8s) haganeBot(name, namespace, email string, tokens []interface{}) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]interface{}{
		APIVERSION: forgeAPIVersion,
		KIND:       kindUser,
		METADATA:   map[string]interface{}{NAME: name, NAMESPACE: namespace},
		SPEC: map[string]interface{}{
			botKey:      true,
			emailKey:    email,
			tokensKey:   tokens,
			instanceKey: map[string]interface{}{KIND: KindHagane, NAME: k.forge, NAMESPACE: k.namespace},
		},
	}}
}

// argoCredsToken is one of the argocd bot's tokens, written as an Argo CD
// credential template for every repository whose URL starts with prefix.
// Credential templates aren't scoped to a project, as pivot's repository
// Secrets are: the AppProjects' sourceRepos decide what each may pull.
func argoCredsToken(name, kind, prefix string, scopes []interface{}) map[string]interface{} {
	// No username: forge-operator writes the bot's login under it itself.
	data := map[string]interface{}{ // #nosec G101 -- a template placeholder, not a credential
		TYPE:        kind,
		urlKey:      prefix,
		passwordKey: "{{ .Token }}",
	}
	return map[string]interface{}{
		NAME:          name,
		scopesKey:     scopes,
		secretNameKey: "argocd-" + name + "-creds",
		"secretTemplate": map[string]interface{}{
			LABELS: map[string]interface{}{"argocd.argoproj.io/secret-type": "repo-creds"}, // #nosec G101 -- a Secret type label, not a credential
			"data": data,
		},
	}
}

// CreateHagane creates the Hagane, with a certificate from the pivot CA,
// and what pivot needs in it: the bot user, which pivot run works as; the
// argocd bot, in Argo CD's namespace, whose tokens forge-operator writes as
// Argo CD's credentials; and the infra org with the infra repo and the
// charts repo, whose registry holds the charts. The person who runs pivot
// is invited as the owner with InviteHaganeOwner, once the Hagane is up.
func (k *K8s) CreateHagane(user, domain string, ca []byte) error {
	if user == ArgoReader {
		return fmt.Errorf("user %q is reserved for ArgoCD", ArgoReader)
	}
	trust := k.haganeTrustCASecret(ca)
	if err := k.create(secretsGVR, trust); err != nil {
		return err
	}
	h := k.haganeObject(domain)
	k.haganeExposure(h, domain)
	k.list[GITEA] = []*unstructured.Unstructured{trust, h}
	if err := k.createNewForge(haganesGVR.Resource, h); err != nil {
		return err
	}
	bot := k.haganeBot(user, k.namespace, fmt.Sprintf("%s@%s", user, domain), []interface{}{
		map[string]interface{}{
			NAME:      HaganeBootstrapToken,
			scopesKey: []interface{}{"write:repository", "write:package"},
		},
	})
	prefix := "https://" + domain + "/" + infraOrg + "/"
	reader := k.haganeBot(ArgoReader, ARGOCD, fmt.Sprintf("%s@%s", ArgoReader, domain), []interface{}{
		argoCredsToken(argoGitCredsToken, "git", prefix, []interface{}{"read:repository"}),
		argoCredsToken(argoChartCredsToken, "oci", "oci://"+domain+"/"+infraOrg+"/"+HaganeChartsRepo,
			[]interface{}{"read:package"}),
	})
	k.list[GITEA] = append(k.list[GITEA], bot)
	if err := k.createForge("users", bot); err != nil {
		return err
	}
	// Committed in argocd/, not the forge's directory, whose
	// kustomization would move it out of argocd: see HaganeArgoYAML.
	k.list[haganeArgo] = []*unstructured.Unstructured{reader}
	if err := k.createForge("users", reader); err != nil {
		return err
	}
	org := &unstructured.Unstructured{Object: map[string]interface{}{
		APIVERSION: forgeAPIVersion,
		KIND:       "Org",
		METADATA:   map[string]interface{}{NAME: infraOrg, NAMESPACE: k.namespace},
		SPEC: map[string]interface{}{
			descriptionKey: "Infrastructure team",
			instanceKey:    map[string]interface{}{KIND: KindHagane, NAME: k.forge},
			"teams": []map[string]interface{}{
				{
					NAME:            AdminTeam,
					"permission":    "admin",
					includeAllRepos: true,
					"createOrgRepo": true,
					membersKey:      []string{user},
				},
				{
					NAME:            ReadersTeam,
					descriptionKey:  "Read-only access for ArgoCD",
					"permission":    "read",
					includeAllRepos: true,
					membersKey:      []string{ArgoReader},
				},
			},
		},
	}}
	k.list[GITEA] = append(k.list[GITEA], org)
	if err := k.createForge("orgs", org); err != nil {
		return err
	}
	charts := &unstructured.Unstructured{Object: map[string]interface{}{
		APIVERSION: forgeAPIVersion,
		KIND:       kindRepo,
		METADATA:   map[string]interface{}{NAME: HaganeChartsRepo, NAMESPACE: k.namespace},
		SPEC: map[string]interface{}{
			privateKey:     true,
			descriptionKey: "The components' Helm charts, which Argo CD installs",
			"org":          map[string]interface{}{NAME: infraOrg},
			teamsKey:       haganeRepoTeams(),
		},
	}}
	k.list[GITEA] = append(k.list[GITEA], charts)
	if err := k.createForge("repoes", charts); err != nil {
		return err
	}
	// As with the Forge, the live Repo lets user push to main while pivot
	// bootstraps, and the committed one doesn't. Hagane's rulesets have no
	// push allowlist, so user bypasses the ruleset instead.
	k.list[GITEA] = append(k.list[GITEA], k.haganeInfraRepo(nil))
	return k.createNewForge("repoes", k.haganeInfraRepo([]string{user}))
}

// haganeInfraRepo is the infra Repo on a Hagane: protectedRepo's, whose main
// only takes pull requests, with bypassers bypassing that.
func (k *K8s) haganeInfraRepo(bypassers []string) *unstructured.Unstructured {
	spec := protectedRepo(nil)
	// Hagane can't express these, and the Repo's Ready message would say
	// so; the forge settings aren't Hagane's either.
	delete(spec, "settings")
	protection := map[string]interface{}{"rule": "main"}
	if len(bypassers) > 0 {
		users := make([]interface{}, 0, len(bypassers))
		for _, u := range bypassers {
			users = append(users, u)
		}
		protection["bypassAllowlistUsers"] = users
	}
	spec["branchProtections"] = []interface{}{protection}
	spec["org"] = map[string]interface{}{NAME: infraOrg}
	spec["webhooks"] = []interface{}{argoWebhook()}
	spec[teamsKey] = haganeRepoTeams()
	return &unstructured.Unstructured{Object: map[string]interface{}{
		APIVERSION: forgeAPIVersion,
		KIND:       kindRepo,
		METADATA:   map[string]interface{}{NAME: "infra", NAMESPACE: k.namespace},
		SPEC:       spec,
	}}
}

// haganeRepoTeams are the infra org's teams a Repo on a Hagane names. The
// Org's includeAllRepos is Gitea's: on a Hagane forge-operator grants a
// team a repo only from the Repo's spec.teams, at the Org team's
// permission, so without these neither pivot nor Argo CD can see it.
func haganeRepoTeams() []interface{} {
	return []interface{}{AdminTeam, ReadersTeam}
}

// HaganeToken returns the pivot bot's bootstrap token, waiting for
// forge-operator to write it: it can't until the Hagane is up.
func (k *K8s) HaganeToken(user string, timeout time.Duration) (string, error) {
	name := HaganeBootstrapSecret(user)
	deadline := time.Now().Add(timeout)
	for {
		s, err := k.client.Resource(secretsGVR).Namespace(k.namespace).Get(k.ctx, name, metav1.GetOptions{})
		if err == nil {
			if tok, err := secretValue(s, fieldToken); err == nil && len(tok) > 0 {
				return string(tok), nil
			}
		}
		if time.Now().After(deadline) {
			return "", fmt.Errorf("forge-operator didn't write the %s bot's token to the Secret %s/%s in %s; "+
				"check the User %s/%s and the Hagane's Ready condition", user, k.namespace, name, timeout, k.namespace, user)
		}
		select {
		case <-k.ctx.Done():
			return "", k.ctx.Err()
		case <-time.After(5 * time.Second):
		}
	}
}

// The forge-operator keys and kinds CreateHagane writes.
const (
	botKey    = "bot"
	tokensKey = "tokens"
	teamsKey  = "teams"
	kindRepo  = "Repo"
)

// haganeArgo is the k.list key of what CreateHagane makes in argocd.
const haganeArgo = "hagane-argocd"

// HaganeArgoYAML is what CreateHagane made in Argo CD's namespace, for
// argocd/: the argocd bot, whose token Secrets are Argo CD's credentials.
func (k *K8s) HaganeArgoYAML() ([]byte, error) {
	if len(k.list[haganeArgo]) == 0 {
		return nil, errors.New("no objects to write, you may need to run CreateHagane first")
	}
	var out []byte
	for _, obj := range k.list[haganeArgo] {
		y, err := goyaml.Marshal(obj.Object)
		if err != nil {
			return nil, errors.Wrap(err, "")
		}
		out = append(out, "---\n"...)
		out = append(out, y...)
	}
	return out, nil
}

// fieldToken is the key forge-operator writes a token under.
const fieldToken = "token"

// haganeEnterprise is the Hagane's enterprise: the one forge-operator made,
// named in status.enterprise, or the Hagane's own name before it says.
func haganeEnterprise(h *unstructured.Unstructured) string {
	if e, _, _ := unstructured.NestedString(h.Object, "status", "enterprise"); e != "" {
		return e
	}
	return h.GetName()
}

// WaitHaganeReady waits for the Hagane's Ready condition.
func (k *K8s) WaitHaganeReady(timeout time.Duration) (*unstructured.Unstructured, error) {
	deadline := time.Now().Add(timeout)
	var last string
	for {
		h, err := k.client.Resource(haganesGVR).Namespace(k.namespace).Get(k.ctx, k.forge, metav1.GetOptions{})
		if err == nil {
			status, reason, msg := objCondition(h, "Ready")
			if status == "True" {
				return h, nil
			}
			last = fmt.Sprintf("Ready=%s %s: %s", status, reason, msg)
		} else {
			last = err.Error()
		}
		if time.Now().After(deadline) {
			return nil, fmt.Errorf("the Hagane %s/%s isn't ready after %s (%s)", k.namespace, k.forge, timeout, last)
		}
		select {
		case <-k.ctx.Done():
			return nil, k.ctx.Err()
		case <-time.After(5 * time.Second):
		}
	}
}

// objCondition returns the status, reason and message of o's condition typ.
func objCondition(o *unstructured.Unstructured, typ string) (status, reason, message string) {
	conds, _, _ := unstructured.NestedSlice(o.Object, "status", "conditions")
	for _, c := range conds {
		m, ok := c.(map[string]interface{})
		if !ok || m[TYPE] != typ {
			continue
		}
		s, _ := m["status"].(string)
		r, _ := m["reason"].(string)
		msg, _ := m["message"].(string)
		return s, r, msg
	}
	return "Unknown", "", "no " + typ + " condition yet"
}

// HaganeServePod returns a running pod of hagane serve, to port-forward to:
// in a cell serve is a Deployment, so its pods' names aren't known ahead,
// and one pod is <name>-0; both have the serve label.
func (k *K8s) HaganeServePod() (string, error) {
	sel := "app.kubernetes.io/instance=" + k.forge + ",app.kubernetes.io/part-of=hagane," + haganeServeLabel + "=true"
	pods, err := k.client.Resource(podsGVR).Namespace(k.namespace).List(k.ctx, metav1.ListOptions{LabelSelector: sel})
	if err != nil {
		return "", errors.Wrapf(err, "listing hagane serve's pods in %s", k.namespace)
	}
	for _, p := range pods.Items {
		if phase, _, _ := unstructured.NestedString(p.Object, "status", "phase"); phase == "Running" &&
			p.GetDeletionTimestamp() == nil {
			return p.GetName(), nil
		}
	}
	return "", fmt.Errorf("no running hagane serve pod in %s (selector %s)", k.namespace, sel)
}

// InviteHaganeOwner invites login to be the Hagane's owner, and returns what
// Hagane printed: the one-time enrolment link and when it expires. Owners
// sign in with a passkey only, and only the CLI, as the schema's owner, can
// invite one, so it runs in serve's container, which has the database's
// owner's URL.
func (k *K8s) InviteHaganeOwner(login string) (string, error) {
	h, err := k.client.Resource(haganesGVR).Namespace(k.namespace).Get(k.ctx, k.forge, metav1.GetOptions{})
	if err != nil {
		return "", errors.Wrapf(err, "reading the Hagane %s/%s", k.namespace, k.forge)
	}
	pod, err := k.HaganeServePod()
	if err != nil {
		return "", err
	}
	out, err := k.execInPod(k.namespace, pod, haganeContainer,
		[]string{"/usr/local/bin/hagane", "local-account", "invite", haganeEnterprise(h), login, "--owner"})
	if err != nil {
		return "", errors.Wrapf(err, "inviting %s as the owner of the Hagane's enterprise", login)
	}
	return strings.TrimSpace(out), nil
}

// SyncHaganeGitdb puts the pivot bot, user, and Argo CD's reader into
// gitdb, once forge-operator has made both in the Hagane. Hagane makes a
// person's gitdb account at sign-in, and its agents' and Actions bot's
// when they first use git, but an enterprise bot's only when hagane
// sync-gitdb-users runs: until then git over HTTPS refuses it ("Your
// account isn't in gitdb yet"). The sync is idempotent, and runs in
// serve's container, which has the migrator's database URL it needs.
func (k *K8s) SyncHaganeGitdb(user string, timeout time.Duration) error {
	bots := []struct{ namespace, name string }{{k.namespace, user}, {ARGOCD, ArgoReader}}
	deadline := time.Now().Add(timeout)
	for _, b := range bots {
		for {
			u, err := k.client.Resource(usersGVR).Namespace(b.namespace).Get(k.ctx, b.name, metav1.GetOptions{})
			if err == nil {
				if ok, _, _ := unstructured.NestedBool(u.Object, "status", "provisioned"); ok {
					break
				}
			}
			if time.Now().After(deadline) {
				return fmt.Errorf("forge-operator didn't make the bot %s/%s in the Hagane in %s; check the User's Ready condition",
					b.namespace, b.name, timeout)
			}
			select {
			case <-k.ctx.Done():
				return k.ctx.Err()
			case <-time.After(2 * time.Second):
			}
		}
	}
	pod, err := k.HaganeServePod()
	if err != nil {
		return err
	}
	if _, err := k.execInPod(k.namespace, pod, haganeContainer,
		[]string{"/usr/local/bin/hagane", "sync-gitdb-users"}); err != nil {
		return errors.Wrap(err, "syncing the Hagane's bots into gitdb")
	}
	return nil
}
