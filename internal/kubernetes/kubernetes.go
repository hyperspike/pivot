package kubernetes

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/pkg/errors"
	"go.uber.org/zap"
	"golang.org/x/exp/maps"
	goyaml "gopkg.in/yaml.v2"
	"k8s.io/apimachinery/pkg/util/validation"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	clientcmdapi "k8s.io/client-go/tools/clientcmd/api"
)

const (
	APIVERSION = "apiVersion"
	KIND       = "kind"
	METADATA   = "metadata"
	NAME       = "name"
	NAMESPACE  = "namespace"
	ARGOCD     = "argocd"
	INIT       = "init"
	DEFAULT    = "default"
	PATH       = "path"
	SPEC       = "spec"
	// GITEA is the name pivot v0.6.0 and earlier gave the Forge, whichever
	// forge it ran, and the name pivot run gives it with --forge gitea.
	GITEA = "gitea"
	DATA  = "data"
	TYPE  = "type"
	// ANNOTATIONS is an object's metadata.annotations, and LABELS its
	// metadata.labels.
	ANNOTATIONS = "annotations"
	LABELS      = "labels"
	// SERVER is an Argo CD destination's server, and the Argo CD chart's
	// argocd-server values.
	SERVER = "server"

	kindCRD           = "CustomResourceDefinition"
	kindClusterIssuer = "ClusterIssuer"
	kindCertificate   = "Certificate"
	// secretNameKey is a cert-manager Certificate's spec.secretName.
	secretNameKey = "secretName"
	// pathTemplate is an ApplicationSet element's path, in its template.
	pathTemplate = "{{.path}}"

	// DefaultNamespace is where pivot runs Gitea and keeps its secrets.
	DefaultNamespace = "pivot"
	// ArgoReader is the Gitea user ArgoCD pulls the infra repo as. It is
	// only a member of a read-only team.
	ArgoReader = "argocd"
	// Project is the ArgoCD AppProject pivot's Applications belong to.
	Project = "pivot"
	// CAName names the pivot CA's Certificate, Secret and ClusterIssuer.
	CAName = "pivot-ca"
	// CertManagerNamespace is where cert-manager keeps ClusterIssuer secrets.
	CertManagerNamespace = "cert-manager"
	selfSignedIssuer     = "pivot-selfsigned"
	inClusterServer      = "https://kubernetes.default.svc"
	// ChartsOwner is the Gitea org whose package registry pivot pushes the
	// components' Helm charts to. Pushing a chart changes what Argo CD
	// installs as surely as merging to infra does, so the org's package
	// write access is its admin team's, the same people who may merge;
	// Argo CD's reader only reads them.
	ChartsOwner = infraOrg
	// PostgresProvider is the forge-operator Postgres provider the Forge
	// uses: CloudNativePG.
	PostgresProvider = "cnpg"
)

var (
	secretsGVR = schema.GroupVersionResource{Version: "v1", Resource: secretsKey}
	// retry settings for waiting on cert-manager; variables so tests can
	// shorten them. retry waits retryInterval between tries, retryAttempts
	// times, after first trying more often: retryFirst, then twice as long
	// each time up to retryInterval.
	retryAttempts = 60
	retryInterval = 5 * time.Second
	retryFirst    = 250 * time.Millisecond
)

// retryWait is how long retry waits after its try'th try, from 0: from
// retryFirst, doubling, up to retryInterval.
func retryWait(try int) time.Duration {
	if try > 30 {
		return retryInterval
	}
	if d := retryFirst << try; d < retryInterval {
		return d
	}
	return retryInterval
}

type K8s struct {
	// Kubernetes client
	client dynamic.Interface
	// config is the client's; nil in a dry run.
	config *rest.Config
	// exec runs a command in a pod's container; see execInPod.
	exec execFunc
	// mapper maps kinds to API resources from discovery. It is nil in a
	// dry run.
	mapper *restMapper
	list   map[string][]*unstructured.Unstructured
	dryRun bool
	ctx    context.Context
	log    *zap.SugaredLogger
	// namespace holds Gitea, its users' secrets and its custom resources.
	namespace string
	// hagane is whether the forge is a Hagane; see UseHagane.
	hagane bool
	// forge is the name of the Forge; see ForgeName.
	forge string
	// remote is the forge's public host, --remote; see UseRemote.
	remote string
	// acme, if set, issues the public hosts' certificates; see UseACME.
	acme *ACME
	// gatewayClass, if set, is the GatewayClass of the Gateway the public
	// hosts are served through, in place of Ingresses; see UseGateway.
	gatewayClass string
	// profile sizes the Forge; see UseProfile.
	profile Profile
	// imageUpdater is whether CreateGitea gives Argo CD Image Updater its
	// bot; see UseImageUpdater.
	imageUpdater bool
	// renovate is whether CreateGitea lets Renovate's bot into the infra
	// repo; see UseRenovate.
	renovate bool
	// renovatePlatform is what Renovate calls the forge.
	renovatePlatform string
	// clusterKinds and namespaces record what pivot applies, so the
	// AppProject only allows those. recordMu guards them: pivot run
	// installs charts at once, from several goroutines.
	recordMu     sync.Mutex
	clusterKinds map[schema.GroupKind]struct{}
	namespaces   map[string]struct{}
	// runID is random for each K8s; see runAnnotation.
	runID string
}

// runAnnotation marks the objects pivot must create itself (see
// createNewForge) with the ID of the run that created them, so a retry
// that finds one can tell an earlier try of its own from a leftover.
const runAnnotation = "pivot.hyperspike.io/run"

