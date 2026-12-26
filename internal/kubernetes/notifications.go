package kubernetes

import (
	"fmt"
	"net/mail"
	"net/url"
	"sort"
	"strconv"
	"strings"

	"github.com/pkg/errors"
	goyaml "gopkg.in/yaml.v2"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// NotifyService is a service Argo CD Notifications sends to.
type NotifyService string

// The services pivot run --notify sets up.
const (
	NotifyWebhook NotifyService = "webhook"
	NotifySlack   NotifyService = "slack"
	NotifyEmail   NotifyService = "email"
)

// NotificationsSecret is the Secret, in Argo CD's namespace, Argo CD
// Notifications reads the $references in its services' settings from.
// pivot creates it, and it isn't committed.
const NotificationsSecret = "argocd-notifications-secret" // #nosec G101 -- a Secret name, not a credential

// webhookName names the webhook service, which Argo CD Notifications needs:
// a subscription's recipient for it is just its name.
const webhookName = "pivot"

// The keys of a --notify-credentials-file.
const (
	webhookURL           = "WEBHOOK_URL"
	webhookAuthorization = "WEBHOOK_AUTHORIZATION"
	slackToken           = "SLACK_TOKEN"
	emailHost            = "EMAIL_HOST"
	emailPort            = "EMAIL_PORT"
	emailFrom            = "EMAIL_FROM"
	emailUsername        = "EMAIL_USERNAME"
	emailPassword        = "EMAIL_PASSWORD"
)

// ParseNotifyService parses --notify.
func ParseNotifyService(s string) (NotifyService, error) {
	switch n := NotifyService(s); n {
	case NotifyWebhook, NotifySlack, NotifyEmail:
		return n, nil
	}
	return "", fmt.Errorf("unknown service %q: want %s, %s or %s", s, NotifyWebhook, NotifySlack, NotifyEmail)
}

// credentialKeys are the keys of s's credentials file that it needs, and
// that it may have.
func (s NotifyService) credentialKeys() (required, optional []string) {
	switch s {
	case NotifyWebhook:
		return []string{webhookURL}, []string{webhookAuthorization}
	case NotifySlack:
		return []string{slackToken}, nil
	case NotifyEmail:
		return []string{emailHost, emailPort, emailFrom}, []string{emailUsername, emailPassword}
	}
	return nil, nil
}

// settingKeys are the keys of s's credentials file that aren't secret, and
// go in argocd-notifications-cm as they are, not in NotificationsSecret.
// The email port has to: Argo CD Notifications only puts a secret's value
// in place of a string.
func (s NotifyService) settingKeys() map[string]bool {
	if s == NotifyEmail {
		return map[string]bool{emailHost: true, emailPort: true, emailFrom: true}
	}
	return nil
}

// Notify is where Argo CD Notifications sends word of an Application whose
// sync fails or whose health degrades.
type Notify struct {
	Service NotifyService
	// To is the Slack channel, or the email address, notifications are
	// sent to. A webhook has none.
	To string
	// Credentials are the KEY=value lines of --notify-credentials-file.
	Credentials map[string]string
}

// ParseNotifyCredentials reads s's credentials from raw, a file of
// KEY=value lines.
func ParseNotifyCredentials(s NotifyService, raw []byte) (map[string]string, error) {
	required, optional := s.credentialKeys()
	return parseKeyValues(string(s), raw, required, optional)
}

// Validate checks n's recipient and credentials.
func (n *Notify) Validate() error {
	if n.Credentials == nil {
		return fmt.Errorf("--notify %s needs --notify-credentials-file", n.Service)
	}
	switch n.Service {
	case NotifyWebhook:
		if n.To != "" {
			return fmt.Errorf("--notify %s sends to WEBHOOK_URL, not --notify-to", n.Service)
		}
		u, err := url.Parse(n.Credentials[webhookURL])
		if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
			// Not the URL itself: it may hold a token.
			return fmt.Errorf("%s isn't an http or https URL", webhookURL)
		}
	case NotifySlack:
		if n.To == "" {
			return fmt.Errorf("--notify %s needs --notify-to, the channel", n.Service)
		}
		if strings.ContainsAny(n.To, ":, ") {
			return fmt.Errorf("--notify-to %q isn't a Slack channel", n.To)
		}
	case NotifyEmail:
		if n.To == "" {
			return fmt.Errorf("--notify %s needs --notify-to, the address", n.Service)
		}
		for _, a := range []struct{ what, addr string }{{"--notify-to", n.To}, {emailFrom, n.Credentials[emailFrom]}} {
			if parsed, err := mail.ParseAddress(a.addr); err != nil || parsed.Address != a.addr {
				return fmt.Errorf("%s %q isn't an email address", a.what, a.addr)
			}
		}
		if port, err := strconv.Atoi(n.Credentials[emailPort]); err != nil || port < 1 || port > 65535 {
			return fmt.Errorf("%s %q isn't a port", emailPort, n.Credentials[emailPort])
		}
		_, user := n.Credentials[emailUsername]
		_, pass := n.Credentials[emailPassword]
		if user != pass {
			return fmt.Errorf("%s needs both %s and %s, or neither", n.Service, emailUsername, emailPassword)
		}
	default:
		return fmt.Errorf("unknown --notify %q", n.Service)
	}
	return nil
}

