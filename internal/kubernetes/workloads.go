package kubernetes

import (
	"fmt"
	"net/netip"
	"strings"

	"github.com/pkg/errors"
	goyaml "gopkg.in/yaml.v2"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/validation"
)

// On a hub, each workload cluster's Argo CD pulls from Gitea a repo of its
// own, in an org apart from infra:
//
//   - The org is served on a hostname of its own, and only under the org's
//     path, so Gitea's API, its sign-in page and the infra repo aren't
//     reachable there.
//   - Each workload has a bot user, which can read its repo and nothing
//     else, so a workload's credential says nothing about the others.
//   - The tokens are in a namespace of their own, not beside Gitea's admin
//     password: crucible's Seeds go there too, and a Seed can hand a Secret
//     in its namespace to the workload's cloud account.
const (
	// Workloads is the Gitea org the workload clusters' repos are in, the
	// namespace their users, tokens and Seeds are in, and the directory of
	// the infra repo, and so the Application, those are committed to.
	Workloads = "workloads"
	// WorkloadGitIngress is the Ingress that serves the org to workload
	// clusters, and its certificate.
	WorkloadGitIngress = "gitea-workloads"
	// WorkloadGitCA is the ConfigMap, in the Workloads namespace, with the
	// CA that certificate is from.
	WorkloadGitCA = "workload-git-ca"
	// workloadUserPrefix starts the names of the workloads' Gitea users.
	workloadUserPrefix = "workload-"
	// maxGiteaName is the longest user name Gitea allows.
	maxGiteaName = 40

	nginxBackendProtocol = "nginx.ingress.kubernetes.io/backend-protocol"
	// NginxAllowFrom is the annotation with the addresses the Ingress
	// accepts, separated by commas.
	NginxAllowFrom = "nginx.ingress.kubernetes.io/whitelist-source-range"
	// ingressClass is forge-operator's default, which serves Gitea itself.
	ingressClass = "nginx"
	// forgeHTTPSPort is the port of the Forge's Service with spec.tls.
	forgeHTTPSPort = 443
	readOnly       = "read"

	descriptionKey = "description"
	instanceKey    = "instance"
	permissionKey  = "permission"
)

var ingressesGVR = schema.GroupVersionResource{Group: "networking.k8s.io", Version: "v1", Resource: "ingresses"}

// WorkloadGit is how workload clusters reach their repos.
type WorkloadGit struct {
	// Host is the hostname the workloads org is served at. It can't be
	// Gitea's own, which serves everything.
	Host string
	// AllowFrom are the addresses, as CIDRs or single IPs, that may
	// connect. Empty allows any.
	AllowFrom []string
}

// Validate returns an error unless w can be set up beside Gitea, which is
// served at giteaHost and runs in giteaNamespace.
func (w WorkloadGit) Validate(giteaHost, giteaNamespace string) error {
	if giteaNamespace == Workloads {
		return fmt.Errorf("namespace %q is for workload clusters' tokens; give Gitea another", Workloads)
	}
	if errs := validation.IsDNS1123Subdomain(w.Host); len(errs) > 0 {
		return fmt.Errorf("workload git host %q: %s", w.Host, strings.Join(errs, "; "))
	}
	if w.Host == giteaHost {
		return fmt.Errorf("workload git host %q is Gitea's own, which serves all of Gitea; "+
			"give workload clusters another name", w.Host)
	}
	for _, a := range w.AllowFrom {
		if _, err := netip.ParsePrefix(a); err == nil {
			continue
		}
		if _, err := netip.ParseAddr(a); err != nil {
			return fmt.Errorf("%q is neither an IP address nor a CIDR", a)
		}
	}
	return nil
}

// ErrAllowFromGateway is CheckWorkloadGit's error for AllowFrom with a
// Gateway.
var ErrAllowFromGateway = errors.New("--workload-allow-from needs --expose ingress: " +
	"the Gateway API has no way to limit a route to some addresses, and ingress-nginx does")

