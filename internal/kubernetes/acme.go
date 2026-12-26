package kubernetes

import (
	"bufio"
	"bytes"
	"crypto/x509"
	"embed"
	"encoding/pem"
	"fmt"
	"sort"
	"strings"

	"github.com/pkg/errors"
	goyaml "gopkg.in/yaml.v2"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/validation"
)

// Publicly trusted certificates (#236). With ACME, the forge's Ingress at
// --remote and argocd-server's at --argocd-host get their certificates from
// an ACME server, Let's Encrypt by default, through the ACMEIssuer
// ClusterIssuer. Everything inside the cluster keeps the pivot CA: the
// forge's own certificate, which Argo CD pulls the infra repo and the charts
// with, and argocd-server's, which the forge's webhook checks.
//
// Argo CD checks a host's certificate against only the CAs it's given for
// that host, so with ACME it's given the ACME server's roots for --remote
// (where it signs people in and gets registry tokens), and the pivot CA and
// those roots for the forge's in-cluster host, whose registry sends it to
// --remote for a token.
const (
	// ACMEIssuer is the ClusterIssuer the public hosts' certificates are
	// issued from with ACME.
	ACMEIssuer = "pivot-acme"
	// acmeAccountKey is the Secret, in cert-manager's namespace, that
	// cert-manager keeps the ACME account's private key in.
	acmeAccountKey = "pivot-acme-account"
	// DNSCredentials is the Secret that holds the DNS provider's
	// credentials, in cert-manager's namespace for DNS-01 and in
	// external-dns's for external-dns. It's never committed.
	DNSCredentials = "pivot-dns" // #nosec G101 -- a Secret name, not a credential
	// argoIngressTLS is the Secret argocd-server's Ingress serves with
	// ACME: argocd-server itself keeps argocd-server-tls, from the pivot
	// CA, for the webhook.
	argoIngressTLS = "argocd-server-ingress-tls"

	// LetsEncrypt and LetsEncryptStaging are Let's Encrypt's ACME
	// directories. Staging's certificates aren't trusted by browsers, and
	// its rate limits are much higher, so it's the one to try pivot with.
	LetsEncrypt        = "https://acme-v02.api.letsencrypt.org/directory"
	LetsEncryptStaging = "https://acme-staging-v02.api.letsencrypt.org/directory"
)

// acmeObjects keys the ClusterIssuer in K8s.list.
const acmeObjects = "acme"

// Keys and values of the objects acme.go makes.
const (
	kindSecret    = "Secret"
	secretOpaque  = "Opaque"
	stringDataKey = "stringData"
	issuerRefKey  = "issuerRef"
)

// roots holds the roots Let's Encrypt's certificates chain to: ISRG Root X1
// and X2, and staging's (STAGING) Pretend Pear X1 and Bogus Broccoli X2,
// from https://letsencrypt.org/certificates/. See roots/README.md.
//
//go:embed roots/*.pem
var roots embed.FS

// KnownRoots returns the roots the certificates of server, an ACME
// directory, chain to, if pivot ships them: Let's Encrypt's, for its
// production and staging directories. For any other server, ok is false and
// the roots must be given.
func KnownRoots(server string) (pem []byte, ok bool) {
	file := map[string]string{
		LetsEncrypt:        "roots/letsencrypt.pem",
		LetsEncryptStaging: "roots/letsencrypt-staging.pem",
	}[server]
	if file == "" {
		return nil, false
	}
	b, err := roots.ReadFile(file)
	if err != nil {
		panic(err) // embedded: only a broken build gets here
	}
	return b, true
}

// Solver is how the ACME server checks that pivot's certificates are for
// hosts it controls.
type Solver string

const (
	// HTTP01 serves the challenge through the Gateway, or the nginx
	// Ingress, so the hosts must be reachable from the ACME server on port 80.
	HTTP01 Solver = "http01"
	// DNS01 publishes the challenge as a TXT record with the DNS
	// provider, so the hosts needn't be reachable at all.
	DNS01 Solver = "dns01"
)