func NewK8s(ctx context.Context, log *zap.SugaredLogger, kubeContext, namespace string, dryRun bool) (*K8s, error) {
	KubeContext = kubeContext
	if ctx == nil {
		ctx = context.TODO()
	}
	if namespace == "" {
		namespace = DefaultNamespace
	}
	log = log.Named("k8s").With("context", kubeContext)
	var id [16]byte
	if _, err := rand.Read(id[:]); err != nil {
		return nil, errors.Wrap(err, "generating a run ID")
	}
	k := &K8s{
		runID:        hex.EncodeToString(id[:]),
		ctx:          ctx,
		log:          log,
		namespace:    namespace,
		forge:        GITEA,
		clusterKinds: map[schema.GroupKind]struct{}{},
		namespaces:   map[string]struct{}{namespace: {}, ARGOCD: {}},
	}
	k.list = make(map[string][]*unstructured.Unstructured)
	if dryRun {
		k.dryRun = true
		k.log.Info("Dry run enabled")
		return k, nil
	}

	config, err := GetKubeConfig()
	if err != nil {
		k.log.Errorw("failed to get k8s config", "error", err)
		return nil, errors.Wrap(err, "")
	}
	withRateLimit(config)
	client, err := dynamic.NewForConfig(config)
	if err != nil {
		k.log.Errorw("failed to create k8s client", "error", err)
		return nil, errors.Wrap(err, "")
	}
	k.client = client
	k.config = config
	k.exec = k.execInPod
	if k.mapper, err = newRESTMapper(config); err != nil {
		k.log.Errorw("failed to create discovery client", "error", err)
		return nil, err
	}

	return k, nil
}

func (k *K8s) CreateNamespace(namespace string) error {
	ns := &unstructured.Unstructured{
		Object: map[string]interface{}{
			APIVERSION: "v1",
			KIND:       "Namespace",
			METADATA: map[string]interface{}{
				NAME: namespace,
			},
		},
	}
	return k.create(schema.GroupVersionResource{Version: "v1", Resource: "namespaces"}, ns)
}

// record notes the namespace or, for cluster-scoped objects, the kind of an
// object pivot applies, for the AppProject's allow lists.
func (k *K8s) record(obj *unstructured.Unstructured) {
	k.recordMu.Lock()
	defer k.recordMu.Unlock()
	if ns := obj.GetNamespace(); ns != "" {
		k.namespaces[ns] = struct{}{}
		return
	}
	k.clusterKinds[obj.GroupVersionKind().GroupKind()] = struct{}{}
}

// create creates obj, treating "already exists" as success. namespace is
// empty for cluster-scoped objects.
func (k *K8s) create(gvr schema.GroupVersionResource, obj *unstructured.Unstructured) error {
	return k.createObject(gvr, obj, true)
}

// errExists is the error for an object pivot must create itself but that
// already exists.
type errExists struct{ kind, namespace, name string }

func (e *errExists) Error() string {
	return fmt.Sprintf("%s %s/%s already exists, from an earlier pivot run or made by hand, "+
		"and pivot can't reuse it: it needs the commit signing and branch protection this run "+
		"sets up. pivot run doesn't reconcile an earlier run; see \"Re-running pivot\" in TUTORIAL.md",
		e.kind, e.namespace, e.name)
}

// createObject creates obj. If it already exists, it is left alone, and
// createObject returns nil if keepExisting is set. If not, it marks obj
// with this run's ID and returns errExists, unless the object that exists
// has that ID: then an earlier try made it, its response lost on the way.
func (k *K8s) createObject(gvr schema.GroupVersionResource, obj *unstructured.Unstructured, keepExisting bool) error {
	kind, name, namespace := obj.GetKind(), obj.GetName(), obj.GetNamespace()
	if k.dryRun {
		k.log.Infow("Dry run: Creating resource", NAMESPACE, namespace, KIND, kind, NAME, name)
		return nil
	}
	if !keepExisting {
		// A copy: obj is also what pivot commits, which mustn't carry
		// the ID.
		obj = obj.DeepCopy()
		annotations := obj.GetAnnotations()
		if annotations == nil {
			annotations = map[string]string{}
		}
		annotations[runAnnotation] = k.runID
		obj.SetAnnotations(annotations)
	}
	k.log.Infow("Creating resource", NAMESPACE, namespace, KIND, kind, NAME, name)
	var res dynamic.ResourceInterface = k.client.Resource(gvr)
	if namespace != "" {
		res = k.client.Resource(gvr).Namespace(namespace)
	}
	_, err := res.Create(k.ctx, marked(obj), metav1.CreateOptions{FieldManager: fieldManager})
	if apierrors.IsAlreadyExists(err) {
		if !keepExisting {
			existing, gerr := res.Get(k.ctx, name, metav1.GetOptions{})
			if gerr != nil {
				return errors.Wrapf(gerr, "%s %s/%s already exists; reading it", kind, namespace, name)
			}
			if existing.GetAnnotations()[runAnnotation] != k.runID {
				return &errExists{kind: kind, namespace: namespace, name: name}
			}
			k.log.Infow("Resource created by an earlier try", KIND, kind, NAME, name)
			return nil
		}
		k.log.Infow("Resource already exists, ignoring", KIND, kind, NAME, name)
		return nil
	}
	if err != nil {
		k.log.Errorw("failed to create resource", "error", err, NAMESPACE, namespace, KIND, kind, NAME, name)
		return errors.Wrap(err, "")
	}
	return nil
}

// createForge creates obj, a forge-operator resource, retrying while the
// operator starts: it applies its own CRDs at startup, so they don't exist
// straight after its install manifest is applied.
func (k *K8s) createForge(resource string, obj *unstructured.Unstructured) error {
	return k.createForgeObject(resource, obj, true)
}

// createNewForge is createForge for an object whose spec pivot depends on,
// such as the Forge's signing or the Repo's branch protection: one that
// already exists may lack it, so createNewForge fails with errExists.
func (k *K8s) createNewForge(resource string, obj *unstructured.Unstructured) error {
	return k.createForgeObject(resource, obj, false)
}

func (k *K8s) createForgeObject(resource string, obj *unstructured.Unstructured, keepExisting bool) error {
	gvr := schema.GroupVersionResource{Group: "hyperspike.io", Version: "v1", Resource: resource}
	return k.retry("forge-operator "+resource, func() error { return k.createObject(gvr, obj, keepExisting) })
}