// CheckWorkloadGit returns an error unless w can be served the way k serves
// the public hosts.
func (k *K8s) CheckWorkloadGit(w WorkloadGit) error {
	if k.Gateway() != nil && len(w.AllowFrom) > 0 {
		return ErrAllowFromGateway
	}
	return nil
}

// WorkloadRepoURL is the URL of the repo of the workload cluster name, for
// clusters that reach Gitea at host.
func WorkloadRepoURL(host, name string) string {
	return "https://" + host + "/" + Workloads + "/" + name + ".git"
}

// CreateWorkloadGit makes the org workload clusters pull their repos from,
// serves it at w.Host, and lets user administer it. Argo CD's own reader can
// read every repo in it: argocd-server looks up a branch's commit before it
// asks a workload to sync. ca is what w.Host's certificate is issued from;
// it's nil in a dry run. Call it after CreateGitea, whose file it adds to.
func (k *K8s) CreateWorkloadGit(w WorkloadGit, user, readerPassword string, ca []byte) error {
	if w.Host == "" {
		return errors.New("no host for workload clusters to pull from")
	}
	if err := k.CheckWorkloadGit(w); err != nil {
		return err
	}
	org := &unstructured.Unstructured{Object: map[string]interface{}{
		APIVERSION: forgeAPIVersion,
		KIND:       "Org",
		METADATA:   map[string]interface{}{NAME: Workloads, NAMESPACE: k.namespace},
		SPEC: map[string]interface{}{
			descriptionKey: "Workload clusters, a repo each",
			"visibility":   "private",
			instanceKey:    map[string]interface{}{NAME: k.forge},
			"teams": []interface{}{
				map[string]interface{}{
					NAME:              AdminTeam,
					permissionKey:     "admin",
					"includeAllRepos": true,
					"createOrgRepo":   true,
					"members":         []interface{}{user},
				},
				map[string]interface{}{
					NAME:              ReadersTeam,
					descriptionKey:    "Read-only access for the hub's ArgoCD",
					permissionKey:     readOnly,
					"includeAllRepos": true,
					"unitsMap":        map[string]interface{}{"repo.code": readOnly},
					"members":         []interface{}{ArgoReader},
				},
			},
		},
	}}
	if err := k.createForge("orgs", org); err != nil {
		return err
	}

	const tlsSecret = WorkloadGitIngress + "-tls"
	cert := &unstructured.Unstructured{Object: map[string]interface{}{
		APIVERSION: certManagerGroup + "/v1",
		KIND:       kindCertificate,
		METADATA:   map[string]interface{}{NAME: WorkloadGitIngress, NAMESPACE: k.namespace},
		SPEC: map[string]interface{}{
			secretNameKey: tlsSecret,
			"dnsNames":    []interface{}{w.Host},
			"issuerRef":   clusterIssuerRef(CAName),
			"privateKey": map[string]interface{}{
				"algorithm": "ECDSA", "size": int64(256), "rotationPolicy": "Always",
			},
		},
	}}
	if err := k.create(certificatesGVR, cert); err != nil {
		return err
	}
	var route *unstructured.Unstructured
	var err error
	if gw := k.Gateway(); gw != nil {
		route = k.workloadGitRoute(*gw, w.Host)
		if err := k.create(httpRoutesGVR, route); err != nil {
			return err
		}
	} else if route, err = k.workloadGitIngress(w, tlsSecret); err != nil {
		return err
	}
	k.list[GITEA] = append(k.list[GITEA], org, cert, route)

	if err := k.CreateNamespace(Workloads); err != nil {
		return err
	}
	k.recordMu.Lock()
	k.namespaces[Workloads] = struct{}{}
	k.recordMu.Unlock()
	k.list[Workloads] = []*unstructured.Unstructured{{Object: map[string]interface{}{
		APIVERSION: "v1",
		KIND:       kindNamespace,
		METADATA:   map[string]interface{}{NAME: Workloads},
	}}}
	if len(ca) > 0 {
		cm := &unstructured.Unstructured{Object: map[string]interface{}{
			APIVERSION: "v1",
			KIND:       "ConfigMap",
			METADATA:   map[string]interface{}{NAME: WorkloadGitCA, NAMESPACE: Workloads},
			DATA:       map[string]interface{}{"ca.crt": string(ca)},
		}}
		if err := k.create(configMapsGVR, cm); err != nil {
			return err
		}
		k.list[Workloads] = append(k.list[Workloads], cm)
	}

	// Not limited to the pivot AppProject, as infra-repo is: an agent's
	// Applications are in projects of their own.
	creds := k.repoSecret("workload-repos", "git", "https://"+w.Host+"/"+Workloads+"/", readerPassword)
	// #nosec G101 -- a label that tells Argo CD the Secret's type, not a credential
	creds.SetLabels(map[string]string{"argocd.argoproj.io/secret-type": "repo-creds"})
	unstructured.RemoveNestedField(creds.Object, "stringData", "project")
	unstructured.RemoveNestedField(creds.Object, "stringData", NAME)
	return k.create(secretsGVR, creds)
}

