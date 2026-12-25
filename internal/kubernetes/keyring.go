package kubernetes

import (
	"bytes"
	"context"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/pkg/errors"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/kubernetes/scheme"
	corev1client "k8s.io/client-go/kubernetes/typed/core/v1"
	"k8s.io/client-go/tools/remotecommand"
	"k8s.io/streaming/pkg/httpstream"
)

// Argo CD's repo server verifies commits against a GnuPG keyring of its own,
// which it imports from argocd-gpg-keys-cm. It reads the ConfigMap from a
// volume, and the kubelet refreshes a ConfigMap's volume only every minute or
// two. Until then, the repo server refuses commits signed by a key pivot has
// just trusted: the forge's, added at the end of pivot run.
const (
	// repoServerLabel selects the repo server's pods.
	repoServerLabel = "app.kubernetes.io/name=argocd-repo-server"
	// repoServerContainer is the container that verifies commits.
	repoServerContainer = "repo-server"
	// repoServerKeyring is the keyring's GnuPG home in that container.
	repoServerKeyring = "/app/config/gpg/keys"
	// repoServerKeySource is where argocd-gpg-keys-cm is mounted in it.
	repoServerKeySource = "/app/config/gpg/source"
	// execTimeout bounds one command run in a pod.
	execTimeout = 20 * time.Second
)

var podsGVR = corev1.SchemeGroupVersion.WithResource("pods")

// execFunc runs command in container of the pod, and returns its output.
type execFunc func(namespace, pod, container string, command []string) (string, error)

// execInPod runs command in container of the pod, over a WebSocket, or over
// SPDY with an API server that doesn't offer one, as kubectl exec does.
func (k *K8s) execInPod(namespace, pod, container string, command []string) (string, error) {
	if k.config == nil {
		return "", errors.New("no cluster to run it in")
	}
	core, err := corev1client.NewForConfig(k.config)
	if err != nil {
		return "", errors.Wrap(err, "")
	}
	req := core.RESTClient().Post().Resource("pods").Namespace(namespace).Name(pod).SubResource("exec").
		VersionedParams(&corev1.PodExecOptions{
			Container: container, Command: command, Stdout: true, Stderr: true,
		}, scheme.ParameterCodec)
	spdy, err := remotecommand.NewSPDYExecutor(k.config, "POST", req.URL())
	if err != nil {
		return "", errors.Wrap(err, "")
	}
	ws, err := remotecommand.NewWebSocketExecutor(k.config, "GET", req.URL().String())
	if err != nil {
		return "", errors.Wrap(err, "")
	}
	exec, err := remotecommand.NewFallbackExecutor(ws, spdy, func(err error) bool {
		return httpstream.IsUpgradeFailure(err) || httpstream.IsHTTPSProxyError(err)
	})
	if err != nil {
		return "", errors.Wrap(err, "")
	}
	ctx, cancel := context.WithTimeout(k.ctx, execTimeout)
	defer cancel()
	var stdout, stderr bytes.Buffer
	if err := exec.StreamWithContext(ctx, remotecommand.StreamOptions{Stdout: &stdout, Stderr: &stderr}); err != nil {
		if msg := strings.TrimSpace(stderr.String()); msg != "" {
			return "", fmt.Errorf("%w: %s", err, msg)
		}
		return "", errors.Wrap(err, "")
	}
	return stdout.String(), nil
}

// keyringIDs are the IDs of the keys and subkeys in gpg --with-colons
// output.
func keyringIDs(out string) map[string]bool {
	ids := map[string]bool{}
	for _, line := range strings.Split(out, "\n") {
		f := strings.Split(line, ":")
		if len(f) > 4 && (f[0] == "pub" || f[0] == "sub") {
			ids[strings.ToUpper(f[4])] = true
		}
	}
	return ids
}

// checkRepoServerKeys checks that every running repo server pod has every
// key in argocd-gpg-keys-cm in its keyring, so Argo CD verifies the commits
// they sign. A pod pivot can't run gpg in, such as without pods/exec, is
// only a warning.
func (k *K8s) checkRepoServerKeys() Check {
	c, _ := k.repoServerKeys()
	return c
}