// secretKey is the key in NotificationsSecret of a credential: WEBHOOK_URL
// is webhook-url.
func secretKey(credential string) string {
	return strings.ToLower(strings.ReplaceAll(credential, "_", "-"))
}

// secretRef is how argocd-notifications-cm refers to a credential's value
// in NotificationsSecret.
func secretRef(credential string) string { return "$" + secretKey(credential) }

// CreateNotificationsSecret creates NotificationsSecret with n's secret
// credentials, in Argo CD's namespace, which must exist.
func (k *K8s) CreateNotificationsSecret(n *Notify) error {
	return k.create(secretsGVR, n.secret())
}

// secret is NotificationsSecret with n's credentials, but for those that
// go in argocd-notifications-cm.
func (n *Notify) secret() *unstructured.Unstructured {
	settings := n.Service.settingKeys()
	data := map[string]interface{}{}
	for key, v := range n.Credentials {
		if !settings[key] {
			data[secretKey(key)] = v
		}
	}
	return &unstructured.Unstructured{Object: map[string]interface{}{
		APIVERSION: "v1",
		KIND:       kindSecret,
		METADATA: map[string]interface{}{
			NAME: NotificationsSecret, NAMESPACE: ARGOCD,
			LABELS: map[string]interface{}{"app.kubernetes.io/part-of": ARGOCD},
		},
		TYPE:          secretOpaque,
		stringDataKey: data,
	}}
}

// The triggers pivot sets up, with the templates they send.
const (
	triggerSyncFailed     = "on-sync-failed"
	triggerHealthDegraded = "on-health-degraded"
)

// service returns the name of n's service in argocd-notifications-cm, and
// its settings there, with its secrets as references to
// NotificationsSecret.
func (n *Notify) service() (string, map[string]interface{}) {
	switch n.Service {
	case NotifyWebhook:
		headers := []interface{}{map[string]interface{}{"name": "Content-Type", "value": "application/json"}}
		if _, ok := n.Credentials[webhookAuthorization]; ok {
			headers = append(headers, map[string]interface{}{"name": "Authorization", "value": secretRef(webhookAuthorization)})
		}
		return "service.webhook." + webhookName, map[string]interface{}{"url": secretRef(webhookURL), "headers": headers}
	case NotifySlack:
		return "service.slack", map[string]interface{}{"token": secretRef(slackToken)}
	}
	port, _ := strconv.Atoi(n.Credentials[emailPort])
	opts := map[string]interface{}{
		hostKey: n.Credentials[emailHost],
		"port":  port,
		"from":  n.Credentials[emailFrom],
	}
	if _, ok := n.Credentials[emailUsername]; ok {
		opts["username"] = secretRef(emailUsername)
		opts["password"] = secretRef(emailPassword)
	}
	return "service.email", opts
}

