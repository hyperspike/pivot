package kubernetes

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/pkg/errors"
	goyaml "gopkg.in/yaml.v2"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"hyperspike.io/pivot/internal/chart"
)

// With pivot run --renovate, renovate-operator runs Renovate on a schedule
// as Jobs, which open pull requests against the infra repo for the apps'
// dependencies (#229), and serves a UI that signs users in through the
// forge. Renovate runs as a bot of its own, which may push branches to
// infra and open pull requests and issues there, but not push to main: its
// updates are merged like anyone's, by a merge commit the forge signs. It
// leaves pivot's own directories alone, which pivot upgrade moves, and the
// forge registry's images, which Image Updater follows; for pivot itself it
// only lists a newer release in its Dependency Dashboard issue, as a
// reminder to run pivot upgrade. It needs no GitHub token: pivot's releases
// are read as git tags.
//
// Everything but the forge's side of it is in the operator's namespace: the
// bot's User too, so that forge-operator writes its token where the Jobs
// read it, and a replaced token needs no copying.
const (
	// RenovateBot is the bot Renovate runs as.
	RenovateBot = "renovate"
	// RenovateEmail is RenovateBot's address, and its commits'. Nobody
	// gets mail at it, so it can't be used to reset the bot's password.
	RenovateEmail = RenovateBot + "@noreply.invalid"
	// RenovateConfigFile is Renovate's config, at the infra repo's root.
	RenovateConfigFile = "renovate.json"
	// RenovateImage is the Renovate release the Jobs run, by digest.
	RenovateImage = "ghcr.io/renovatebot/renovate:45.49.2@sha256:36209f003fb949f83095fa8b8d93c4fd5c9a7107b8a018ba95c0651161dc1652"
	// RenovateFile holds what the operator needs beside its chart, in its
	// directory of the infra repo.
	RenovateFile = "renovate.yaml"

	// renovateTokenSecret is the Secret forge-operator writes RenovateBot's
	// token to, and renovateTokenName the token.
	renovateTokenSecret = RenovateBot + "-token" // #nosec G101 -- a Secret's name
	renovateTokenName   = "renovate"
	// renovateOAuthSecret is the Secret forge-operator writes the UI's
	// OAuth2 client to.
	renovateOAuthSecret = "renovate-oauth" // #nosec G101 -- a Secret's name
	// renovateValkey is the operator's Valkey, its Service, and the Secret
	// with its password and the key the UI's sessions are encrypted with,
	// which pivot makes, so it isn't committed. The chart's values name it.
	renovateValkey     = "renovate-valkey"
	renovateSessionKey = "session-key"
	// renovateWebhookSecret holds what the forge signs the infra repo's
	// webhook to the operator with, in the forge's namespace and the
	// operator's. pivot makes both.
	renovateWebhookSecret = "renovate-webhook" // #nosec G101 -- a Secret's name
	// renovateTrust is the Secret with the CA the forge's certificate
	// chains to, which the chart takes only from a Secret, and a gitconfig
	// that has git use it for the forge alone. There's nothing secret in
	// it, so it's committed.
	renovateTrust     = "renovate-trust"
	renovateTrustPath = "/etc/renovate-trust"
	gitConfigKey      = "gitconfig"
	// renovateUICert is the UI's certificate and its Secret.
	renovateUICert = "renovate-ui-tls"
	// renovateAllowRef lets a RenovateJob name a Secret for the operator
	// to read, with its policy on.
	renovateAllowRef = "renovate-operator.mogenius.com/allow-ref"
	renovateGroup    = "renovate-operator.mogenius.com"
	// renovatePodLabel marks the Jobs' pods, for the Valkey's
	// NetworkPolicy.
	renovatePodLabel = "pivot.hyperspike.io/renovate"
	renovatePodValue = "job"

	renovateWebhookPort = 8082
	// renovateSchedule is when the operator runs Renovate: every six
	// hours, at a minute off the hour, when schedules bunch.
	renovateSchedule = "23 */6 * * *"
	// renovateRotateHours is how often forge-operator replaces the bot's
	// token: 30 days. The old one stays valid for an hour, forge-operator's
	// default, which outlasts a run: the chart stops one after 30 minutes.
	renovateRotateHours int64 = 720
	// renovateOAuthWait bounds how long RenovateClientID waits for the
	// forge to make the UI's client.
	renovateOAuthWait = 5 * time.Minute

	renovateList = "renovate"
	kindUser     = "User"
	privateKey   = "private"
	secretsKey   = "secrets"
	authKey      = "auth"
	mountPathKey = "mountPath"
	urlKey       = "url"
	caCertKey    = "ca.crt"
	// dryRunClientID stands in for the client ID in a dry run, which has
	// no forge to make one.
	dryRunClientID = "dry-run"
)

