package kubernetes

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/pkg/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	sigsyaml "sigs.k8s.io/yaml"
)

// A sample app (pivot app add --sample) is a repo in the infra org whose
// workflow builds an image and pushes it to the org's registry, as a bot,
// and an app in the infra repo that runs it.
const (
	// PackagersTeam is the infra org's team whose members may push
	// packages, such as images, to the org's registry, and do nothing else.
	PackagersTeam = "packagers"
	// SamplePullSecret is the Secret, in a sample app's namespace, the
	// kubelet pulls its image with: the read-only reader's credentials
	// for the forge's registry.
	SamplePullSecret = "registry"
	// SampleTokenKey is the key of the bot's token in its Secret, which
	// forge-operator writes.
	SampleTokenKey = "token"
	// samplePort is the port the sample's image listens on.
	samplePort = 8080

	emailKey    = "email"
	httpPort    = "http"
	portKey     = "port"
	valueKey    = "value"
	passwordKey = "password"
)

// SampleBot is the bot a sample app's workflow pushes its image as.
func SampleBot(app string) string {
	return app + "-ci"
}

// SampleTokenSecret is the Secret forge-operator writes SampleBot's token
// to.
func SampleTokenSecret(app string) string {
	return SampleBot(app) + "-token"
}

// SampleImage is the image a sample app's workflow pushes, without a tag:
// the forge's public host, then the infra org, as the nodes pull it.
func SampleImage(remote, app string) string {
	return remote + "/" + infraOrg + "/" + app
}

// SampleForgeYAML returns the forge objects of a sample app, for the
// forge's directory, whose kustomization sets their namespace: a bot that
// may push to the infra org's registry, with a write:package token, and
// the app's source repo, which has the token as the Actions secret
// REGISTRY_TOKEN, and where to push as variables. forge is the Forge's
// name and remote its public host.
func SampleForgeYAML(forge, remote, app string) ([]byte, error) {
	bot := SampleBot(app)
	user := map[string]interface{}{
		APIVERSION: forgeAPIVersion,
		KIND:       kindUser,
		METADATA:   map[string]interface{}{NAME: bot},
		SPEC: map[string]interface{}{
			// Nobody signs in as it: the operator mints its token
			// with the forge's admin account. Its address is one
			// nobody gets mail at, so it can't be used to reset its
			// password.
			"bot":      true,
			emailKey:   bot + "@noreply.invalid",
			"fullName": "CI for " + app,
			"tokens": []interface{}{map[string]interface{}{
				NAME:          "packages",
				"scopes":      []interface{}{"write:package"},
				secretNameKey: SampleTokenSecret(app),
			}},
			"instance": map[string]interface{}{NAME: forge},
		},
	}
	repo := map[string]interface{}{
		APIVERSION: forgeAPIVersion,
		KIND:       "Repo",
		METADATA:   map[string]interface{}{NAME: app},
		SPEC: map[string]interface{}{
			descriptionKey: "Sample app: its workflow builds an image and pushes it to the infra org's registry",
			privateKey:     true,
			"org":          map[string]interface{}{NAME: infraOrg},
			"actions": map[string]interface{}{
				secretsKey: []interface{}{map[string]interface{}{
					NAME: "REGISTRY_TOKEN",
					"secretKeyRef": map[string]interface{}{
						NAME:         SampleTokenSecret(app),
						secretKeyKey: SampleTokenKey,
					},
				}},
				"variables": []interface{}{
					map[string]interface{}{NAME: "REGISTRY", valueKey: remote},
					map[string]interface{}{NAME: "REGISTRY_USER", valueKey: bot},
					map[string]interface{}{NAME: "IMAGE", valueKey: SampleImage(remote, app)},
				},
			},
		},
	}
	var b strings.Builder
	for i, obj := range []map[string]interface{}{user, repo} {
		y, err := sigsyaml.Marshal(obj)
		if err != nil {
			return nil, err
		}
		if i > 0 {
			b.WriteString("---\n")
		}
		b.Write(y)
	}
	return []byte(b.String()), nil
}