// ParseSolver reads --acme-solver.
func ParseSolver(s string) (Solver, error) {
	switch Solver(s) {
	case HTTP01, DNS01:
		return Solver(s), nil
	}
	return "", fmt.Errorf("unknown ACME solver %q: want %s or %s", s, HTTP01, DNS01)
}

// DNSProvider is a DNS provider both cert-manager's DNS-01 solver and
// external-dns support.
type DNSProvider string

const (
	Cloudflare   DNSProvider = "cloudflare"
	DigitalOcean DNSProvider = "digitalocean"
	Route53      DNSProvider = "route53"
)

// DNSProviders are the DNS providers pivot supports, in the order it
// lists them.
var DNSProviders = []DNSProvider{Cloudflare, DigitalOcean, Route53}

// ParseDNSProvider reads --dns-provider.
func ParseDNSProvider(s string) (DNSProvider, error) {
	for _, p := range DNSProviders {
		if string(p) == s {
			return p, nil
		}
	}
	names := make([]string, len(DNSProviders))
	for i, p := range DNSProviders {
		names[i] = string(p)
	}
	return "", fmt.Errorf("unknown DNS provider %q: want one of %s", s, strings.Join(names, ", "))
}

// The keys of DNS credentials, the environment variables each provider's
// tools read them from. The Secret uses the same keys, so external-dns
// takes them as they are.
const (
	cfAPIToken         = "CF_API_TOKEN" // #nosec G101 -- a key name, not a credential
	doToken            = "DO_TOKEN"     // #nosec G101 -- a key name, not a credential
	awsAccessKeyID     = "AWS_ACCESS_KEY_ID"
	awsSecretAccessKey = "AWS_SECRET_ACCESS_KEY" // #nosec G101 -- a key name, not a credential
	awsRegion          = "AWS_REGION"
)

// credentialKeys are the keys p's credentials must have, and the others
// they may.
func (p DNSProvider) credentialKeys() (required, optional []string) {
	switch p {
	case Cloudflare:
		return []string{cfAPIToken}, nil
	case DigitalOcean:
		return []string{doToken}, nil
	case Route53:
		// None, to use the IAM role of the node or of the pods'
		// ServiceAccounts.
		return nil, []string{awsAccessKeyID, awsSecretAccessKey, awsRegion}
	}
	return nil, nil
}

// NeedsCredentials reports whether p can't work without credentials.
func (p DNSProvider) NeedsCredentials() bool {
	required, _ := p.credentialKeys()
	return len(required) > 0
}

// ParseDNSCredentials reads p's credentials from raw, a file of KEY=value
// lines; blank lines and lines starting with # are skipped. Each key must be
// one p reads, and every key p needs must be there.
func ParseDNSCredentials(p DNSProvider, raw []byte) (map[string]string, error) {
	required, optional := p.credentialKeys()
	creds, err := parseKeyValues(string(p), raw, required, optional)
	if err != nil {
		return nil, err
	}
	if p == Route53 {
		_, id := creds[awsAccessKeyID]
		_, secret := creds[awsSecretAccessKey]
		if id != secret {
			return nil, fmt.Errorf("%s needs both %s and %s, or neither to use an IAM role",
				p, awsAccessKeyID, awsSecretAccessKey)
		}
	}
	return creds, nil
}