// renovateScopes are the token scopes Renovate needs on Forgejo and Gitea
// 1.20 and later: https://docs.renovatebot.com/modules/platform/forgejo/.
// It needs no read:package: the forge registry's images are Image
// Updater's.
var renovateScopes = []interface{}{"write:repository", "write:issue", "read:user", "read:organization"}

// Renovate are the settings of pivot run --renovate.
type Renovate struct {
	// Host is the UI's public host, --renovate-host.
	Host string
	// Remote is the forge's public host, and Forge which forge it is.
	Remote string
	Forge  Forge
	// CA is what the forge's certificate at Remote is checked against, in
	// PEM. Empty only in a dry run, which issues no CA.
	CA []byte
	// Gateway, if set, is the Gateway the UI is served through, in place
	// of an Ingress.
	Gateway *GatewayRef
}

// RenovateSecrets are the values pivot generates for --renovate, none of
// which is committed.
type RenovateSecrets struct {
	ValkeyPassword, SessionKey, Webhook string
}

func renovateNamespace() string { return chart.Releases[chart.RenovateOperator].Namespace }

// renovateServiceHost is the operator's in-cluster host.
func renovateServiceHost() string {
	r := chart.Releases[chart.RenovateOperator]
	return r.Name + "." + r.Namespace + ".svc"
}

// UseRenovate has CreateGitea give RenovateBot write access to the infra
// repo, and the repo a webhook to renovate-operator, for pivot run
// --renovate.
func (k *K8s) UseRenovate(forge Forge) {
	k.renovate = true
	k.renovatePlatform = renovatePlatform(forge)
}

// renovateObject is a namespaced object of --renovate's.
func renovateObject(apiVersion, kind, name string, spec map[string]interface{}) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]interface{}{
		APIVERSION: apiVersion,
		KIND:       kind,
		METADATA:   map[string]interface{}{NAME: name, NAMESPACE: renovateNamespace()},
		SPEC:       spec,
	}}
}

// renovateUser is RenovateBot's User: a bot with one token, which
// forge-operator replaces every renovateRotateHours, in the operator's
// namespace, where the Jobs read it. It isn't limited to the infra repo, as
// the image updater's is on Forgejo: forge-operator limits only a token with
// nothing but issue and repository scopes, and Renovate needs read:user and
// read:organization too. The bot can write no repo but infra anyway.
func (k *K8s) renovateUser() *unstructured.Unstructured {
	return renovateObject(forgeAPIVersion, kindUser, RenovateBot, map[string]interface{}{
		"bot": true,
		// Renovate's docs ask for a full name and an address.
		emailKey:   RenovateEmail,
		"fullName": "Renovate",
		"tokens": []interface{}{map[string]interface{}{
			NAME:               renovateTokenName,
			scopesKey:          renovateScopes,
			secretNameKey:      renovateTokenSecret,
			"rotateAfterHours": renovateRotateHours,
		}},
		instanceKey: map[string]interface{}{NAME: k.forge, NAMESPACE: k.namespace},
	})
}

// renovateOAuthApp is the OAuth2 client the UI at host signs users in to the
// forge through.
func (k *K8s) renovateOAuthApp(host string) *unstructured.Unstructured {
	return renovateObject(forgeAPIVersion, "OAuthApp", RenovateBot, map[string]interface{}{
		instanceKey:                  map[string]interface{}{NAME: k.forge, NAMESPACE: k.namespace},
		"redirectURIs":               []interface{}{"https://" + host + "/auth/callback"},
		"confidential":               true,
		"skipSecondaryAuthorization": true,
		secretNameKey:                renovateOAuthSecret,
	})
}

