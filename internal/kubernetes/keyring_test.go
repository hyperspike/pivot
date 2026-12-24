package kubernetes

import (
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/runtime"
	k8stesting "k8s.io/client-go/testing"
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

// A repo server that never imports a key is restarted, and only it; one that
// does, or whose keyring pivot can't read, is left alone.
func TestWaitRepoServerKeys(t *testing.T) {
	interval, attempts := retryInterval, keyringAttempts
	retryInterval, keyringAttempts = time.Millisecond, 3
	t.Cleanup(func() { retryInterval, keyringAttempts = interval, attempts })

	all, some := keyringHas(testPivotKeyID, testForgeKeyID), keyringHas(testPivotKeyID)
	const stuck = "argocd-repo-server-stuck"
	for _, c := range []struct {
		name string
		// exec answers gpg on the stuck pod's nth look, from 1.
		exec func(look int) execFunc
		// replaced is whether the Deployment replaces a deleted pod.
		replaced bool
		looks    int
		deleted  bool
		err      string
	}{
		{"imports it late", func(n int) execFunc {
			if n < 3 {
				return some
			}
			return all
		}, true, 3, false, ""},
		{"never imports it", func(int) execFunc { return some }, true, 3, true, ""},
		{"isn't replaced", func(int) execFunc { return some }, false, 3, true, "no repo server pod is running"},
		{"can't be read", func(int) execFunc {
			return func(string, string, string, []string) (string, error) { return "", errors.New("forbidden") }
		}, true, 1, false, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			var objs []runtime.Object
			for _, o := range healthy() {
				if o.(interface{ GetKind() string }).GetKind() != "Pod" {
					objs = append(objs, o)
				}
			}
			k, client := checkK8s(t, append(objs, repoServerPod(stuck, "Running"))...)
			looks, listed := 0, false
			k.exec = func(ns, pod, container string, command []string) (string, error) {
				if command[0] == "ls" {
					listed = true
					return "", nil
				}
				if pod != stuck {
					return all(ns, pod, container, command)
				}
				looks++
				return c.exec(looks)(ns, pod, container, command)
			}
			var deleted []string
			client.PrependReactor("delete", "pods", func(a k8stesting.Action) (bool, runtime.Object, error) {
				deleted = append(deleted, a.(k8stesting.DeleteAction).GetName())
				if c.replaced {
					if err := client.Tracker().Create(podsGVR, repoServerPod("argocd-repo-server-new", "Running"), ARGOCD); err != nil {
						t.Error(err)
					}
				}
				return false, nil, nil
			})
			err := k.WaitRepoServerKeys()
			switch {
			case c.err == "" && c.name != "can't be read" && err != nil:
				t.Errorf("error %v", err)
			case c.err != "" && (err == nil || !strings.Contains(err.Error(), c.err)):
				t.Errorf("error %v, want %q", err, c.err)
			case c.name == "can't be read" && (err == nil || !strings.Contains(err.Error(), "forbidden")):
				t.Errorf("error %v, want why it can't be read", err)
			}
			if looks != c.looks {
				t.Errorf("looked %d times, want %d", looks, c.looks)
			}
			if (len(deleted) == 1 && deleted[0] == stuck) != c.deleted || len(deleted) > 1 {
				t.Errorf("deleted %v, want deleted %v", deleted, c.deleted)
			}
			if listed != c.deleted {
				t.Errorf("listed the mounted keys: %v, want %v", listed, c.deleted)
			}
		})
	}

	k := dryK8s(t)
	if err := k.WaitRepoServerKeys(); err != nil {
		t.Errorf("dry run: %v", err)
	}
}
