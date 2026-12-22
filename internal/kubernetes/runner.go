package kubernetes

import (
	"fmt"

	"github.com/Masterminds/semver/v3"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

const (
	// RunnerName is the Runner pivot run --actions creates: the infra
	// org's Actions runners.
	RunnerName = "runner"

	// RunnerLabel is the runs-on label pivot's runners offer, and the job
	// image it runs, which has the Docker CLI that building an image
	// needs.
	RunnerLabel = "ubuntu-latest:docker://docker.gitea.com/runner-images:ubuntu-latest"

	// minUserNamespacesKube is the first Kubernetes release whose pods
	// can run in a user namespace without a feature gate, which the
	// runners need.
	minUserNamespacesKube = "1.33.0"
)

// CreateRunner creates the Actions runners for the infra org's repos, a
// forge-operator Runner, and adds it to the forge's file. Run it after
// CreateGitea, whose Org it registers in.
//
// The runners run jobs in containers of a Docker daemon in each runner pod,
// as root of the pod's own user namespace (rootless and userNamespaces), so
// the pod isn't privileged, and a job that escapes its container is an
// unprivileged user on the node.
func (k *K8s) CreateRunner() error {
	runner := &unstructured.Unstructured{
		Object: map[string]interface{}{
			APIVERSION: forgeAPIVersion,
			KIND:       "Runner",
			METADATA: map[string]interface{}{
				NAME:      RunnerName,
				NAMESPACE: k.namespace,
			},
			SPEC: map[string]interface{}{
				"org":            map[string]interface{}{NAME: infraOrg},
				"rootless":       true,
				"userNamespaces": true,
				"labels":         []interface{}{RunnerLabel},
			},
		},
	}
	k.list[GITEA] = append(k.list[GITEA], runner)
	return k.createForge("runners", runner)
}

// CheckUserNamespaces returns an error if the cluster's Kubernetes, version
// (as Server returns it), is too old to run pods in a user namespace, as
// pivot run --actions' runners do. It can't tell whether the nodes' kernel
// and container runtime can; see docs/actions.md.
func CheckUserNamespaces(version string) error {
	have, err := semver.NewVersion(version)
	if err != nil {
		return fmt.Errorf("the API server's version %q: %w", version, err)
	}
	// Only the release counts: a provider's suffix, such as
	// v1.33.0-eks-1, would make it a pre-release of 1.33.0.
	release := semver.New(have.Major(), have.Minor(), have.Patch(), "", "")
	if release.LessThan(semver.MustParse(minUserNamespacesKube)) {
		return fmt.Errorf("--actions' runners run in a user namespace, which needs Kubernetes %s or later; "+
			"the cluster runs %s", minUserNamespacesKube, version)
	}
	return nil
}

// IngressBodySizeAnnotation is ingress-nginx's limit on the size of a
// request's body, which pivot lifts on the forge's Ingress: "0" is no
// limit. Other ingress controllers ignore it.
const IngressBodySizeAnnotation = "nginx.ingress.kubernetes.io/proxy-body-size"