// renovateValkeyObject is the operator's Valkey: a cache, so it keeps
// nothing on disk. Only the operator and its Jobs may connect to it.
func renovateValkeyObject() *unstructured.Unstructured {
	client := func(label, value string) interface{} {
		return map[string]interface{}{"podSelector": map[string]interface{}{
			"matchLabels": map[string]interface{}{label: value},
		}}
	}
	return renovateObject(forgeAPIVersion, kindValkey, renovateValkey, map[string]interface{}{
		"standalone":  true,
		"emptyDir":    map[string]interface{}{},
		"persistence": map[string]interface{}{"mode": "none"},
		"servicePassword": map[string]interface{}{
			NAME: renovateValkey, secretKeyKey: passwordKey,
		},
		"networkPolicy": map[string]interface{}{
			enabledKey: true,
			"clients": []interface{}{
				client("app", chart.Releases[chart.RenovateOperator].Name),
				client(renovatePodLabel, renovatePodValue),
			},
		},
	})
}

// renovateCertificate is the UI's certificate, from the issuer of the
// forge's.
func (k *K8s) renovateCertificate(host string) *unstructured.Unstructured {
	return renovateObject(certManagerGroup+"/v1", kindCertificate, renovateUICert, map[string]interface{}{
		secretNameKey: renovateUICert,
		issuerRefKey:  clusterIssuerRef(k.publicIssuer()),
		dnsNamesKey:   []interface{}{host},
	})
}

// trust is renovateTrust: git gets the CA only for the forge, since
// GIT_SSL_CAINFO would replace the public CAs that github.com needs.
func (r Renovate) trust() *unstructured.Unstructured {
	gitconfig := fmt.Sprintf("[http \"https://%s/\"]\n\tsslCAInfo = %s/%s\n", r.Remote, renovateTrustPath, caCertKey)
	return &unstructured.Unstructured{Object: map[string]interface{}{
		APIVERSION: "v1",
		KIND:       kindSecret,
		METADATA:   map[string]interface{}{NAME: renovateTrust, NAMESPACE: renovateNamespace()},
		TYPE:       secretOpaque,
		DATA: map[string]interface{}{
			caCertKey:    base64.StdEncoding.EncodeToString(r.CA),
			gitConfigKey: base64.StdEncoding.EncodeToString([]byte(gitconfig)),
		},
	}}
}

// job is the RenovateJob that runs Renovate against the infra repo.
func (r Renovate) job() *unstructured.Unstructured {
	env := func(name, value string) interface{} {
		return map[string]interface{}{NAME: name, valueKey: value}
	}
	envs := []interface{}{
		map[string]interface{}{NAME: "RENOVATE_TOKEN", "valueFrom": map[string]interface{}{
			"secretKeyRef": map[string]interface{}{NAME: renovateTokenSecret, secretKeyKey: SampleTokenKey},
		}},
		env("RENOVATE_GIT_AUTHOR", "Renovate <"+RenovateEmail+">"),
		// infra has its config already, so no onboarding pull request.
		env("RENOVATE_ONBOARDING", "false"),
		env("RENOVATE_REQUIRE_CONFIG", "required"),
	}
	spec := map[string]interface{}{
		"schedule":         renovateSchedule,
		"image":            RenovateImage,
		"parallelism":      int64(1),
		"discoveryFilters": []interface{}{infraOrg + "/infra"},
		"provider": map[string]interface{}{
			NAME:       renovatePlatform(r.Forge),
			"endpoint": "https://" + r.Remote + "/api/v1/",
		},
		"metadata": map[string]interface{}{LABELS: map[string]interface{}{renovatePodLabel: renovatePodValue}},
		// Renovate has no use for the API server.
		"serviceAccount": map[string]interface{}{"automountServiceAccountToken": false},
		"webhook": map[string]interface{}{
			enabledKey: true,
			"authentication": map[string]interface{}{
				enabledKey:  true,
				"secretRef": map[string]interface{}{NAME: renovateWebhookSecret, secretKeyKey: webhookKey},
			},
		},
	}
	if len(r.CA) > 0 {
		envs = append(envs, env("NODE_EXTRA_CA_CERTS", renovateTrustPath+"/"+caCertKey))
		spec["extraVolumes"] = []interface{}{map[string]interface{}{
			NAME: "trust", "secret": map[string]interface{}{secretNameKey: renovateTrust},
		}}
		spec["extraVolumeMounts"] = []interface{}{
			map[string]interface{}{NAME: "trust", mountPathKey: renovateTrustPath, "readOnly": true},
			// Renovate passes git few environment variables, so its
			// config is a file.
			map[string]interface{}{NAME: "trust", mountPathKey: "/etc/gitconfig", "subPath": gitConfigKey,
				"readOnly": true},
		}
	}
	spec["extraEnv"] = envs
	return renovateObject(renovateGroup+"/v1alpha1", "RenovateJob", infraOrg, spec)
}

