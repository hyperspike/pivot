package kubernetes

import (
	"errors"
	"reflect"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/runtime"
)

func TestKeyringIDs(t *testing.T) {
	out, err := keyringHas("120794a6c80f7712")("", "", repoServerContainer, []string{"gpg"})
	if err != nil {
		t.Fatal(err)
	}
	// Primary keys and subkeys, either of which can sign; not fingerprints
	// or user IDs.
	want := map[string]bool{"120794A6C80F7712": true, "0000000000000001": true}
	if got := keyringIDs(out + "\ngpg: unsafe permissions\n"); !reflect.DeepEqual(got, want) {
		t.Errorf("keyringIDs = %v, want %v", got, want)
	}
}

func TestCheckRepoServerKeys(t *testing.T) {
	// healthy's objects, with the repo server's pods replaced by pods.
	objs := func(pods ...runtime.Object) []runtime.Object {
		var out []runtime.Object
		for _, o := range healthy() {
			if o.(interface{ GetKind() string }).GetKind() != "Pod" {
				out = append(out, o)
			}
		}
		return append(out, pods...)
	}
	running := repoServerPod("argocd-repo-server-a", "Running")
	for _, c := range []struct {
		name    string
		objs    []runtime.Object
		exec    execFunc
		outcome Outcome
		detail  string
	}{
		{"every key", objs(running), nil, Pass, "trusts the 2 keys"},
		{"the forge's key not yet copied", objs(running), keyringHas(testPivotKeyID), Fail,
			"argocd-repo-server-a lacks " + testForgeKeyID},
		{"keys in another case", objs(running), keyringHas(strings.ToLower(testPivotKeyID), strings.ToLower(testForgeKeyID)),
			Pass, "trusts the 2 keys"},
		{"no pods/exec", objs(running), func(string, string, string, []string) (string, error) {
			return "", errors.New("forbidden")
		}, Warn, "argocd-repo-server-a (forbidden)"},
		{"no repo server running", objs(repoServerPod("argocd-repo-server-p", "Pending")), nil, Fail,
			"no repo server pod is running"},
		{"one pod behind", objs(running, repoServerPod("argocd-repo-server-b", "Running")), nil, Fail, "lacks"},
	} {
		t.Run(c.name, func(t *testing.T) {
			k, _ := checkK8s(t, c.objs...)
			if c.name == "one pod behind" {
				k.exec = func(ns, pod, container string, command []string) (string, error) {
					if pod == "argocd-repo-server-b" {
						return keyringHas(testPivotKeyID)(ns, pod, container, command)
					}
					return keyringHas(testPivotKeyID, testForgeKeyID)(ns, pod, container, command)
				}
			} else if c.exec != nil {
				k.exec = c.exec
			}
			got := k.checkRepoServerKeys()
			if got.Outcome != c.outcome || !strings.Contains(got.Detail, c.detail) {
				t.Errorf("got %s %q, want %s containing %q", got.Outcome, got.Detail, c.outcome, c.detail)
			}
			if c.name == "one pod behind" && strings.Contains(got.Detail, "argocd-repo-server-a") {
				t.Errorf("blames the pod that has every key: %q", got.Detail)
			}
		})
	}

	// No ConfigMap, or one that trusts nothing: Argo CD syncs nothing.
	var without []runtime.Object
	for _, o := range objs(running) {
		if o.(interface{ GetName() string }).GetName() != argoGPGKeysCM {
			without = append(without, o)
		}
	}
	k, _ := checkK8s(t, without...)
	if got := k.checkRepoServerKeys(); got.Outcome != Fail || !strings.Contains(got.Detail, "not found") {
		t.Errorf("no ConfigMap: %s %q", got.Outcome, got.Detail)
	}
	k, _ = checkK8s(t, append(without, obj("v1", "ConfigMap", ARGOCD, argoGPGKeysCM, nil))...)
	if got := k.checkRepoServerKeys(); got.Outcome != Fail || !strings.Contains(got.Detail, "trusts no keys") {
		t.Errorf("empty ConfigMap: %s %q", got.Outcome, got.Detail)
	}
}