// recipient is n's recipient in a subscription: <service>:<to>, or a
// webhook's name.
func (n *Notify) recipient() string {
	if n.Service == NotifyWebhook {
		return webhookName
	}
	return string(n.Service) + ":" + n.To
}

// notificationTemplate is one of pivot's templates: its message, the email
// subject, and the event in the webhook's JSON body.
type notificationTemplate struct {
	name, subject, message, event, detail string
}

// The templates the triggers send. Each is Go template text that Argo CD
// Notifications renders for the Application; Helm doesn't render values.
var notificationTemplates = []notificationTemplate{{
	name:    "app-sync-failed",
	subject: "{{.app.metadata.name}} failed to sync",
	message: "{{.app.metadata.name}} failed to sync revision {{.app.status.operationState.syncResult.revision}}: " +
		"{{.app.status.operationState.message}}\n" +
		"{{.context.argocdUrl}}/applications/{{.app.metadata.namespace}}/{{.app.metadata.name}}?operation=true\n",
	event:  "sync-failed",
	detail: ".app.status.operationState.message",
}, {
	name:    "app-health-degraded",
	subject: "{{.app.metadata.name}} is degraded",
	message: "{{.app.metadata.name}}'s health is {{.app.status.health.status}}.\n" +
		"{{.context.argocdUrl}}/applications/{{.app.metadata.namespace}}/{{.app.metadata.name}}\n",
	event:  "health-degraded",
	detail: ".app.status.health.status",
}}

// NotificationSettings are the values of the Argo CD chart's notifications
// that pivot generates for n: a service, the triggers on-sync-failed and
// on-health-degraded with their templates, and a subscription of every
// Application to both, sending to n's recipient. The chart doesn't make
// NotificationsSecret: pivot does.
func (n *Notify) NotificationSettings() (map[string]interface{}, error) {
	name, opts := n.service()
	svc, err := goyaml.Marshal(opts)
	if err != nil {
		return nil, errors.Wrap(err, "")
	}
	templates := map[string]interface{}{}
	for _, t := range notificationTemplates {
		tmpl := map[string]interface{}{"message": t.message}
		switch n.Service {
		case NotifyEmail:
			tmpl["email"] = map[string]interface{}{"subject": t.subject}
		case NotifyWebhook:
			body := `{"app": {{toJson .app.metadata.name}}, "namespace": {{toJson .app.metadata.namespace}}, ` +
				`"event": "` + t.event + `", "detail": {{toJson ` + t.detail + `}}, ` +
				`"url": "{{.context.argocdUrl}}/applications/{{.app.metadata.namespace}}/{{.app.metadata.name}}"}`
			tmpl["webhook"] = map[string]interface{}{webhookName: map[string]interface{}{"method": "POST", "body": body}}
		}
		y, err := goyaml.Marshal(tmpl)
		if err != nil {
			return nil, errors.Wrap(err, "")
		}
		templates["template."+t.name] = string(y)
	}
	triggers := map[string]interface{}{}
	for _, t := range []struct{ name, description, when, send string }{
		{triggerSyncFailed, "The Application's sync failed",
			"app.status.operationState != nil and app.status.operationState.phase in ['Error', 'Failed']",
			"app-sync-failed"},
		{triggerHealthDegraded, "The Application's health is Degraded",
			"app.status.health.status == 'Degraded'", "app-health-degraded"},
	} {
		y, err := goyaml.Marshal([]interface{}{map[string]interface{}{
			descriptionKey: t.description,
			"when":         t.when,
			"send":         []string{t.send},
		}})
		if err != nil {
			return nil, errors.Wrap(err, "")
		}
		triggers["trigger."+t.name] = string(y)
	}
	names := []string{triggerSyncFailed, triggerHealthDegraded}
	sort.Strings(names)
	return map[string]interface{}{
		"secret":    map[string]interface{}{"create": false},
		"notifiers": map[string]interface{}{name: string(svc)},
		"subscriptions": []interface{}{map[string]interface{}{
			"recipients": []string{n.recipient()},
			"triggers":   names,
		}},
		"templates": templates,
		"triggers":  triggers,
	}, nil
}