// Settings are the values pivot generates for renovate-operator's chart:
// the UI's Ingress or HTTPRoute, its sign-in through the forge as clientID, and a policy
// that lets a RenovateJob send the bot's token only to the forge.
func (r Renovate) Settings(clientID string) map[string]interface{} {
	oidc := map[string]interface{}{
		enabledKey:         true,
		"issuerUrl":        "https://" + r.Remote,
		"clientId":         clientID,
		"existingSecret":   renovateOAuthSecret,
		"secretKey":        "clientSecret",
		"redirectUrl":      "https://" + r.Host + "/auth/callback",
		"additionalScopes": []interface{}{"groups"},
	}
	if len(r.CA) > 0 {
		oidc["caCert"] = map[string]interface{}{"existingSecret": renovateTrust, secretKeyKey: caCertKey}
	}
	settings := map[string]interface{}{
		authKey: map[string]interface{}{"oidc": oidc},
		"policy": map[string]interface{}{
			enabledKey:     true,
			"allowedHosts": []interface{}{hostname(r.Remote)},
		},
	}
	if r.Gateway != nil {
		// The Gateway's listener for Host serves renovateUICert.
		settings["route"] = map[string]interface{}{
			enabledKey:    true,
			hostnamesKey:  []interface{}{r.Host},
			parentRefsKey: r.Gateway.parentRefs(listenerRenovate),
		}
		return settings
	}
	settings["ingress"] = map[string]interface{}{
		enabledKey:         true,
		"ingressClassName": ingressClass,
		hostKey:            r.Host,
		"tls": []interface{}{map[string]interface{}{
			"hosts": []interface{}{r.Host}, secretNameKey: renovateUICert,
		}},
	}
	return settings
}

// hostname is host in lower case and without a port, as the operator's
// policy compares it.
func hostname(host string) string {
	host, _, _ = strings.Cut(strings.ToLower(host), ":")
	return host
}

// CreateRenovate creates what renovate-operator needs beside its chart, but
// for the RenovateJob, whose kind the chart has: its namespace, the Secrets
// pivot generates, the bot, the UI's OAuth2 client and certificate, and the
// Valkey. Call it once the forge's namespace exists and before CreateGitea,
// so the bot is there for the infra Repo to give access to.
func (k *K8s) CreateRenovate(r Renovate, s RenovateSecrets) error {
	if err := k.CreateNamespace(renovateNamespace()); err != nil {
		return err
	}
	secret := func(namespace, name string, labels, data map[string]interface{}) *unstructured.Unstructured {
		metadata := map[string]interface{}{NAME: name, NAMESPACE: namespace}
		if labels != nil {
			metadata[LABELS] = labels
		}
		return &unstructured.Unstructured{Object: map[string]interface{}{
			APIVERSION:    "v1",
			KIND:          kindSecret,
			METADATA:      metadata,
			TYPE:          secretOpaque,
			stringDataKey: data,
		}}
	}
	webhook := map[string]interface{}{webhookKey: s.Webhook}
	for _, obj := range []*unstructured.Unstructured{
		secret(renovateNamespace(), renovateValkey, nil, map[string]interface{}{
			passwordKey: s.ValkeyPassword, renovateSessionKey: s.SessionKey}),
		secret(renovateNamespace(), renovateWebhookSecret, map[string]interface{}{renovateAllowRef: "true"}, webhook),
		secret(k.namespace, renovateWebhookSecret, nil, webhook),
	} {
		if err := k.create(secretsGVR, obj); err != nil {
			return err
		}
	}
	var objs []*unstructured.Unstructured
	if len(r.CA) > 0 {
		trust := r.trust()
		if err := k.create(secretsGVR, trust); err != nil {
			return err
		}
		objs = append(objs, trust)
	}
	cert := k.renovateCertificate(r.Host)
	if err := k.retry("cert-manager webhook", func() error { return k.create(certificatesGVR, cert) }); err != nil {
		return err
	}
	objs = append(objs, cert)
	if gw := k.Gateway(); gw != nil {
		grant := secretGrant(renovateNamespace(), renovateUICert, gw.Namespace)
		if err := k.create(refGrantsGVR, grant); err != nil {
			return err
		}
		objs = append(objs, grant)
	}
	for _, o := range []struct {
		resource string
		obj      *unstructured.Unstructured
	}{
		{"users", k.renovateUser()},
		{"oauthapps", k.renovateOAuthApp(r.Host)},
		{"valkeys", renovateValkeyObject()},
	} {
		if err := k.createForge(o.resource, o.obj); err != nil {
			return err
		}
		objs = append(objs, o.obj)
	}
	for _, obj := range objs {
		k.record(obj)
	}
	k.list[renovateList] = objs
	return nil
}