// retry calls fn until it succeeds or the attempts run out. Errors that
// waiting can't fix, such as a rejected object or missing permissions, are
// returned at once. Most of what it waits for is ready within seconds, so
// it tries again sooner at first; those quicker tries are on top of
// retryAttempts, so it gives up no sooner than it did.
func (k *K8s) retry(what string, fn func() error) error {
	var err error
	for i, full := 0, 0; full < retryAttempts; i++ {
		wait := retryWait(i)
		if wait >= retryInterval {
			full++
		}
		if err = fn(); err == nil {
			return nil
		}
		if permanent(err) {
			return err
		}
		k.log.Infow("waiting", "for", what, "try", i, "error", err)
		select {
		case <-k.ctx.Done():
			return k.ctx.Err()
		case <-time.After(wait):
		}
	}
	return errors.Wrapf(err, "gave up waiting for %s", what)
}

// permanent reports whether err is an API error that retrying won't clear.
// Not found (a CRD that isn't installed yet) and server errors (a webhook
// that is still starting) are left to retry.
func permanent(err error) bool {
	var exists *errExists
	return errors.As(err, &exists) ||
		apierrors.IsInvalid(err) || apierrors.IsBadRequest(err) ||
		apierrors.IsForbidden(err) || apierrors.IsUnauthorized(err) ||
		apierrors.IsMethodNotSupported(err)
}

// DryRunKubeVersion is the Kubernetes version a dry run renders charts
// for, having no cluster to ask.
const DryRunKubeVersion = "v1.38.0"

// Server returns the API server's version, such as "v1.38.0", and the
// group versions it serves, for rendering charts.
// A dry run returns DryRunKubeVersion and no group versions.
func (k *K8s) Server() (string, []string, error) {
	if k.dryRun {
		return DryRunKubeVersion, nil, nil
	}
	return k.mapper.server()
}

// Namespace is the namespace Gitea and pivot's secrets live in.
func (k *K8s) Namespace() string {
	return k.namespace
}

// UseRemote sets the forge's public host, --remote, which Argo CD pulls the
// infra repo from; see RepoURL.
func (k *K8s) UseRemote(host string) error {
	name := host
	if h, port, err := net.SplitHostPort(host); err == nil {
		if n, err := strconv.Atoi(port); err != nil || n < 1 || n > 65535 {
			return fmt.Errorf("--remote %q: the port isn't a number from 1 to 65535", host)
		}
		name = h
	}
	if errs := validation.IsDNS1123Subdomain(name); len(errs) > 0 {
		return fmt.Errorf("--remote %q: %s", host, strings.Join(errs, "; "))
	}
	k.remote = host
	return nil
}

// RepoURL is the URL Argo CD pulls the infra repo from: the forge's public
// one, https://<--remote>/infra/infra, not its in-cluster host. Argo CD
// matches a webhook's push to Applications by the URL the forge reports,
// which is its public one, so with the in-cluster URL no push refreshed
// anything, and merges waited for Argo CD's poll (#230). Charts are still
// pulled in-cluster; see ChartURL.
func (k *K8s) RepoURL() string {
	return "https://" + k.remote + "/infra/infra"
}

// ForgeHost is the forge's in-cluster service hostname: forge-operator
// names the Service after the Forge.
func (k *K8s) ForgeHost() string {
	return k.forge + "." + k.namespace + ".svc"
}

// CAObjects returns the cert-manager objects for the pivot CA: a self-signed
// ClusterIssuer, the CA Certificate it signs, and a ClusterIssuer that issues
// from that CA.
func CAObjects() []*unstructured.Unstructured {
	return []*unstructured.Unstructured{
		{Object: map[string]interface{}{
			APIVERSION: "cert-manager.io/v1",
			KIND:       kindClusterIssuer,
			METADATA:   map[string]interface{}{NAME: selfSignedIssuer},
			SPEC:       map[string]interface{}{"selfSigned": map[string]interface{}{}},
		}},
		{Object: map[string]interface{}{
			APIVERSION: "cert-manager.io/v1",
			KIND:       kindCertificate,
			METADATA:   map[string]interface{}{NAME: CAName, NAMESPACE: CertManagerNamespace},
			SPEC: map[string]interface{}{
				"isCA":        true,
				"commonName":  CAName,
				secretNameKey: CAName,
				durationKey:   "87600h",
				"privateKey":  map[string]interface{}{"algorithm": "ECDSA", "size": int64(256)},
				"issuerRef":   clusterIssuerRef(selfSignedIssuer),
			},
		}},
		{Object: map[string]interface{}{
			APIVERSION: "cert-manager.io/v1",
			KIND:       kindClusterIssuer,
			METADATA:   map[string]interface{}{NAME: CAName},
			SPEC:       map[string]interface{}{"ca": map[string]interface{}{"secretName": CAName}},
		}},
	}
}

// clusterIssuerRef is a Certificate's spec.issuerRef for the ClusterIssuer
// name.
func clusterIssuerRef(name string) map[string]interface{} {
	return map[string]interface{}{NAME: name, KIND: kindClusterIssuer, "group": certManagerGroup}
}

// CreateCA creates the pivot CA with cert-manager, waits for it to be
// issued, and returns its PEM certificate. cert-manager must already be
// installed; its webhook may still be starting, so creates are retried. In a
// dry run it returns no certificate.
func (k *K8s) CreateCA() ([]byte, error) {
	k.list["ca"] = CAObjects()
	for _, obj := range k.list["ca"] {
		k.record(obj)
		resource := strings.ToLower(obj.GetKind()) + "s"
		gvr := schema.GroupVersionResource{Group: certManagerGroup, Version: "v1", Resource: resource}
		if err := k.retry("cert-manager webhook", func() error { return k.create(gvr, obj) }); err != nil {
			return nil, err
		}
	}
	if k.dryRun {
		return nil, nil
	}
	return k.readCA()
}

// readCA waits for the pivot CA's Secret and returns its ca.crt.
func (k *K8s) readCA() ([]byte, error) {
	var ca []byte
	err := k.retry("pivot CA certificate", func() error {
		secret, err := k.client.Resource(secretsGVR).Namespace(CertManagerNamespace).Get(k.ctx, CAName, metav1.GetOptions{})
		if apierrors.IsNotFound(err) {
			// Say why, if cert-manager knows: with OpenBao, a
			// misconfigured issuer only shows up here.
			if why := k.notIssued(CertManagerNamespace, CAName); why != "" {
				return fmt.Errorf("%w: %s", err, why)
			}
		}
		if err != nil {
			return err
		}
		ca, err = secretValue(secret, "ca.crt")
		if err == nil && len(ca) == 0 {
			err = errors.New("ca.crt is empty")
		}
		return err
	})
	return ca, err
}

