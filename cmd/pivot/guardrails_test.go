package main

import (
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"go.uber.org/zap"
	"sigs.k8s.io/kustomize/api/krusty"
	"sigs.k8s.io/kustomize/kyaml/filesys"

	"hyperspike.io/pivot/internal/git"
	"hyperspike.io/pivot/internal/kubernetes"
)

// testChannel is the Slack channel the tests' notifications go to.
const testChannel = "ops"

// testArgoHost is --argocd-host in the tests.
const testArgoHost = "argocd.example.com"

func TestParseNotify(t *testing.T) {
	files := map[string]string{
		"slack.env": "SLACK_TOKEN=xoxb-1\n",
		"hook.env":  "WEBHOOK_URL=https://hooks.example/x\n",
	}
	read := func(p string) ([]byte, error) {
		if b, ok := files[p]; ok {
			return []byte(b), nil
		}
		return nil, errors.New("no such file")
	}
	for _, tc := range []struct {
		name string
		s    notifySettings
		want kubernetes.NotifyService
		err  string
	}{
		{name: "nothing"},
		{name: "slack", s: notifySettings{service: "slack", to: testChannel, credentialsFile: "slack.env"},
			want: kubernetes.NotifySlack},
		{name: "webhook", s: notifySettings{service: "webhook", credentialsFile: "hook.env"}, want: kubernetes.NotifyWebhook},
		{name: "to without notify", s: notifySettings{to: testChannel}, err: "--notify-to needs --notify"},
		{name: "file without notify", s: notifySettings{credentialsFile: "slack.env"},
			err: "--notify-credentials-file needs --notify"},
		{name: "unknown service", s: notifySettings{service: "pager"}, err: "unknown service"},
		{name: "no file", s: notifySettings{service: "slack", to: testChannel}, err: "needs --notify-credentials-file"},
		{name: "missing file", s: notifySettings{service: "slack", to: testChannel, credentialsFile: "gone"},
			err: "no such file"},
		{name: "wrong service's file", s: notifySettings{service: "webhook", credentialsFile: "slack.env"},
			err: "webhook doesn't use SLACK_TOKEN"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.s.readFile = read
			n, err := parseNotify(tc.s)
			if tc.err != "" {
				if err == nil || !strings.Contains(err.Error(), tc.err) {
					t.Fatalf("err = %v, want %q", err, tc.err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if tc.want == "" {
				if n != nil {
					t.Errorf("got %+v without --notify", n)
				}
				return
			}
			if n == nil || n.Service != tc.want {
				t.Errorf("got %+v, want %s", n, tc.want)
			}
		})
	}
}

// The policies pivot commits build with kustomize, as Argo CD builds them,
// with no namespace on any of them.
func TestGatekeeperPoliciesBuild(t *testing.T) {
	dir := t.TempDir()
	r, err := git.CreateRepo(t.Context(), zap.NewNop().Sugar(), filepath.Join(dir, "infra"), git.DefaultVersions)
	if err != nil {
		t.Fatal(err)
	}
	files, err := kubernetes.GatekeeperPolicyFiles()
	if err != nil {
		t.Fatal(err)
	}
	if err := r.AddManifests(kubernetes.GatekeeperPolicies, files); err != nil {
		t.Fatal(err)
	}
	m, err := krusty.MakeKustomizer(krusty.MakeDefaultOptions()).Run(filesys.MakeFsOnDisk(),
		filepath.Join(dir, "infra", kubernetes.GatekeeperPolicies))
	if err != nil {
		t.Fatal(err)
	}
	templates, constraints := 0, 0
	for _, res := range m.Resources() {
		if res.GetNamespace() != "" {
			t.Errorf("%s %s has namespace %s", res.GetKind(), res.GetName(), res.GetNamespace())
		}
		if res.GetKind() == "ConstraintTemplate" {
			templates++
		} else {
			constraints++
		}
	}
	if templates == 0 || templates != constraints {
		t.Errorf("built %d templates and %d constraints", templates, constraints)
	}
}