// RenovateClientID waits for the forge to make the UI's OAuth2 client and
// returns its ID, which the chart takes only as a value. It isn't secret.
func (k *K8s) RenovateClientID() (string, error) {
	if k.dryRun {
		return dryRunClientID, nil
	}
	deadline := time.Now().Add(renovateOAuthWait)
	for {
		secret, err := k.client.Resource(secretsGVR).Namespace(renovateNamespace()).Get(
			k.ctx, renovateOAuthSecret, metav1.GetOptions{})
		if err == nil {
			id, verr := secretValue(secret, "clientID")
			if verr == nil && len(id) > 0 {
				return string(id), nil
			}
			err = fmt.Errorf("secret %s/%s has no clientID yet", renovateNamespace(), renovateOAuthSecret)
		} else if !apierrors.IsNotFound(err) {
			return "", errors.Wrapf(err, "reading %s/%s", renovateNamespace(), renovateOAuthSecret)
		}
		if time.Now().After(deadline) {
			return "", fmt.Errorf("the forge didn't make the Renovate UI's OAuth2 client in %s; check the OAuthApp %s/%s: %w",
				renovateOAuthWait, renovateNamespace(), RenovateBot, err)
		}
		k.log.Infow("waiting", "for", renovateOAuthSecret, "error", err)
		select {
		case <-k.ctx.Done():
			return "", k.ctx.Err()
		case <-time.After(retryInterval):
		}
	}
}

// CreateRenovateJob creates the RenovateJob, once renovate-operator's chart
// is installed.
func (k *K8s) CreateRenovateJob(r Renovate) error {
	job := r.job()
	if err := k.ApplyRelease("", []*unstructured.Unstructured{job}); err != nil {
		return err
	}
	k.list[renovateList] = append(k.list[renovateList], job)
	return nil
}

// RenovateYAML returns the objects CreateRenovate and CreateRenovateJob
// created that belong in the infra repo: all but the Secrets pivot
// generates.
func (k *K8s) RenovateYAML() ([]byte, error) {
	if len(k.list[renovateList]) == 0 {
		return nil, errors.New("no objects to write, you may need to run CreateRenovate first")
	}
	var out []byte
	for _, obj := range k.list[renovateList] {
		y, err := goyaml.Marshal(obj.Object)
		if err != nil {
			return nil, errors.Wrap(err, "")
		}
		out = append(append(out, "---\n"...), y...)
	}
	return out, nil
}

// allowRenovate gives RenovateBot write access to repo, the infra Repo's
// spec, so it may push its branches and open pull requests. main's push
// allowlist doesn't name it, so it can't push there. It turns Actions off
// for infra too, which runs no workflows: a bot's branch can't run one.
func allowRenovate(spec map[string]interface{}) {
	collaborators, _ := spec["collaborators"].([]interface{})
	spec["collaborators"] = append(collaborators,
		map[string]interface{}{"user": RenovateBot, permissionKey: "write"})
	spec["settings"].(map[string]interface{})["hasActions"] = false
}