// notIssued returns why cert-manager hasn't issued the Certificate
// namespace/name, from its Issuing condition, or "" if it doesn't say.
func (k *K8s) notIssued(namespace, name string) string {
	cert, err := k.client.Resource(certificatesGVR).Namespace(namespace).Get(k.ctx, name, metav1.GetOptions{})
	if err != nil {
		return ""
	}
	conditions, _, _ := unstructured.NestedSlice(cert.Object, "status", "conditions")
	for _, c := range conditions {
		c, ok := c.(map[string]interface{})
		if ok && c[TYPE] == "Issuing" && c["status"] == "False" {
			msg, _ := c["message"].(string)
			return msg
		}
	}
	return ""
}

func secretValue(secret *unstructured.Unstructured, key string) ([]byte, error) {
	v, found, err := unstructured.NestedString(secret.Object, DATA, key)
	if err != nil {
		return nil, errors.Wrap(err, "")
	}
	if !found {
		return nil, fmt.Errorf("secret %s has no key %q", secret.GetName(), key)
	}
	b, err := base64.StdEncoding.DecodeString(v)
	return b, errors.Wrap(err, "")
}

// ChartApp is a component Argo CD installs from its chart in the Forge's
// registry, with values from the infra repo.
type ChartApp struct {
	// Name is the Application's name, the Helm release's, and the infra
	// directory that holds its values.yaml.
	Name string
	// Namespace is the namespace the release is installed in.
	Namespace string
	// Chart is the chart's name: its repository in ChartsOwner's registry.
	Chart string
	// Digest is the digest of the chart's OCI manifest, which Argo CD
	// pulls it by. It's in a signed commit, so who can push to the
	// registry can't change what Argo CD installs.
	Digest string
}

// ChartURL is the in-cluster URL Argo CD pulls chart from.
func (k *K8s) ChartURL(chart string) string {
	if k.hagane {
		// The public host, as RepoURL: Hagane's in-cluster Service is
		// plain HTTP, and its registry is per repo.
		return "oci://" + k.remote + "/" + ChartsOwner + "/" + HaganeChartsRepo + "/" + chart
	}
	return "oci://" + k.ForgeHost() + "/" + ChartsOwner + "/" + chart
}

// appProject returns the pivot AppProject. It allows only what pivot
// applied, from the infra repo and charts' repositories, and only commits
// signed by one of keyIDs.
func (k *K8s) appProject(keyIDs []string, charts []ChartApp) (*unstructured.Unstructured, error) {
	integrity, err := k.sourceIntegrity(keyIDs)
	if err != nil {
		return nil, err
	}
	k.recordMu.Lock()
	namespaces := maps.Keys(k.namespaces)
	kinds := maps.Keys(k.clusterKinds)
	k.recordMu.Unlock()
	sort.Strings(namespaces)
	destinations := make([]interface{}, 0, len(namespaces))
	for _, ns := range namespaces {
		destinations = append(destinations, map[string]interface{}{SERVER: inClusterServer, NAMESPACE: ns})
	}
	sort.Slice(kinds, func(i, j int) bool { return kinds[i].String() < kinds[j].String() })
	whitelist := make([]interface{}, 0, len(kinds))
	for _, gk := range kinds {
		whitelist = append(whitelist, map[string]interface{}{"group": gk.Group, KIND: gk.Kind})
	}
	repos := []interface{}{k.RepoURL()}
	for _, c := range charts {
		repos = append(repos, k.ChartURL(c.Chart))
	}
	return &unstructured.Unstructured{Object: map[string]interface{}{
		APIVERSION: "argoproj.io/v1alpha1",
		KIND:       "AppProject",
		METADATA:   map[string]interface{}{NAME: Project, NAMESPACE: ARGOCD},
		SPEC: map[string]interface{}{
			descriptionKey:             "Pivot's GitOps components",
			"sourceRepos":              repos,
			"destinations":             destinations,
			"clusterResourceWhitelist": whitelist,
			"sourceIntegrity":          integrity,
		},
	}}, nil
}

// repoSecret returns the Secret that gives Argo CD the reader's
// credentials for the repository at url, of type kind ("git" or "oci").
func (k *K8s) repoSecret(name, kind, url, readerPassword string) *unstructured.Unstructured {
	return &unstructured.Unstructured{
		Object: map[string]interface{}{
			APIVERSION: "v1",
			KIND:       "Secret",
			METADATA: map[string]interface{}{
				NAME:      name,
				NAMESPACE: ARGOCD,
				ANNOTATIONS: map[string]interface{}{
					"managed-by": "argocd.argoproj.io",
				},
				LABELS: map[string]interface{}{
					"argocd.argoproj.io/secret-type": "repository",
				},
			},
			TYPE: "Opaque",
			"stringData": map[string]interface{}{
				NAME:       name,
				"username": ArgoReader,
				"password": readerPassword,
				"project":  Project,
				TYPE:       kind,
				"url":      url,
			},
		},
	}
}

// infraRepoSecret is the Secret that gives the pivot AppProject's
// Applications the reader's credentials for the infra repo.
const infraRepoSecret = "infra-repo"

// CreateRepoSecretFor gives the AppProject project's Applications the
// infra repo's credentials, as a copy of infraRepoSecret scoped to project:
// a repository Secret is scoped to one project, and an Application in
// another can't pull with it. One that's there already is left alone.
func (k *K8s) CreateRepoSecretFor(project string) error {
	if k.dryRun {
		return nil
	}
	src, err := k.client.Resource(secretsGVR).Namespace(ARGOCD).Get(k.ctx, infraRepoSecret, metav1.GetOptions{})
	if err != nil {
		return errors.Wrapf(err, "reading Argo CD's %s credentials", infraRepoSecret)
	}
	url, err := secretValue(src, "url")
	if err != nil {
		return err
	}
	password, err := secretValue(src, "password")
	if err != nil {
		return err
	}
	s := k.repoSecret(infraRepoSecret+"-"+project, "git", string(url), string(password))
	if err := unstructured.SetNestedField(s.Object, project, "stringData", "project"); err != nil {
		return errors.Wrap(err, "")
	}
	return k.create(secretsGVR, s)
}

