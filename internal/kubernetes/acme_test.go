package kubernetes

import (
	"crypto/x509"
	"encoding/pem"
	"reflect"
	"strings"
	"testing"

	goyaml "gopkg.in/yaml.v2"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

const (
	testZone     = "example.com"
	testArgoHost = "argocd." + testZone
)

// The roots pivot ships are the ones Let's Encrypt publishes, by their
// SHA-256 fingerprints at https://letsencrypt.org/certificates/.
func TestKnownRoots(t *testing.T) {
	want := map[string][]string{
		LetsEncrypt: {
			"ISRG Root X1", "ISRG Root X2",
		},
		LetsEncryptStaging: {
			"(STAGING) Pretend Pear X1", "(STAGING) Bogus Broccoli X2",
		},
	}
	for server, names := range want {
		b, ok := KnownRoots(server)
		if !ok {
			t.Fatalf("%s: no roots", server)
		}
		var got []string
		for rest := b; ; {
			var block *pem.Block
			if block, rest = pem.Decode(rest); block == nil {
				break
			}
			c, err := x509.ParseCertificate(block.Bytes)
			if err != nil {
				t.Fatal(err)
			}
			if !c.IsCA || c.Subject.String() != c.Issuer.String() {
				t.Errorf("%s: %s isn't a self-signed root", server, c.Subject)
			}
			got = append(got, c.Subject.CommonName)
		}
		if !reflect.DeepEqual(got, names) {
			t.Errorf("%s: roots %v, want %v", server, got, names)
		}
	}
	if _, ok := KnownRoots("https://acme.example.com/directory"); ok {
		t.Error("roots for an ACME server pivot doesn't know")
	}
}

func TestParseDNSCredentials(t *testing.T) {
	for _, tc := range []struct {
		name     string
		provider DNSProvider
		raw      string
		want     map[string]string
		err      string
	}{
		{name: "cloudflare", provider: Cloudflare, raw: "# token\n\nCF_API_TOKEN = abc=def\n",
			want: map[string]string{cfAPIToken: "abc=def"}},
		{name: "digitalocean", provider: DigitalOcean, raw: "DO_TOKEN=t", want: map[string]string{doToken: "t"}},
		{name: "route53 keys", provider: Route53, raw: "AWS_ACCESS_KEY_ID=i\nAWS_SECRET_ACCESS_KEY=s\nAWS_REGION=us-east-1\n",
			want: map[string]string{awsAccessKeyID: "i", awsSecretAccessKey: "s", awsRegion: "us-east-1"}},
		{name: "route53 role", provider: Route53, raw: "AWS_REGION=eu-west-1\n", want: map[string]string{awsRegion: "eu-west-1"}},
		{name: "route53 half", provider: Route53, raw: "AWS_ACCESS_KEY_ID=i\n", err: "both"},
		{name: "missing", provider: Cloudflare, raw: "", err: "needs CF_API_TOKEN"},
		{name: "other provider's", provider: Cloudflare, raw: "DO_TOKEN=t\n", err: "doesn't use DO_TOKEN"},
		{name: "empty value", provider: Cloudflare, raw: "CF_API_TOKEN=\n", err: "empty"},
		{name: "twice", provider: Cloudflare, raw: "CF_API_TOKEN=a\nCF_API_TOKEN=b\n", err: "twice"},
		// The line may be the token itself, so it isn't repeated.
		{name: "bare token", provider: Cloudflare, raw: "s3cr3t-token\n", err: "line 1 isn't KEY=value"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ParseDNSCredentials(tc.provider, []byte(tc.raw))
			if tc.err != "" {
				if err == nil || !strings.Contains(err.Error(), tc.err) {
					t.Fatalf("err = %v, want one with %q", err, tc.err)
				}
				if strings.Contains(err.Error(), "s3cr3t") {
					t.Errorf("the error repeats the credential: %v", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Errorf("got %v, want %v", got, tc.want)
			}
		})
	}
}

func TestACMEValidate(t *testing.T) {
	roots, _ := KnownRoots(LetsEncrypt)
	ok := ACME{Email: "ops@example.com", Server: LetsEncrypt, Solver: HTTP01, Roots: roots}
	if err := ok.Validate(); err != nil {
		t.Fatal(err)
	}
	for name, tc := range map[string]struct {
		change func(*ACME)
		err    string
	}{
		"email":         {func(a *ACME) { a.Email = "ops" }, "email"},
		"plain http":    {func(a *ACME) { a.Server = "http://acme.example.com" }, "https"},
		"dns01 no DNS":  {func(a *ACME) { a.Solver = DNS01 }, "--dns-provider"},
		"no roots":      {func(a *ACME) { a.Roots = nil }, "--acme-ca-file"},
		"not PEM":       {func(a *ACME) { a.Roots = []byte("hello") }, "PEM"},
		"a private key": {func(a *ACME) { a.Roots = []byte("-----BEGIN PRIVATE KEY-----\nAA==\n-----END PRIVATE KEY-----\n") }, "PRIVATE KEY"},
		"dns01 no creds": {func(a *ACME) {
			a.Solver = DNS01
			a.DNS = &DNS{Provider: Cloudflare}
		}, "--dns-credentials-file"},
	} {
		a := ok
		tc.change(&a)
		if err := a.Validate(); err == nil || !strings.Contains(err.Error(), tc.err) {
			t.Errorf("%s: err = %v, want one with %q", name, err, tc.err)
		}
	}
}

func TestDNSInZone(t *testing.T) {
	d := DNS{Zone: testZone}
	for host, want := range map[string]bool{
		testZone: true, "git.example.com": true, "a.b.example.com": true,
		"badexample.com": false, "example.org": false,
	} {
		if got := d.InZone(host); got != want {
			t.Errorf("InZone(%q) = %v", host, got)
		}
	}
	if !(&DNS{}).InZone("anything.test") {
		t.Error("no zone should take any host")
	}
}

func TestACMEIssuerObject(t *testing.T) {
	roots, _ := KnownRoots(LetsEncryptStaging)
	route53 := &DNS{Provider: Route53, Zone: testZone,
		Credentials: map[string]string{awsAccessKeyID: "i", awsSecretAccessKey: "s", awsRegion: "us-east-1"}}
	for _, tc := range []struct {
		name   string
		acme   ACME
		solver string
	}{
		{"http01", ACME{Solver: HTTP01}, `
http01:
  ingress:
    ingressClassName: nginx
`},
		{"cloudflare", ACME{Solver: DNS01, DNS: &DNS{Provider: Cloudflare, Credentials: map[string]string{cfAPIToken: "t"}}}, `
dns01:
  cloudflare:
    apiTokenSecretRef:
      key: CF_API_TOKEN
      name: pivot-dns
`},
		{"digitalocean", ACME{Solver: DNS01, DNS: &DNS{Provider: DigitalOcean, Zone: testZone}}, `
dns01:
  digitalocean:
    tokenSecretRef:
      key: DO_TOKEN
      name: pivot-dns
selector:
  dnsZones:
  - example.com
`},
		{"route53 keys", ACME{Solver: DNS01, DNS: route53}, `
dns01:
  route53:
    accessKeyIDSecretRef:
      key: AWS_ACCESS_KEY_ID
      name: pivot-dns
    region: us-east-1
    secretAccessKeySecretRef:
      key: AWS_SECRET_ACCESS_KEY
      name: pivot-dns
selector:
  dnsZones:
  - example.com
`},
		{"route53 role", ACME{Solver: DNS01, DNS: &DNS{Provider: Route53}}, `
dns01:
  route53: {}
`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := tc.acme
			a.Email, a.Server, a.Roots = "ops@example.com", LetsEncryptStaging, roots
			issuer := ACMEIssuerObject(&a, nil)
			if issuer.GetName() != ACMEIssuer || issuer.GetKind() != kindClusterIssuer {
				t.Errorf("issuer is %s %s", issuer.GetKind(), issuer.GetName())
			}
			acme, _, _ := unstructured.NestedMap(issuer.Object, SPEC, "acme")
			if acme["email"] != "ops@example.com" || acme["server"] != LetsEncryptStaging {
				t.Errorf("acme = %v", acme)
			}
			solvers := acme["solvers"].([]interface{})
			got, err := goyaml.Marshal(solvers[0])
			if err != nil {
				t.Fatal(err)
			}
			if string(got) != strings.TrimPrefix(tc.solver, "\n") {
				t.Errorf("solver:\n%s\nwant:\n%s", got, tc.solver)
			}
		})
	}
}

func TestExternalDNSSettings(t *testing.T) {
	s := ExternalDNSSettings(&DNS{Provider: Route53, Zone: testZone,
		Credentials: map[string]string{awsSecretAccessKey: "s", awsAccessKeyID: "i"}}, "git.example.com", false)
	got, err := goyaml.Marshal(s)
	if err != nil {
		t.Fatal(err)
	}
	want := `domainFilters:
- example.com
env:
- name: AWS_ACCESS_KEY_ID
  valueFrom:
    secretKeyRef:
      key: AWS_ACCESS_KEY_ID
      name: pivot-dns
- name: AWS_SECRET_ACCESS_KEY
  valueFrom:
    secretKeyRef:
      key: AWS_SECRET_ACCESS_KEY
      name: pivot-dns
provider:
  name: aws
sources:
- ingress
txtOwnerId: git.example.com
`
	if string(got) != want {
		t.Errorf("settings:\n%s\nwant:\n%s", got, want)
	}
	// An IAM role: no env, and no zone means no domainFilters.
	s = ExternalDNSSettings(&DNS{Provider: Route53}, "o", false)
	if _, ok := s["env"]; ok {
		t.Errorf("env = %v without credentials", s["env"])
	}
	if _, ok := s["domainFilters"]; ok {
		t.Errorf("domainFilters = %v without a zone", s["domainFilters"])
	}
	// With a Gateway, its HTTPRoutes and not Ingresses.
	s = ExternalDNSSettings(&DNS{Provider: Route53}, "o", true)
	if got, want := s["sources"], []interface{}{"gateway-httproute"}; !reflect.DeepEqual(got, want) {
		t.Errorf("sources = %v with a Gateway, want %v", got, want)
	}
}

// With ACME, the ClusterIssuer and the DNS-01 Secret are created, only the
// issuer is committed, and the Forge's Ingress and argocd-server's take
// their certificates from it while argocd-server keeps the pivot CA's.
func TestUseACME(t *testing.T) {
	roots, _ := KnownRoots(LetsEncrypt)
	k := dryK8s(t)
	if err := k.UseACME(&ACME{Email: "e", Server: LetsEncrypt, Roots: roots}); err == nil {
		t.Error("an invalid ACME was taken")
	}
	if k.publicIssuer() != CAName {
		t.Errorf("publicIssuer() = %s without ACME", k.publicIssuer())
	}
	if _, err := k.ACMEIssuerYAML(); err == nil {
		t.Error("ACMEIssuerYAML before CreateACMEIssuer")
	}
	if err := k.CreateACMEIssuer(); err == nil {
		t.Error("CreateACMEIssuer without ACME")
	}
	a := &ACME{Email: "ops@example.com", Server: LetsEncrypt, Solver: DNS01, Roots: roots,
		DNS: &DNS{Provider: Cloudflare, Credentials: map[string]string{cfAPIToken: "s3cr3t"}}}
	if err := k.UseACME(a); err != nil {
		t.Fatal(err)
	}
	if err := k.CreateACMEIssuer(); err != nil {
		t.Fatal(err)
	}
	y, err := k.ACMEIssuerYAML()
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(y), "name: "+ACMEIssuer) || strings.Contains(string(y), "s3cr3t") {
		t.Errorf("committed issuer:\n%s", y)
	}

	if err := k.CreateGitea(Forgejo, "pivot", "p", "r", "git.example.com", false); err != nil {
		t.Fatal(err)
	}
	cert, _, _ := unstructured.NestedStringMap(k.list[GITEA][0].Object, SPEC, "ingress", "certificate")
	if cert["issuer"] != ACMEIssuer {
		t.Errorf("the Forge's Ingress certificate is from %v, want %s", cert, ACMEIssuer)
	}
	if issuer, _, _ := unstructured.NestedString(k.list[GITEA][0].Object, SPEC, "certIssuer"); issuer != CAName {
		t.Errorf("the Forge's own certificate is from %s, want the pivot CA", issuer)
	}

	if err := k.CreateArgoWebhook(testArgoHost, "w"); err != nil {
		t.Fatal(err)
	}
	certs := k.list[webhookCert]
	if len(certs) != 2 {
		t.Fatalf("%d certificates for argocd-server, want its own and its Ingress's", len(certs))
	}
	server, _, _ := unstructured.NestedStringSlice(certs[0].Object, SPEC, "dnsNames")
	for _, n := range server {
		if n == testArgoHost {
			t.Errorf("argocd-server-tls names %s, which its Ingress serves another certificate for", n)
		}
	}
	ingress, _, _ := unstructured.NestedStringSlice(certs[1].Object, SPEC, "dnsNames")
	issuer, _, _ := unstructured.NestedString(certs[1].Object, SPEC, "issuerRef", NAME)
	if !reflect.DeepEqual(ingress, []string{testArgoHost}) || issuer != ACMEIssuer || certs[1].GetName() != argoIngressTLS {
		t.Errorf("the Ingress's certificate is %s for %v from %s", certs[1].GetName(), ingress, issuer)
	}
	all, err := k.ArgoWebhookYAML()
	if err != nil {
		t.Fatal(err)
	}
	if n := strings.Count(string(all), "kind: Certificate"); n != 2 {
		t.Errorf("committed %d certificates, want 2:\n%s", n, all)
	}
}

func TestCheckACME(t *testing.T) {
	k, _ := checkK8s(t)
	if got := k.checkACME(); len(got) != 0 {
		t.Errorf("checks without an ACME issuer: %v", got)
	}
	ready := map[string]interface{}{STATUS: conditions(cond("Ready", "True", ""))}
	k, _ = checkK8s(t,
		obj("cert-manager.io/v1", kindClusterIssuer, "", ACMEIssuer, ready),
		obj("cert-manager.io/v1", kindCertificate, ARGOCD, argoIngressTLS,
			map[string]interface{}{STATUS: conditions(cond("Ready", "False", "Issuing certificate as Secret does not exist"))}))
	got := k.checkACME()
	if len(got) != 2 || got[0].Outcome != Pass || got[1].Outcome != Fail {
		t.Errorf("checks = %+v, want the issuer ready and the certificate not", got)
	}
}