// SampleAppFiles returns the manifests of a sample app's directory in the
// infra repo, by file name: a Deployment of image, pulled with
// SamplePullSecret, and a Service in front of it on port 80.
func SampleAppFiles(app, image string) (map[string][]byte, error) {
	labels := map[string]interface{}{"app.kubernetes.io/name": app}
	deployment := map[string]interface{}{
		APIVERSION: "apps/v1",
		KIND:       "Deployment",
		METADATA:   map[string]interface{}{NAME: app, LABELS: labels},
		SPEC: map[string]interface{}{
			"replicas": 1,
			"selector": map[string]interface{}{"matchLabels": labels},
			"template": map[string]interface{}{
				METADATA: map[string]interface{}{LABELS: labels},
				SPEC: map[string]interface{}{
					"imagePullSecrets": []interface{}{map[string]interface{}{NAME: SamplePullSecret}},
					"securityContext": map[string]interface{}{
						"runAsNonRoot":   true,
						"seccompProfile": map[string]interface{}{TYPE: "RuntimeDefault"},
					},
					"containers": []interface{}{map[string]interface{}{
						NAME:    app,
						"image": image,
						// The workflow pushes :main on every push
						// to main, so a restart pulls the latest.
						"imagePullPolicy": "Always",
						"ports": []interface{}{map[string]interface{}{
							NAME: httpPort, "containerPort": samplePort,
						}},
						"readinessProbe": map[string]interface{}{
							"httpGet": map[string]interface{}{"path": "/", portKey: httpPort},
						},
						"resources": map[string]interface{}{
							"requests": map[string]interface{}{"cpu": "10m", "memory": "16Mi"},
							"limits":   map[string]interface{}{"memory": "64Mi"},
						},
						"securityContext": map[string]interface{}{
							"allowPrivilegeEscalation": false,
							"readOnlyRootFilesystem":   true,
							"capabilities":             map[string]interface{}{"drop": []interface{}{"ALL"}},
						},
						"volumeMounts": []interface{}{map[string]interface{}{
							NAME: "tmp", "mountPath": "/tmp",
						}},
					}},
					"volumes": []interface{}{map[string]interface{}{
						NAME: "tmp", "emptyDir": map[string]interface{}{},
					}},
				},
			},
		},
	}
	service := map[string]interface{}{
		APIVERSION: "v1",
		KIND:       "Service",
		METADATA:   map[string]interface{}{NAME: app, LABELS: labels},
		SPEC: map[string]interface{}{
			"selector": labels,
			"ports": []interface{}{map[string]interface{}{
				NAME: httpPort, portKey: 80, "targetPort": httpPort,
			}},
		},
	}
	files := map[string][]byte{}
	for name, obj := range map[string]map[string]interface{}{"deployment.yaml": deployment, "service.yaml": service} {
		y, err := sigsyaml.Marshal(obj)
		if err != nil {
			return nil, err
		}
		files[name] = y
	}
	return files, nil
}

// WorkflowsDir is where forge looks for a repo's workflows.
func (f Forge) WorkflowsDir() string {
	if f == Gitea {
		return ".gitea/workflows"
	}
	return ".forgejo/workflows"
}

// SampleSource returns the files of a sample app's source repo, by path:
// a page for nginx to serve, its Dockerfile, and a workflow that builds the
// image on every push to main and pushes it, tagged main and with the
// commit, as the bot, with the variables and secret of SampleForgeYAML.
func SampleSource(forge Forge, app string) map[string][]byte {
	workflow := `# Builds the image on every push to main, and pushes it to the infra org's
# registry as ` + SampleBot(app) + `, tagged main and with the commit's ID. The
# Repo in the infra repo sets the variables and REGISTRY_TOKEN.
name: build
on:
  push:
    branches: [main]
jobs:
  image:
    runs-on: ubuntu-latest
    steps:
      - uses: actions/checkout@v4
      - name: Log in to the registry
        run: echo "${{ secrets.REGISTRY_TOKEN }}" | docker login "${{ vars.REGISTRY }}" -u "${{ vars.REGISTRY_USER }}" --password-stdin
      - name: Build
        run: docker build -t "${{ vars.IMAGE }}:main" -t "${{ vars.IMAGE }}:${GITHUB_SHA::12}" .
      - name: Push
        run: docker push --all-tags "${{ vars.IMAGE }}"
`
	return map[string][]byte{
		"index.html": []byte(`<!DOCTYPE html>
<html>
<head><title>` + app + `</title></head>
<body>
<h1>` + app + `</h1>
<p>Built by the forge's Actions runners, pushed to its registry, and deployed by Argo CD.</p>
</body>
</html>
`),
		"Dockerfile": []byte(`# nginx as an unprivileged user, on port 8080.
FROM nginxinc/nginx-unprivileged:1.29-alpine
COPY index.html /usr/share/nginx/html/index.html
`),
		forge.WorkflowsDir() + "/build.yaml": []byte(workflow),
		"README.md": []byte("# " + app + "\n\nA sample app from `pivot app add --sample`. Each push to `main` runs\n`" +
			forge.WorkflowsDir() + "/build.yaml`, which builds the image and pushes it to the\ninfra org's registry. " +
			"The infra repo's `" + app + "/` directory runs it.\n"),
	}
}

// CreateSamplePullSecret creates namespace, if it isn't there, and in it
// SamplePullSecret, from which the kubelet pulls images from the forge's
// registry at remote as the read-only reader. Argo CD adopts the namespace
// when it syncs the app. Neither is in git, since the Secret holds the
// reader's password. One that's there already is left alone.
func (k *K8s) CreateSamplePullSecret(namespace, remote string) error {
	if k.dryRun {
		return nil
	}
	password, err := k.GetPivotPassword(ArgoReader)
	if err != nil {
		return fmt.Errorf("reading the %s user's password: %w", ArgoReader, err)
	}
	if err := k.CreateNamespace(namespace); err != nil {
		return err
	}
	auth := base64.StdEncoding.EncodeToString([]byte(ArgoReader + ":" + password))
	config, err := json.Marshal(map[string]interface{}{
		"auths": map[string]interface{}{
			remote: map[string]interface{}{"username": ArgoReader, passwordKey: password, "auth": auth},
		},
	})
	if err != nil {
		return errors.Wrap(err, "")
	}
	secret := &unstructured.Unstructured{Object: map[string]interface{}{
		APIVERSION: "v1",
		KIND:       kindSecret,
		METADATA:   map[string]interface{}{NAME: SamplePullSecret, NAMESPACE: namespace},
		TYPE:       "kubernetes.io/dockerconfigjson",
		stringDataKey: map[string]interface{}{
			".dockerconfigjson": string(config),
		},
	}}
	return k.create(secretsGVR, secret)
}

// InfraOrg is the org pivot run creates on the forge, which owns the infra
// repo, the charts and the sample apps' repos and images.
const InfraOrg = infraOrg