// CreateArgoInit registers the infra repo and the charts' repositories with
// Argo CD using the read-only reader's credentials, and creates the pivot
// AppProject and the Applications that sync the repo: init and gitea from
// their directories, and charts from the Forge's registry. Call it after
// every ApplyRelease, CreateCA and CreateGitea, since the AppProject only
// allows what those applied. Argo CD syncs only commits signed by one of
// signingKeyIDs, which must already be in argocd-gpg-keys-cm.
func (k *K8s) CreateArgoInit(readerPassword string, signingKeyIDs []string, charts []ChartApp) error {
	if k.remote == "" {
		return errors.New("no --remote for Argo CD to pull the infra repo from; call UseRemote first")
	}
	project, err := k.appProject(signingKeyIDs, charts)
	if err != nil {
		return err
	}
	var secrets []*unstructured.Unstructured
	// On a Hagane, forge-operator writes the argocd bot's tokens as Argo
	// CD's credential templates (CreateHagane), and rewrites them as it
	// rotates them.
	if !k.hagane {
		secrets = append(secrets, k.repoSecret(infraRepoSecret, "git", k.RepoURL(), readerPassword))
		for _, c := range charts {
			secrets = append(secrets, k.repoSecret("chart-"+c.Chart, "oci", k.ChartURL(c.Chart), readerPassword))
		}
	}
	for _, s := range secrets {
		if err := k.create(secretsGVR, s); err != nil {
			return err
		}
	}

	k.list[ARGOCD] = []*unstructured.Unstructured{project}
	if err := k.create(appProjectsGVR, project); err != nil {
		return err
	}

	argo := &unstructured.Unstructured{
		Object: map[string]interface{}{
			APIVERSION: "argoproj.io/v1alpha1",
			KIND:       "Application",
			METADATA: map[string]interface{}{
				NAME:      INIT,
				NAMESPACE: ARGOCD,
				LABELS: map[string]interface{}{
					"app.kubernetes.io/managed-by": "argocd.argoproj.io",
					"app.kubernetes.io/instance":   INIT,
				},
				ANNOTATIONS: map[string]interface{}{
					"argocd.argoproj.io/manifest-generate-paths": ".", // this is the path to the kustomization.yaml
				},
			},
			SPEC: map[string]interface{}{
				"destination": map[string]interface{}{
					NAMESPACE: ARGOCD,
					SERVER:    inClusterServer,
				},
				"project": Project,
				"source": map[string]interface{}{
					PATH:             INIT,
					"repoURL":        k.RepoURL(),
					"targetRevision": "HEAD",
				},
				"syncPolicy": syncPolicy(),
			},
		},
	}
	// The init Application is created here, to start Argo CD, and not
	// committed: the init ApplicationSet generates it from then on, and
	// adopts this one. Committed too, it had two writers: Argo CD applied
	// it with its tracking annotation, and the ApplicationSet controller,
	// which sets every annotation of the Applications it owns, took that
	// off again, so init was never Synced.
	if err := k.create(applicationsGVR, argo); err != nil {
		return err
	}
	k.list[ARGOCD] = append(k.list[ARGOCD], k.dirApps(), k.chartApps(charts))
	return nil
}

// appMetadata is the metadata of the Applications an ApplicationSet makes.
func appMetadata() map[string]interface{} {
	return map[string]interface{}{
		NAME: pathTemplate,
		LABELS: map[string]interface{}{
			"app.kubernetes.io/managed-by": "argocd.argoproj.io",
			"app.kubernetes.io/instance":   pathTemplate,
		},
		ANNOTATIONS: map[string]interface{}{
			// Only commits that change the Application's directory make
			// Argo CD render it again.
			"argocd.argoproj.io/manifest-generate-paths": ".",
		},
	}
}

// applicationSet returns an ApplicationSet of the Applications elements
// name, made from spec.
func applicationSet(name string, elements []interface{}, spec map[string]interface{}) *unstructured.Unstructured {
	return &unstructured.Unstructured{
		Object: map[string]interface{}{
			APIVERSION: "argoproj.io/v1alpha1",
			KIND:       "ApplicationSet",
			METADATA: map[string]interface{}{
				NAME:      name,
				NAMESPACE: ARGOCD,
			},
			SPEC: map[string]interface{}{
				"goTemplate":        true,
				"goTemplateOptions": []interface{}{"missingkey=error"},
				// Without it, the ApplicationSet controller gives every
				// Application it makes resources-finalizer, and removing an
				// element would delete what its Application synced. pivot
				// never prunes; see docs/day-2.md.
				"syncPolicy": map[string]interface{}{"preserveResourcesOnDeletion": true},
				"generators": []interface{}{
					map[string]interface{}{"list": map[string]interface{}{"elements": elements}},
				},
				"template": map[string]interface{}{
					METADATA: appMetadata(),
					SPEC:     spec,
				},
			},
		},
	}
}

// dirApps is the init ApplicationSet: an Application for each of the
// infra directories that hold plain manifests, init/ (the AppProject and
// these ApplicationSets), the Forge's (forgejo/ or gitea/), on a hub
// workloads/, and with Gatekeeper gatekeeper-policies/.
func (k *K8s) dirApps() *unstructured.Unstructured {
	elements := []interface{}{
		map[string]interface{}{PATH: INIT},
		map[string]interface{}{PATH: k.forge},
	}
	if len(k.list[Workloads]) > 0 {
		elements = append(elements, map[string]interface{}{PATH: Workloads})
	}
	if len(k.list[GatekeeperPolicies]) > 0 {
		elements = append(elements, map[string]interface{}{PATH: GatekeeperPolicies})
	}
	return applicationSet(INIT, elements, map[string]interface{}{
		"destination": map[string]interface{}{
			NAMESPACE: ARGOCD,
			SERVER:    inClusterServer,
		},
		"project": Project,
		"source": map[string]interface{}{
			PATH:             pathTemplate,
			"repoURL":        k.RepoURL(),
			"targetRevision": "HEAD",
		},
		"syncPolicy": syncPolicy(),
	})
}