// parseKeyValues reads raw, a file of KEY=value lines, for what, which
// reads the keys required and optional; blank lines and lines starting
// with # are skipped. Each key must be one of those, and set once, to a
// value that isn't empty, and every required key must be there. A line's
// text is never in an error: it may be a secret.
func parseKeyValues(what string, raw []byte, required, optional []string) (map[string]string, error) {
	allowed := map[string]bool{}
	for _, k := range append(append([]string{}, required...), optional...) {
		allowed[k] = true
	}
	creds := map[string]string{}
	scanner := bufio.NewScanner(bytes.NewReader(raw))
	for n := 1; scanner.Scan(); n++ {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		key, value, ok := strings.Cut(line, "=")
		key, value = strings.TrimSpace(key), strings.TrimSpace(value)
		if !ok || key == "" {
			return nil, fmt.Errorf("line %d isn't KEY=value", n)
		}
		if !allowed[key] {
			return nil, fmt.Errorf("line %d: %s doesn't use %s; it reads %s",
				n, what, key, strings.Join(sortedKeys(allowed), ", "))
		}
		if value == "" {
			return nil, fmt.Errorf("line %d: %s is empty", n, key)
		}
		if _, dup := creds[key]; dup {
			return nil, fmt.Errorf("line %d: %s is set twice", n, key)
		}
		creds[key] = value
	}
	if err := scanner.Err(); err != nil {
		return nil, errors.Wrap(err, "reading credentials")
	}
	for _, k := range required {
		if _, ok := creds[k]; !ok {
			return nil, fmt.Errorf("%s needs %s", what, k)
		}
	}
	return creds, nil
}