// WorkloadsYAML returns the objects of the Workloads directory that
// CreateWorkloadGit made.
func (k *K8s) WorkloadsYAML() ([]byte, error) {
	if len(k.list[Workloads]) == 0 {
		return nil, errors.New("no objects to write, you may need to run CreateWorkloadGit first")
	}
	return marshalAll(k.list[Workloads])
}

// Workload is one workload cluster's access to git.
type Workload struct {
	// Name is the cluster's name, as crucible has it, and its repo's.
	Name string
	// User is the Gitea user it pulls as.
	User string
	// TokenSecret is the Secret, in the Workloads namespace, forge-operator
	// writes the user's token to.
	TokenSecret string
}

// NewWorkload returns the access of the workload cluster called name.
func NewWorkload(name string) (Workload, error) {
	if errs := validation.IsDNS1123Label(name); len(errs) > 0 {
		return Workload{}, fmt.Errorf("workload name %q: %s", name, strings.Join(errs, "; "))
	}
	if limit := maxGiteaName - len(workloadUserPrefix); len(name) > limit {
		return Workload{}, fmt.Errorf("workload name %q is longer than %d characters, "+
			"the most that fit in its Gitea user's name", name, limit)
	}
	// Its agent would be named after Argo CD's own namespace, which the
	// principal refuses.
	if name == ARGOCD {
		return Workload{}, fmt.Errorf("a workload can't be called %q: argocd-agent's principal refuses the name", name)
	}
	return Workload{Name: name, User: workloadUserPrefix + name, TokenSecret: name + "-git"}, nil
}

// YAML returns the forge-operator objects that give w its repo, and a token
// that can read it. forge is the Forge's name, giteaNamespace where it is,
// and host its public host.
func (w Workload) YAML(forge, giteaNamespace, host string) ([]byte, error) {
	user := &unstructured.Unstructured{Object: map[string]interface{}{
		APIVERSION: forgeAPIVersion,
		KIND:       kindUser,
		METADATA:   map[string]interface{}{NAME: w.User, NAMESPACE: Workloads},
		SPEC: map[string]interface{}{
			// A bot can't sign in, and sees only what it's given.
			"bot":       true,
			"email":     w.User + "@" + host,
			"fullName":  "Workload cluster " + w.Name,
			instanceKey: map[string]interface{}{NAME: forge, NAMESPACE: giteaNamespace},
			"tokens": []interface{}{map[string]interface{}{
				NAME:         "git",
				"scopes":     []interface{}{"read:repository"},
				"secretName": w.TokenSecret,
			}},
		},
	}}
	spec := protectedRepo(nil)
	spec["org"] = map[string]interface{}{NAME: Workloads, NAMESPACE: giteaNamespace}
	spec[descriptionKey] = "Workload cluster " + w.Name
	// With a first commit, so there's a main for Argo CD to sync.
	spec["auto_init"] = true
	spec["default_branch"] = "main"
	spec["collaborators"] = []interface{}{map[string]interface{}{"user": w.User, permissionKey: readOnly}}
	repo := &unstructured.Unstructured{Object: map[string]interface{}{
		APIVERSION: forgeAPIVersion,
		KIND:       "Repo",
		METADATA:   map[string]interface{}{NAME: w.Name, NAMESPACE: Workloads},
		SPEC:       spec,
	}}
	return marshalAll([]*unstructured.Unstructured{user, repo})
}