// ChartsAppSet names the ApplicationSet of the components installed from
// their charts.
const ChartsAppSet = "charts"

// chartApps is the charts ApplicationSet: an Application for each chart,
// with two sources. One is the chart, pulled from the Forge's registry by
// digest and rendered with the values in the infra repo. The other is the
// chart's directory in the infra repo, which holds that values.yaml (the
// $values ref) and a kustomization of whatever pivot adds beside the chart,
// such as its namespace and the pivot CA.
func (k *K8s) chartApps(charts []ChartApp) *unstructured.Unstructured {
	elements := make([]interface{}, 0, len(charts))
	for _, c := range charts {
		elements = append(elements, map[string]interface{}{
			PATH:       c.Name,
			NAMESPACE:  c.Namespace,
			"chartURL": k.ChartURL(c.Chart),
			"digest":   c.Digest,
		})
	}
	return applicationSet(ChartsAppSet, elements, map[string]interface{}{
		"destination": map[string]interface{}{
			NAMESPACE: "{{.namespace}}",
			SERVER:    inClusterServer,
		},
		"project": Project,
		"sources": []interface{}{
			map[string]interface{}{
				"repoURL":        "{{.chartURL}}",
				"targetRevision": "{{.digest}}",
				// A chart in an OCI artifact is always at its root.
				PATH: ".",
				"helm": map[string]interface{}{
					"releaseName": pathTemplate,
					"valueFiles":  []interface{}{"$values/{{.path}}/values.yaml"},
				},
			},
			map[string]interface{}{
				"repoURL":        k.RepoURL(),
				"targetRevision": "HEAD",
				PATH:             pathTemplate,
				"ref":            "values",
			},
		},
		"syncPolicy": syncPolicy(),
	})
}

// syncPolicy is the sync policy of every Application pivot creates:
// automated sync with self-heal, so changes made outside git are reverted,
// but without prune (#223), applied server-side. Prune stays off because
// Argo CD manages itself and Gitea: a bad commit that drops their
// manifests would delete the repo and the controller that could restore it.
// Client-side apply stores the whole object in the
// kubectl.kubernetes.io/last-applied-configuration annotation, which is
// capped at 256 KiB, so large CRDs (Argo CD's ApplicationSet, CloudNativePG's
// Cluster and Pooler) can't be synced without ServerSideApply. pivot itself
// applies everything server-side, so this also keeps one apply mode.
func syncPolicy() map[string]interface{} {
	return map[string]interface{}{
		"automated":   map[string]interface{}{"selfHeal": true},
		"syncOptions": []interface{}{"ServerSideApply=true"},
	}
}

// GetPivotPassword returns the password of the Gitea user created by
// `pivot run`, read from its "<user>-password" Secret.
func (k *K8s) GetPivotPassword(user string) (string, error) {
	secret, err := k.client.Resource(secretsGVR).Namespace(k.namespace).Get(k.ctx, user+"-password", metav1.GetOptions{})
	if err != nil {
		k.log.Errorw("failed to get secret", "error", err)
		return "", errors.Wrap(err, "")
	}
	pass, err := secretValue(secret, "password")
	if err != nil {
		k.log.Errorw("failed to read password", "error", err)
		return "", err
	}
	return string(pass), nil
}

func (k *K8s) passwordSecret(user, password string) *unstructured.Unstructured {
	return &unstructured.Unstructured{
		Object: map[string]interface{}{
			APIVERSION: "v1",
			KIND:       "Secret",
			METADATA: map[string]interface{}{
				NAME:      user + "-password",
				NAMESPACE: k.namespace,
			},
			TYPE: "Opaque",
			"stringData": map[string]interface{}{
				"password": password,
			},
		},
	}
}

func (k *K8s) giteaUser(name, email string) *unstructured.Unstructured {
	spec := map[string]interface{}{
		"email": email,
		"password": map[string]interface{}{
			NAME:         name + "-password",
			secretKeyKey: "password",
		},
		"instance": map[string]interface{}{
			NAME: k.forge,
		},
	}
	return &unstructured.Unstructured{
		Object: map[string]interface{}{
			APIVERSION: forgeAPIVersion,
			KIND:       kindUser,
			METADATA: map[string]interface{}{
				NAME:      name,
				NAMESPACE: k.namespace,
			},
			SPEC: spec,
		},
	}
}

// UseProfile sizes the Forge CreateGitea creates for p: its Postgres's
// instances, and with ProfileHA a Valkey whatever CreateGitea is asked.
func (k *K8s) UseProfile(p Profile) {
	k.profile = p
}