func sortedKeys(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// DNS is the DNS provider pivot's DNS-01 solver and external-dns use.
type DNS struct {
	Provider DNSProvider
	// Zone is the DNS zone the hosts are in, such as example.com. The
	// solver only answers for it, and external-dns only changes it. Empty
	// means any zone the credentials reach.
	Zone string
	// Credentials are the provider's, by key. They're put in the
	// DNSCredentials Secret, and never committed.
	Credentials map[string]string
}

// Validate checks d's zone, and that its provider has the credentials it
// needs.
func (d *DNS) Validate() error {
	if d.Zone != "" {
		if errs := validation.IsDNS1123Subdomain(d.Zone); len(errs) > 0 {
			return fmt.Errorf("--dns-zone %q: %s", d.Zone, strings.Join(errs, "; "))
		}
	}
	if d.Provider.NeedsCredentials() && len(d.Credentials) == 0 {
		return fmt.Errorf("%s needs credentials: give --dns-credentials-file", d.Provider)
	}
	return nil
}

// InZone reports whether host is in d's zone, or d has none.
func (d *DNS) InZone(host string) bool {
	return d.Zone == "" || host == d.Zone || strings.HasSuffix(host, "."+d.Zone)
}

// ACME is how pivot gets publicly trusted certificates for --remote and
// --argocd-host.
type ACME struct {
	// Email is the ACME account's contact address.
	Email string
	// Server is the ACME directory URL.
	Server string
	// Solver is how the ACME server checks the hosts are pivot's.
	Solver Solver
	// DNS is the provider DNS-01 uses. It's needed with DNS01.
	DNS *DNS
	// Roots are the PEM roots the server's certificates chain to, which
	// Argo CD checks the public hosts' certificates against.
	Roots []byte
}

// Validate checks a is complete, and that its roots are certificates.
func (a *ACME) Validate() error {
	if !strings.Contains(a.Email, "@") {
		return fmt.Errorf("--acme-email %q isn't an email address", a.Email)
	}
	if !strings.HasPrefix(a.Server, "https://") {
		return fmt.Errorf("--acme-server %q isn't an https URL", a.Server)
	}
	if a.Solver == DNS01 {
		if a.DNS == nil {
			return fmt.Errorf("--acme-solver %s needs --dns-provider", DNS01)
		}
		if err := a.DNS.Validate(); err != nil {
			return err
		}
	}
	if len(a.Roots) == 0 {
		return fmt.Errorf("pivot doesn't know the roots of %s: give them with --acme-ca-file", a.Server)
	}
	return checkRoots(a.Roots)
}

// checkRoots checks b is one or more PEM certificates and nothing else.
func checkRoots(b []byte) error {
	rest, n := b, 0
	for {
		var block *pem.Block
		block, rest = pem.Decode(rest)
		if block == nil {
			break
		}
		if block.Type != "CERTIFICATE" {
			return fmt.Errorf("the ACME roots hold a %s, not only certificates", block.Type)
		}
		if _, err := x509.ParseCertificate(block.Bytes); err != nil {
			return errors.Wrap(err, "the ACME roots")
		}
		n++
	}
	if n == 0 || len(bytes.TrimSpace(rest)) > 0 {
		return errors.New("the ACME roots aren't PEM certificates")
	}
	return nil
}

// UseACME has the public hosts' certificates issued with a, or from the
// pivot CA if a is nil. Call it before CreateArgoWebhook and CreateGitea.
func (k *K8s) UseACME(a *ACME) error {
	if a != nil {
		if err := a.Validate(); err != nil {
			return err
		}
	}
	k.acme = a
	return nil
}

// publicIssuer is the ClusterIssuer the public hosts' certificates are
// issued from.
func (k *K8s) publicIssuer() string {
	if k.acme != nil {
		return ACMEIssuer
	}
	return CAName
}

// ACMEIssuerObject is the ClusterIssuer that issues certificates with a.
// With HTTP-01, gw is the Gateway its challenges are served through, or nil
// for an Ingress.
func ACMEIssuerObject(a *ACME, gw *GatewayRef) *unstructured.Unstructured {
	var solver map[string]interface{}
	switch a.Solver {
	case DNS01:
		solver = map[string]interface{}{"dns01": dns01(a.DNS)}
		if a.DNS.Zone != "" {
			solver["selector"] = map[string]interface{}{"dnsZones": []interface{}{a.DNS.Zone}}
		}
	case HTTP01:
		if gw == nil {
			break
		}
		// cert-manager adds an HTTPRoute for each challenge, beside its
		// certificate, on the Gateway's listener on port 80.
		solver = map[string]interface{}{"http01": map[string]interface{}{
			"gatewayHTTPRoute": map[string]interface{}{parentRefsKey: gw.parentRefs(listenerHTTP)},
		}}
	}
	if solver == nil {
		// cert-manager adds a path to an Ingress of the class nginx for
		// each challenge, which ingress-nginx serves on port 80.
		solver = map[string]interface{}{"http01": map[string]interface{}{
			"ingress": map[string]interface{}{"ingressClassName": ingressClass},
		}}
	}
	return &unstructured.Unstructured{Object: map[string]interface{}{
		APIVERSION: certManagerGroup + "/v1",
		KIND:       kindClusterIssuer,
		METADATA:   map[string]interface{}{NAME: ACMEIssuer},
		SPEC: map[string]interface{}{"acme": map[string]interface{}{
			"email":               a.Email,
			"server":              a.Server,
			"privateKeySecretRef": map[string]interface{}{NAME: acmeAccountKey},
			"solvers":             []interface{}{solver},
		}},
	}}
}

// dns01 is the DNS-01 solver for d's provider, with its credentials from
// the DNSCredentials Secret.
func dns01(d *DNS) map[string]interface{} {
	ref := func(key string) map[string]interface{} {
		return map[string]interface{}{NAME: DNSCredentials, secretKeyKey: key}
	}
	switch d.Provider {
	case Cloudflare:
		return map[string]interface{}{"cloudflare": map[string]interface{}{"apiTokenSecretRef": ref(cfAPIToken)}}
	case DigitalOcean:
		return map[string]interface{}{"digitalocean": map[string]interface{}{"tokenSecretRef": ref(doToken)}}
	}
	r53 := map[string]interface{}{}
	if region := d.Credentials[awsRegion]; region != "" {
		r53["region"] = region
	}
	if d.Credentials[awsAccessKeyID] != "" {
		r53["accessKeyIDSecretRef"] = ref(awsAccessKeyID)
		r53["secretAccessKeySecretRef"] = ref(awsSecretAccessKey)
	}
	return map[string]interface{}{"route53": r53}
}

// CreateACMEIssuer creates the ACMEIssuer ClusterIssuer and, for DNS-01,
// the DNSCredentials Secret it reads in cert-manager's namespace. The
// Secret isn't committed. cert-manager must be installed; its webhook may
// still be starting, so the create is retried.
func (k *K8s) CreateACMEIssuer() error {
	if k.acme == nil {
		return errors.New("no ACME settings: call UseACME first")
	}
	if k.acme.Solver == DNS01 {
		if err := k.CreateDNSCredentials(CertManagerNamespace, k.acme.DNS); err != nil {
			return err
		}
	}
	issuer := ACMEIssuerObject(k.acme, k.Gateway())
	k.list[acmeObjects] = []*unstructured.Unstructured{issuer}
	k.record(issuer)
	gvr := schema.GroupVersionResource{Group: certManagerGroup, Version: "v1", Resource: "clusterissuers"}
	return k.retry("cert-manager webhook", func() error { return k.create(gvr, issuer) })
}

// ACMEIssuerYAML returns the ClusterIssuer CreateACMEIssuer created, for
// the infra repo.
func (k *K8s) ACMEIssuerYAML() ([]byte, error) {
	if len(k.list[acmeObjects]) == 0 {
		return nil, errors.New("no objects to write, you may need to run CreateACMEIssuer first")
	}
	y, err := goyaml.Marshal(k.list[acmeObjects][0].Object)
	return append([]byte("---\n"), y...), errors.Wrap(err, "")
}

// CreateDNSCredentials creates the DNSCredentials Secret, with d's
// credentials, in namespace. It does nothing if d has none, as for
// Route53 with an IAM role. The Secret isn't committed.
func (k *K8s) CreateDNSCredentials(namespace string, d *DNS) error {
	if len(d.Credentials) == 0 {
		return nil
	}
	data := map[string]interface{}{}
	for key, v := range d.Credentials {
		data[key] = v
	}
	s := &unstructured.Unstructured{Object: map[string]interface{}{
		APIVERSION:    "v1",
		KIND:          kindSecret,
		METADATA:      map[string]interface{}{NAME: DNSCredentials, NAMESPACE: namespace},
		TYPE:          secretOpaque,
		stringDataKey: data,
	}}
	return k.create(secretsGVR, s)
}

// ExternalDNSSettings are the values pivot generates for external-dns:
// d's provider, with its credentials from the DNSCredentials Secret, its
// zone, and owner, which marks the records it makes as this cluster's, so
// that it leaves other clusters' records in the zone alone. It watches the
// Gateway's HTTPRoutes with gateway, and otherwise the Ingresses: the
// forge's at --remote and argocd-server's at --argocd-host, and any an app
// adds later.
func ExternalDNSSettings(d *DNS, owner string, gateway bool) map[string]interface{} {
	name := string(d.Provider)
	if d.Provider == Route53 {
		name = "aws"
	}
	keys := make([]string, 0, len(d.Credentials))
	for key := range d.Credentials {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	env := make([]interface{}, 0, len(keys))
	for _, key := range keys {
		env = append(env, map[string]interface{}{
			NAME: key,
			"valueFrom": map[string]interface{}{"secretKeyRef": map[string]interface{}{
				NAME: DNSCredentials, "key": key,
			}},
		})
	}
	sources := []interface{}{"ingress"}
	if gateway {
		sources = []interface{}{"gateway-httproute"}
	}
	settings := map[string]interface{}{
		"provider":   map[string]interface{}{NAME: name},
		"txtOwnerId": owner,
		"sources":    sources,
	}
	if len(env) > 0 {
		settings["env"] = env
	}
	if d.Zone != "" {
		settings["domainFilters"] = []interface{}{d.Zone}
	}
	return settings
}

// argoIngressCertificate is the certificate, from issuer, argocd-server's
// Ingress or the Gateway serves at argoHost.
func argoIngressCertificate(argoHost, issuer string) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]interface{}{
		APIVERSION: certManagerGroup + "/v1",
		KIND:       kindCertificate,
		METADATA:   map[string]interface{}{NAME: argoIngressTLS, NAMESPACE: ARGOCD},
		SPEC: map[string]interface{}{
			secretNameKey: argoIngressTLS,
			issuerRefKey:  clusterIssuerRef(issuer),
			"dnsNames":    []interface{}{argoHost},
		},
	}}
}