// repoServerKeys is checkRepoServerKeys, and the pods that lack a key.
func (k *K8s) repoServerKeys() (Check, []string) {
	const name = "Argo CD's keyring"
	cm, c, _ := k.get(name, configMapsGVR, ARGOCD, argoGPGKeysCM)
	if c != nil {
		return *c, nil
	}
	data, _ := cm.Object["data"].(map[string]interface{})
	want := make([]string, 0, len(data))
	for id := range data {
		want = append(want, strings.ToUpper(id))
	}
	sort.Strings(want)
	if len(want) == 0 {
		return fail(name, "%s trusts no keys, so Argo CD syncs no commit", argoGPGKeysCM), nil
	}
	pods, err := k.client.Resource(podsGVR).Namespace(ARGOCD).List(k.ctx, metav1.ListOptions{LabelSelector: repoServerLabel})
	if err != nil {
		return warn(name, "can't list the repo server's pods: %v", err), nil
	}
	running := 0
	var missing, unread, lagging []string
	for i := range pods.Items {
		pod := &pods.Items[i]
		if phase, _, _ := unstructured.NestedString(pod.Object, statusField, "phase"); phase != string(corev1.PodRunning) ||
			pod.GetDeletionTimestamp() != nil {
			continue
		}
		running++
		out, err := k.exec(ARGOCD, pod.GetName(), repoServerContainer,
			[]string{"gpg", "--homedir", repoServerKeyring, "--list-keys", "--with-colons"})
		if err != nil {
			unread = append(unread, fmt.Sprintf("%s (%v)", pod.GetName(), err))
			continue
		}
		have := keyringIDs(out)
		var lack []string
		for _, id := range want {
			if !have[id] {
				lack = append(lack, id)
			}
		}
		if len(lack) > 0 {
			lagging = append(lagging, pod.GetName())
			missing = append(missing, pod.GetName()+" lacks "+strings.Join(lack, ", "))
		}
	}
	switch {
	case running == 0:
		return fail(name, "no repo server pod is running"), nil
	case len(missing) > 0:
		return fail(name, "%s: the kubelet copies %s to the repo server every minute or two, "+
			"and until then Argo CD refuses commits those keys signed", strings.Join(missing, "; "), argoGPGKeysCM), lagging
	case len(unread) > 0:
		return warn(name, "can't read the keyring of %s", strings.Join(unread, ", ")), nil
	}
	return pass(name, "the repo server trusts the %d keys in %s", len(want), argoGPGKeysCM), nil
}

// RestartRepoServer deletes the repo server's pods, for its Deployment to
// replace. A pod imports every key in argocd-gpg-keys-cm as it starts,
// where a running one sees a new key only once the kubelet refreshes the
// ConfigMap's volume, a minute or two after TrustGPGKeys: pivot run
// restarts it rather than wait. Argo CD syncs nothing before the handoff,
// so the repo server isn't missed while it starts.
func (k *K8s) RestartRepoServer() error {
	if k.dryRun {
		k.log.Infow("Dry run: Deleting resources", NAMESPACE, ARGOCD, KIND, "Pod", "selector", repoServerLabel)
		return nil
	}
	err := k.client.Resource(podsGVR).Namespace(ARGOCD).DeleteCollection(k.ctx, metav1.DeleteOptions{},
		metav1.ListOptions{LabelSelector: repoServerLabel})
	return errors.Wrapf(err, "restarting the repo server's pods in %s", ARGOCD)
}

// keyringAttempts is how many times, retryInterval apart, WaitRepoServerKeys
// looks before it restarts a pod, and again after: 3 minutes, where the
// kubelet takes up to about two.
var keyringAttempts = 36

// WaitRepoServerKeys waits for the repo server to have every key in
// argocd-gpg-keys-cm. The repo server imports a key when it sees its file
// appear in the volume, and has been seen never to; a pod imports every key
// as it starts, so one still without a key is deleted, for its Deployment to
// replace. It returns an error if a key is missing after that too, or if
// pivot can't read the keyring, in which case it restarts nothing.
func (k *K8s) WaitRepoServerKeys() error {
	if k.dryRun {
		return nil
	}
	c, lagging, err := k.pollRepoServerKeys()
	if err != nil || c.Outcome == Pass {
		return err
	}
	if len(lagging) == 0 {
		return errors.New(c.Detail)
	}
	for _, pod := range lagging {
		// What the kubelet put there tells a volume it didn't refresh
		// from a change the repo server missed.
		files, err := k.exec(ARGOCD, pod, repoServerContainer, []string{"ls", "-la", repoServerKeySource})
		if err != nil {
			files = err.Error()
		}
		k.log.Warnw("the repo server hasn't imported every trusted key; restarting it", "pod", pod,
			"error", c.Detail, repoServerKeySource, files)
		err = k.client.Resource(podsGVR).Namespace(ARGOCD).Delete(k.ctx, pod, metav1.DeleteOptions{})
		if err != nil && !apierrors.IsNotFound(err) {
			return errors.Wrapf(err, "restarting %s", pod)
		}
	}
	c, _, err = k.pollRepoServerKeys()
	if err != nil || c.Outcome == Pass {
		return err
	}
	return errors.New(c.Detail)
}

// pollRepoServerKeys checks the repo server's keys until they're all there,
// or can't be read, or keyringAttempts run out, and returns the last result.
func (k *K8s) pollRepoServerKeys() (Check, []string, error) {
	for i := 0; ; i++ {
		c, lagging := k.repoServerKeys()
		if c.Outcome != Fail || i+1 >= keyringAttempts {
			return c, lagging, nil
		}
		k.log.Infow("waiting", "for", "the repo server to import the trusted keys", "try", i, "error", c.Detail)
		select {
		case <-k.ctx.Done():
			return c, nil, k.ctx.Err()
		case <-time.After(retryInterval):
		}
	}
}