// CreateGitea creates the forge, Forgejo or Gitea, with a certificate from
// the pivot CA, the admin user, the read-only ArgoCD reader user, and the
// infra org and repo. Their password Secrets are created directly and are
// not written to the repo. The Forge is named ForgeName(), which pivot run
// sets to forge.Name() with UseForge, and has ForgeLabel, which pivot's other
// commands find it by.
func (k *K8s) CreateGitea(forge Forge, user, password, readerPassword, domain string, valkey bool) error {
	if user == ArgoReader {
		return fmt.Errorf("user %q is reserved for ArgoCD", ArgoReader)
	}
	postgres := map[string]interface{}{"provider": PostgresProvider}
	if n := k.profile.postgresInstances(); n > 0 {
		postgres["instances"] = n
	}
	gitea := &unstructured.Unstructured{
		Object: map[string]interface{}{
			APIVERSION: forgeAPIVersion,
			KIND:       "Forge",
			METADATA: map[string]interface{}{
				NAME:      k.forge,
				NAMESPACE: k.namespace,
				LABELS:    map[string]interface{}{ForgeLabel: forgeLabelValue},
			},
			SPEC: map[string]interface{}{
				"tls":    true,
				"valkey": k.profile.ForgeValkey(valkey),
				// CloudNativePG, which pivot installs, runs the
				// database rather than Zalando's postgres-operator.
				"postgres":       postgres,
				"certIssuer":     CAName,
				"certIssuerType": kindClusterIssuer,
				// Gitea verifies argocd-server's certificate, from the
				// same CA, when it sends the infra repo's webhook.
				"trustCertIssuer": true,
				"ingress": map[string]interface{}{
					hostKey: domain,
					// ingress-nginx refuses a request body over
					// 1 MB by default, which an image layer pushed
					// to the registry, or a large git push, is.
					// The forge limits packages' sizes itself.
					"annotations": map[string]interface{}{
						IngressBodySizeAnnotation: "0",
					},
					// The Ingress's own certificate, from the pivot CA,
					// or with ACME (UseACME) from ACMEIssuer.
					// forge-operator issues none without this, and the
					// ingress controller then serves its default one,
					// which Argo CD refuses at domain: as the OIDC
					// issuer, and as the registry's token endpoint.
					"certificate": map[string]interface{}{
						"issuer":     k.publicIssuer(),
						"issuerKind": kindClusterIssuer,
					},
				},
				// The forge signs the commits it makes, merges above
				// all, with a key the operator generates. Argo CD
				// trusts it once pivot has fetched it.
				"signing": map[string]interface{}{"format": "openpgp"},
				"config": []interface{}{
					map[string]interface{}{
						"section": "repository.signing",
						// Gitea's default signs a merge only if its
						// base commit is signed by a key Gitea
						// trusts, which pivot's bootstrap key isn't.
						"settings": map[string]interface{}{
							"MERGES":       "always",
							"CRUD_ACTIONS": "always",
						},
					},
				},
				"webhookHosts": WebhookHosts(),
			},
		},
	}
	if gw := k.Gateway(); gw != nil {
		// The forge's HTTPRoute, on the Gateway's listener for domain,
		// which serves the same certificate the Ingress would have.
		spec := gitea.Object[SPEC].(map[string]interface{})
		ingress := spec["ingress"].(map[string]interface{})
		delete(spec, "ingress")
		spec["gateway"] = map[string]interface{}{
			parentRefsKey: []interface{}{map[string]interface{}{NAME: gw.Name, sectionNameKey: listenerForge}},
			"host":        domain,
			"certificate": ingress["certificate"],
		}
	}
	if k.renovate {
		gitea.Object[SPEC].(map[string]interface{})["webhookHosts"] = append(WebhookHosts(), renovateServiceHost())
	}
	if img := forge.image(); img != "" {
		gitea.Object[SPEC].(map[string]interface{})["image"] = img
	}
	k.list[GITEA] = []*unstructured.Unstructured{gitea}
	if err := k.createNewForge("forges", gitea); err != nil {
		return err
	}

	for _, s := range []*unstructured.Unstructured{
		k.passwordSecret(user, password),
		k.passwordSecret(ArgoReader, readerPassword),
	} {
		if err := k.create(secretsGVR, s); err != nil {
			return err
		}
	}

	for _, u := range []*unstructured.Unstructured{
		k.giteaUser(user, fmt.Sprintf("%s@%s", user, domain)),
		k.giteaUser(ArgoReader, fmt.Sprintf("%s@%s", ArgoReader, domain)),
	} {
		k.list[GITEA] = append(k.list[GITEA], u)
		if err := k.createForge("users", u); err != nil {
			return err
		}
	}

	org := &unstructured.Unstructured{
		Object: map[string]interface{}{
			APIVERSION: forgeAPIVersion,
			KIND:       "Org",
			METADATA: map[string]interface{}{
				NAME:      infraOrg,
				NAMESPACE: k.namespace,
			},
			SPEC: map[string]interface{}{
				descriptionKey: "Infrastructure team",
				// Private: Gitea's packages are as visible as their owner,
				// and the charts pivot pushes here are only for the org's
				// teams.
				"visibility": "private",
				"instance": map[string]interface{}{
					NAME: k.forge,
				},
				"teams": []map[string]interface{}{
					{
						NAME:              AdminTeam,
						"permission":      "admin",
						"includeAllRepos": true,
						"createOrgRepo":   true,
						"members":         []string{user},
					},
					{
						NAME:              ReadersTeam,
						descriptionKey:    "Read-only access for ArgoCD",
						"permission":      "read",
						"includeAllRepos": true,
						// repo.packages: the charts pivot
						// pushes to the org's registry (see
						// ChartsOwner), which Argo CD pulls.
						"unitsMap": map[string]interface{}{
							"repo.code":     "read",
							"repo.packages": "read",
						},
						"members": []string{ArgoReader},
					},
				},
			},
		},
	}
	if k.imageUpdater {
		spec := org.Object[SPEC].(map[string]interface{})
		spec["teams"] = append(spec["teams"].([]map[string]interface{}), imageUpdaterTeam())
		bot := k.imageUpdaterUser(forge)
		k.list[GITEA] = append(k.list[GITEA], bot)
		if err := k.createForge("users", bot); err != nil {
			return err
		}
	}
	k.list[GITEA] = append(k.list[GITEA], org)
	if err := k.createForge("orgs", org); err != nil {
		return err
	}

	// pivot pushes to main while it bootstraps, so the live Repo lets
	// user push. The committed one doesn't: once Argo CD syncs its directory,
	// which it does only after pivot's last push, main changes only
	// through pull requests.
	k.list[GITEA] = append(k.list[GITEA], k.infraRepo(nil))
	return k.createNewForge("repoes", k.infraRepo([]string{user}))
}

// infraRepo returns the infra Repo, a protectedRepo.
func (k *K8s) infraRepo(pushers []string) *unstructured.Unstructured {
	spec := protectedRepo(pushers)
	spec["org"] = map[string]interface{}{NAME: infraOrg}
	if k.imageUpdater {
		allowImageUpdater(spec)
	}
	if k.renovate {
		allowRenovate(spec)
	}
	// Tells Argo CD about each push, so it needn't wait for its next poll
	// (#230).
	webhooks := []interface{}{argoWebhook()}
	if k.renovate {
		webhooks = append(webhooks, k.renovateWebhook())
	}
	spec["webhooks"] = webhooks
	return &unstructured.Unstructured{
		Object: map[string]interface{}{
			APIVERSION: forgeAPIVersion,
			KIND:       "Repo",
			METADATA: map[string]interface{}{
				NAME:      "infra",
				NAMESPACE: k.namespace,
			},
			SPEC: spec,
		},
	}
}

