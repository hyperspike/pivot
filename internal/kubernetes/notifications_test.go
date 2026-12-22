package kubernetes

import (
	"strings"
	"testing"

	goyaml "gopkg.in/yaml.v2"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// Where the tests' notifications go.
const (
	testChannel = "ops"
	testEmail   = "ops@example.com"
)

func TestParseNotifyCredentials(t *testing.T) {
	for _, tc := range []struct {
		name    string
		svc     NotifyService
		raw     string
		want    map[string]string
		wantErr string
	}{
		{name: "webhook", svc: NotifyWebhook, raw: "# hook\nWEBHOOK_URL = https://h.example/x?token=t\n",
			want: map[string]string{webhookURL: "https://h.example/x?token=t"}},
		{name: "slack", svc: NotifySlack, raw: "SLACK_TOKEN=xoxb-1\n", want: map[string]string{slackToken: "xoxb-1"}},
		{name: "missing", svc: NotifySlack, raw: "\n", wantErr: "slack needs SLACK_TOKEN"},
		{name: "other service's key", svc: NotifyWebhook, raw: "WEBHOOK_URL=https://h\nSLACK_TOKEN=x\n",
			wantErr: "webhook doesn't use SLACK_TOKEN"},
		{name: "not key=value", svc: NotifySlack, raw: "xoxb-secret\n", wantErr: "line 1 isn't KEY=value"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ParseNotifyCredentials(tc.svc, []byte(tc.raw))
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("err = %v, want %q", err, tc.wantErr)
				}
				// A line may be a secret, so no error shows one.
				if strings.Contains(err.Error(), "xoxb") {
					t.Errorf("the error shows a credential: %v", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if len(got) != len(tc.want) {
				t.Fatalf("got %v, want %v", got, tc.want)
			}
			for k, v := range tc.want {
				if got[k] != v {
					t.Errorf("%s = %q, want %q", k, got[k], v)
				}
			}
		})
	}
}

func emailCreds() map[string]string {
	return map[string]string{emailHost: "smtp.example.com", emailPort: "587", emailFrom: "argocd@example.com",
		emailUsername: "u", emailPassword: "p"}
}

func TestNotifyValidate(t *testing.T) {
	for _, tc := range []struct {
		name    string
		n       Notify
		wantErr string
	}{
		{name: "webhook", n: Notify{Service: NotifyWebhook, Credentials: map[string]string{webhookURL: "https://h.example/x"}}},
		{name: "webhook with to", n: Notify{Service: NotifyWebhook, To: "x",
			Credentials: map[string]string{webhookURL: "https://h.example/x"}}, wantErr: "not --notify-to"},
		{name: "webhook not a URL", n: Notify{Service: NotifyWebhook,
			Credentials: map[string]string{webhookURL: "ftp://secret-token@h"}}, wantErr: "isn't an http or https URL"},
		{name: "no credentials", n: Notify{Service: NotifySlack, To: testChannel}, wantErr: "needs --notify-credentials-file"},
		{name: "slack", n: Notify{Service: NotifySlack, To: testChannel, Credentials: map[string]string{slackToken: "t"}}},
		{name: "slack without channel", n: Notify{Service: NotifySlack, Credentials: map[string]string{slackToken: "t"}},
			wantErr: "the channel"},
		{name: "slack channel with a colon", n: Notify{Service: NotifySlack, To: "a:b",
			Credentials: map[string]string{slackToken: "t"}}, wantErr: "isn't a Slack channel"},
		{name: "email", n: Notify{Service: NotifyEmail, To: testEmail, Credentials: emailCreds()}},
		{name: "email without address", n: Notify{Service: NotifyEmail, Credentials: emailCreds()}, wantErr: "the address"},
		{name: "email bad address", n: Notify{Service: NotifyEmail, To: "Ops <ops@example.com>", Credentials: emailCreds()},
			wantErr: "isn't an email address"},
		{name: "email bad port", n: Notify{Service: NotifyEmail, To: testEmail,
			Credentials: func() map[string]string { c := emailCreds(); c[emailPort] = "smtp"; return c }()},
			wantErr: "isn't a port"},
		{name: "email username alone", n: Notify{Service: NotifyEmail, To: testEmail,
			Credentials: func() map[string]string { c := emailCreds(); delete(c, emailPassword); return c }()},
			wantErr: "or neither"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.n.Validate()
			if tc.wantErr == "" {
				if err != nil {
					t.Fatal(err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("err = %v, want %q", err, tc.wantErr)
			}
			if strings.Contains(err.Error(), "secret-token") {
				t.Errorf("the error shows the URL: %v", err)
			}
		})
	}
}

// The Secret has every secret credential, and the email settings that
// go in argocd-notifications-cm stay out of it.
func TestNotificationsSecret(t *testing.T) {
	s := (&Notify{Service: NotifyEmail, To: testEmail, Credentials: emailCreds()}).secret()
	if s.GetName() != NotificationsSecret || s.GetNamespace() != ARGOCD {
		t.Errorf("Secret %s/%s", s.GetNamespace(), s.GetName())
	}
	data, _, _ := unstructured.NestedStringMap(s.Object, stringDataKey)
	want := map[string]string{"email-username": "u", "email-password": "p"}
	if len(data) != len(want) {
		t.Errorf("stringData = %v, want %v", data, want)
	}
	for k, v := range want {
		if data[k] != v {
			t.Errorf("%s = %q, want %q", k, data[k], v)
		}
	}
}

// settingsFor returns n's notifications values, with each of
// argocd-notifications-cm's YAML-text entries parsed.
func settingsFor(t *testing.T, n *Notify) (map[string]interface{}, map[string]interface{}) {
	t.Helper()
	if err := n.Validate(); err != nil {
		t.Fatal(err)
	}
	s, err := n.NotificationSettings()
	if err != nil {
		t.Fatal(err)
	}
	parsed := map[string]interface{}{}
	for _, section := range []string{"notifiers", "templates", "triggers"} {
		for k, v := range s[section].(map[string]interface{}) {
			var out interface{}
			if err := goyaml.Unmarshal([]byte(v.(string)), &out); err != nil {
				t.Fatalf("%s %s isn't YAML: %v", section, k, err)
			}
			parsed[k] = out
		}
	}
	return s, parsed
}

func TestNotificationSettings(t *testing.T) {
	t.Run("webhook", func(t *testing.T) {
		n := &Notify{Service: NotifyWebhook,
			Credentials: map[string]string{webhookURL: "https://h.example/x", webhookAuthorization: "Bearer t"}}
		s, parsed := settingsFor(t, n)
		svc, ok := parsed["service.webhook.pivot"].(map[interface{}]interface{})
		if !ok {
			t.Fatalf("no service.webhook.pivot: %v", parsed)
		}
		if svc["url"] != "$webhook-url" {
			t.Errorf("url = %v, want a reference to the Secret", svc["url"])
		}
		if y, _ := goyaml.Marshal(svc); strings.Contains(string(y), "Bearer t") || strings.Contains(string(y), "h.example") {
			t.Errorf("the service holds a credential:\n%s", y)
		}
		if !strings.Contains(s["templates"].(map[string]interface{})["template.app-sync-failed"].(string), "webhook:\n  pivot:") {
			t.Error("app-sync-failed has no body for the webhook")
		}
		subs := s["subscriptions"].([]interface{})[0].(map[string]interface{})
		if r := subs["recipients"].([]string); len(r) != 1 || r[0] != webhookName {
			t.Errorf("recipients = %v, want the webhook's name", r)
		}
		if create := s["secret"].(map[string]interface{})["create"]; create != false {
			t.Errorf("the chart makes the Secret: secret.create = %v", create)
		}
	})
	t.Run("slack", func(t *testing.T) {
		s, parsed := settingsFor(t, &Notify{Service: NotifySlack, To: testChannel, Credentials: map[string]string{slackToken: "t"}})
		if svc := parsed["service.slack"].(map[interface{}]interface{}); svc["token"] != "$slack-token" {
			t.Errorf("token = %v", svc["token"])
		}
		subs := s["subscriptions"].([]interface{})[0].(map[string]interface{})
		if r := subs["recipients"].([]string); r[0] != "slack:"+testChannel {
			t.Errorf("recipients = %v", r)
		}
		if tr := subs["triggers"].([]string); strings.Join(tr, ",") != "on-health-degraded,on-sync-failed" {
			t.Errorf("triggers = %v", tr)
		}
	})
	t.Run("email", func(t *testing.T) {
		_, parsed := settingsFor(t, &Notify{Service: NotifyEmail, To: testEmail, Credentials: emailCreds()})
		svc := parsed["service.email"].(map[interface{}]interface{})
		// A number, not a reference: Argo CD Notifications only replaces
		// strings.
		if svc["port"] != 587 || svc["host"] != "smtp.example.com" || svc["password"] != "$email-password" {
			t.Errorf("service.email = %v", svc)
		}
		tmpl := parsed["template.app-health-degraded"].(map[interface{}]interface{})
		if _, ok := tmpl["email"]; !ok {
			t.Error("app-health-degraded has no email subject")
		}
	})
	t.Run("triggers", func(t *testing.T) {
		_, parsed := settingsFor(t, &Notify{Service: NotifySlack, To: testChannel, Credentials: map[string]string{slackToken: "t"}})
		for trigger, template := range map[string]string{
			"trigger.on-sync-failed":     "app-sync-failed",
			"trigger.on-health-degraded": "app-health-degraded",
		} {
			conds, ok := parsed[trigger].([]interface{})
			if !ok || len(conds) != 1 {
				t.Fatalf("%s = %v", trigger, parsed[trigger])
			}
			send := conds[0].(map[interface{}]interface{})["send"].([]interface{})
			if len(send) != 1 || send[0] != template {
				t.Errorf("%s sends %v, want %s", trigger, send, template)
			}
			if _, ok := parsed["template."+template]; !ok {
				t.Errorf("%s sends %s, which isn't defined", trigger, template)
			}
		}
	})
}

// With Notify, Argo CD's values carry the notifications, and without it
// there are none, so the chart keeps its defaults.
func TestArgoValuesNotify(t *testing.T) {
	s := ArgoSettings{ArgoHost: "argocd.example", GiteaHost: "git.example", Forge: Forgejo}
	v, err := s.Values()
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := v["notifications"]; ok {
		t.Error("notifications without Notify")
	}
	s.Notify = &Notify{Service: NotifySlack, To: testChannel, Credentials: map[string]string{slackToken: "t"}}
	if v, err = s.Values(); err != nil {
		t.Fatal(err)
	}
	if _, ok := v["notifications"]; !ok {
		t.Error("no notifications with Notify")
	}
}