// marshalAll returns objs as a multi-document YAML file.
func marshalAll(objs []*unstructured.Unstructured) ([]byte, error) {
	var b strings.Builder
	for _, obj := range objs {
		y, err := goyaml.Marshal(obj.Object)
		if err != nil {
			return nil, errors.Wrap(err, "")
		}
		b.WriteString("---\n")
		b.Write(y)
	}
	return []byte(b.String()), nil
}

// workloadGitIngress is the Ingress of class nginx that serves the
// workloads org at w.Host, with the certificate in tlsSecret.
func (k *K8s) workloadGitIngress(w WorkloadGit, tlsSecret string) (*unstructured.Unstructured, error) {
	annotations := map[string]interface{}{nginxBackendProtocol: "HTTPS"}
	if len(w.AllowFrom) > 0 {
		annotations[NginxAllowFrom] = strings.Join(w.AllowFrom, ",")
	}
	ingress := &unstructured.Unstructured{Object: map[string]interface{}{
		APIVERSION: "networking.k8s.io/v1",
		KIND:       "Ingress",
		METADATA: map[string]interface{}{
			NAME: WorkloadGitIngress, NAMESPACE: k.namespace, ANNOTATIONS: annotations,
		},
		SPEC: map[string]interface{}{
			"ingressClassName": ingressClass,
			"rules": []interface{}{map[string]interface{}{
				"host": w.Host,
				"http": map[string]interface{}{"paths": []interface{}{map[string]interface{}{
					// The org alone: not /api, /user/login or /infra.
					PATH:       "/" + Workloads,
					"pathType": "Prefix",
					"backend": map[string]interface{}{"service": map[string]interface{}{
						NAME: k.forge, "port": map[string]interface{}{NAME: "http"},
					}},
				}}},
			}},
			"tls": []interface{}{map[string]interface{}{
				"hosts": []interface{}{w.Host}, secretNameKey: tlsSecret,
			}},
		},
	}}
	if err := k.create(ingressesGVR, ingress); err != nil {
		return nil, err
	}
	return ingress, nil
}

// workloadGitRoute is the HTTPRoute, on gw's listener for host, that
// serves the workloads org. The Gateway serves its certificate, and checks
// Gitea's with the BackendTLSPolicy forge-operator made for the Forge's
// own HTTPRoute.
func (k *K8s) workloadGitRoute(gw GatewayRef, host string) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]interface{}{
		APIVERSION: gatewayAPIVersion,
		KIND:       kindHTTPRoute,
		METADATA:   map[string]interface{}{NAME: WorkloadGitIngress, NAMESPACE: k.namespace},
		SPEC: map[string]interface{}{
			parentRefsKey: gw.parentRefs(listenerWorkloads),
			hostnamesKey:  []interface{}{host},
			rulesKey: []interface{}{map[string]interface{}{
				// The org alone: not /api, /user/login or /infra.
				"matches": []interface{}{map[string]interface{}{
					PATH: map[string]interface{}{TYPE: "PathPrefix", "value": "/" + Workloads},
				}},
				"backendRefs": []interface{}{map[string]interface{}{
					NAME: k.forge, portKey: int64(forgeHTTPSPort),
				}},
			}},
		},
	}}
}