// protectedRepo returns the spec of a private Repo an Argo CD syncs, whose
// main branch only pushers may push to. Argo CD syncs only a signed commit at
// the head of main, so changes go through pull requests, merged with a merge
// commit or a squash: the forge makes and signs those. A rebase or a
// fast-forward would leave the pull request's own, unsigned, commit at the
// head.
func protectedRepo(pushers []string) map[string]interface{} {
	// No requiredApprovals: Gitea doesn't count an author's own approval,
	// so on a forge with one admin nothing could merge. Anyone who may
	// merge can therefore change the cluster; see README's Security model.
	protection := map[string]interface{}{
		"rule":                   "main",
		"enablePush":             len(pushers) > 0,
		"blockOnRejectedReviews": true,
	}
	// forge-operator turns on Gitea's push allowlist (enable_push_whitelist)
	// whenever enablePush is set and the allowlist names anyone, so only
	// pushers may push, not everyone with write access.
	if len(pushers) > 0 {
		users := make([]interface{}, 0, len(pushers))
		for _, u := range pushers {
			users = append(users, u)
		}
		protection["pushAllowlistUsers"] = users
	}
	return map[string]interface{}{
		privateKey: true,
		"settings": map[string]interface{}{
			"hasPullRequests":           true,
			"allowMergeCommits":         true,
			"allowSquashMerge":          true,
			"allowRebase":               false,
			"allowRebaseExplicit":       false,
			"allowFastForwardOnlyMerge": false,
			"defaultMergeStyle":         "merge",
		},
		"branchProtections": []interface{}{protection},
	}
}

func (k *K8s) WriteGiteaToFile(path string) error {
	if len(k.list[GITEA]) == 0 {
		k.log.Error("no objects to write, you may need to run CreateGitea first")
		return errors.New("no objects to write, you may need to run CreateGitea first")
	}
	return k.writeToFile(GITEA, path)
}

// WriteCAToFile writes the pivot CA's cert-manager objects; run CreateCA
// first.
func (k *K8s) WriteCAToFile(path string) error {
	if len(k.list["ca"]) == 0 {
		return errors.New("no objects to write, you may need to run CreateCA first")
	}
	return k.writeToFile("ca", path)
}

func (k *K8s) WriteArgoToFile(path string) error {
	if len(k.list[ARGOCD]) == 0 {
		k.log.Error("no objects to write, you may need to run CreateArgoInit first")
		return errors.New("no objects to write, you may need to run CreateArgoInit first")
	}
	return k.writeToFile(ARGOCD, path)
}

func (k *K8s) writeToFile(list, path string) error {
	if strings.Count(path, "/") > 1 {
		if err := os.MkdirAll(filepath.Dir(path), 0750); err != nil {
			k.log.Errorw("failed to create directory", "error", err)
			return errors.Wrap(err, "")
		}
	}
	f, err := os.OpenFile(filepath.Clean(path), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0600)
	if err != nil {
		k.log.Errorw("failed to create file", "error", err)
		return errors.Wrap(err, "")
	}
	defer func() {
		err := f.Close()
		if err != nil {
			k.log.Errorw("failed to close file", "error", err)
		}
	}()
	if len(k.list[list]) == 0 {
		k.log.Error("no objects to write, you may need to run CreateGitea first")
		return errors.New("no objects to write, you may need to run CreateGitea first")
	}
	for _, obj := range k.list[list] {
		y, err := goyaml.Marshal(obj.Object)
		if err != nil {
			k.log.Errorw("failed to marshal object", "error", err)
			return errors.Wrap(err, "")
		}
		if _, err = f.Write([]byte("---\n")); err != nil {
			k.log.Errorw("failed to write to file", "error", err)
			return errors.Wrap(err, "")
		}
		if _, err = f.Write(y); err != nil {
			k.log.Errorw("failed to write to file", "error", err)
			return errors.Wrap(err, "")
		}
	}
	return nil
}

var KubeContext string = ""

func includes(list []string, item string) bool {
	for _, i := range list {
		if i == item {
			return true
		}
	}
	return false
}

func fetchKubeConfig() (*clientcmdapi.Config, error) {
	kubeconfig := os.Getenv("KUBECONFIG")
	if kubeconfig == "" {
		kubeconfig = filepath.Join(os.Getenv("HOME"), ".kube", "config")
	}
	cfg, err := clientcmd.LoadFromFile(kubeconfig)
	if err != nil {
		return nil, fmt.Errorf("failed to load kubeconfig: %w", err)
	}
	if KubeContext != "" {
		if includes(maps.Keys(cfg.Contexts), KubeContext) {
			cfg.CurrentContext = KubeContext
		} else {
			return nil, fmt.Errorf("context %s not found in kubeconfig", KubeContext)
		}
	}
	return cfg, nil
}

// ContextName is the name of the kubeconfig context pivot uses: KubeContext,
// or the current context.
func ContextName() (string, error) {
	cfg, err := fetchKubeConfig()
	if err != nil {
		return "", err
	}
	return cfg.CurrentContext, nil
}

// clientQPS and clientBurst limit pivot's requests to the API server, as
// kubectl's do: client-go's own default, 5 a second, would make the charts
// pivot run installs at once wait their turn.
const (
	clientQPS   = 50
	clientBurst = 100
)

// withRateLimit sets config's rate limit to clientQPS and clientBurst, if
// the kubeconfig set none.
func withRateLimit(config *rest.Config) {
	if config.QPS == 0 && config.RateLimiter == nil {
		config.QPS = clientQPS
	}
	if config.Burst == 0 && config.RateLimiter == nil {
		config.Burst = clientBurst
	}
}

func GetKubeConfig() (*rest.Config, error) {
	return clientcmd.BuildConfigFromKubeconfigGetter("", fetchKubeConfig)
}