// renovateWebhook is the infra Repo's webhook to renovate-operator, which
// runs Renovate when someone ticks a box in its Dependency Dashboard or in
// one of its pull requests. It's in the cluster, and signed.
func (k *K8s) renovateWebhook() map[string]interface{} {
	platform := k.renovatePlatform
	return map[string]interface{}{
		urlKey: fmt.Sprintf("http://%s:%d/webhook/v1/%s?namespace=%s&job=%s", renovateServiceHost(),
			renovateWebhookPort, platform, renovateNamespace(), infraOrg),
		TYPE:          platform,
		"contentType": "json",
		"events":      []interface{}{"issues", "pull_request"},
		"secretRef":   map[string]interface{}{NAME: renovateWebhookSecret, "key": webhookKey},
	}
}

// renovatePlatform is Renovate's platform for forge.
func renovatePlatform(forge Forge) string {
	if forge == Gitea {
		return "gitea"
	}
	return "forgejo"
}

// pivotRowPattern matches the pivot release in the infra repo's README, in
// the row git.PivotRow writes, for Renovate's regex manager.
const pivotRowPattern = `\| \[pivot\]\(https://github\.com/hyperspike/pivot\) \| \[(?<currentValue>v[^\]]+)\]`

// RenovateConfig returns RenovateConfigFile for the infra repo, whose forge
// registry is at remote: Renovate's recommended config, but not in
// PivotDirs, nor for the forge registry's images, with the pivot release
// in the README held for approval in the Dependency Dashboard.
func RenovateConfig(remote string) ([]byte, error) {
	dirs := PivotDirs()
	ignore := make([]string, 0, len(dirs))
	for _, dir := range dirs {
		// A glob, not a bare dir/: Renovate also ignores a path that
		// contains an ignorePaths entry, so argocd/ would ignore
		// shop-argocd/ too.
		ignore = append(ignore, dir+"/**")
	}
	config := map[string]interface{}{
		"$schema": "https://docs.renovatebot.com/renovate-schema.json",
		"extends": []string{"config:recommended"},
		descriptionKey: []string{
			"From pivot run --renovate; see pivot's docs/renovate.md.",
			"pivot's directories are pivot upgrade's to move, and the forge registry's images Image Updater's.",
		},
		"ignorePaths": ignore,
		// Plain manifests, which the kubernetes manager matches only
		// when asked to.
		"kubernetes": map[string]interface{}{"managerFilePatterns": []string{`/\.ya?ml$/`}},
		// The object form: Renovate 44.232 and later migrate the old
		// dependencyDashboardHeader to it.
		"dependencyDashboard": map[string]interface{}{"header": "Renovate's updates for the apps in this repo. A new pivot release under " +
			"Pending Approval is a reminder to install it and run `pivot upgrade`, which moves pivot's components " +
			"and this README's pivot row; approving it here would only edit the row."},
		"customManagers": []interface{}{map[string]interface{}{
			"customType":          "regex",
			descriptionKey:        "The pivot release the README says the repo was bootstrapped or upgraded with",
			"managerFilePatterns": []string{`/^README\.md$/`},
			"matchStrings":        []string{pivotRowPattern},
			// Its tags, from git: Renovate's GitHub datasources skip
			// every lookup without a GitHub token, which pivot has
			// none to give it. pivot is tagged only for its releases.
			"datasourceTemplate":  "git-tags",
			"depNameTemplate":     "hyperspike/pivot",
			"packageNameTemplate": "https://github.com/hyperspike/pivot",
		}},
		"packageRules": []interface{}{
			map[string]interface{}{
				descriptionKey:      "The forge registry's images are Image Updater's",
				"matchPackageNames": []string{"/^" + regexp.QuoteMeta(strings.ToLower(remote)) + "\\//"},
				"enabled":           false,
			},
			map[string]interface{}{
				descriptionKey:                "pivot moves with pivot upgrade, not a pull request",
				"matchManagers":               []string{"custom.regex"},
				"matchDepNames":               []string{"hyperspike/pivot"},
				"dependencyDashboardApproval": true,
			},
		},
	}
	// Not HTML-escaped, so the named group reads (?<currentValue>…).
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(config); err != nil {
		return nil, err
	}
	return b.Bytes(), nil
}
