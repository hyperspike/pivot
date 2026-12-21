package main

import (
	"errors"
	"strings"
	"testing"

	"hyperspike.io/pivot/internal/kubernetes"
)

type tlsFlags = publicTLSSettings

const (
	cfEnv      = "cf.env"
	email      = "ops@example.com"
	cloudflare = "cloudflare"
)

// settings are publicTLSSettings as pivot run's defaults leave them, with
// files read from files.
func settings(files map[string]string) publicTLSSettings {
	return publicTLSSettings{
		server:   kubernetes.LetsEncrypt,
		solver:   string(kubernetes.HTTP01),
		remote:   "git.example.com",
		argoHost: "argocd.example.com",
		readFile: func(p string) ([]byte, error) {
			if b, ok := files[p]; ok {
				return []byte(b), nil
			}
			return nil, errors.New("no such file")
		},
	}
}

func TestParsePublicTLS(t *testing.T) {
	files := map[string]string{
		cfEnv:       "CF_API_TOKEN=t\n",
		"r53.env":   "AWS_REGION=us-east-1\n",
		"roots.pem": "not a certificate",
	}
	for _, tc := range []struct {
		name   string
		change func(*tlsFlags)
		check  func(*testing.T, publicTLS)
		err    string
	}{
		{name: "nothing", check: func(t *testing.T, p publicTLS) {
			if p.ACME != nil || p.DNS != nil || p.ExternalDNS {
				t.Errorf("got %+v, want the pivot CA and no DNS", p)
			}
		}},
		{name: "http01", change: func(s *tlsFlags) { s.email = email }, check: func(t *testing.T, p publicTLS) {
			if p.ACME == nil || p.ACME.Solver != kubernetes.HTTP01 || p.ACME.DNS != nil || len(p.ACME.Roots) == 0 {
				t.Errorf("ACME = %+v", p.ACME)
			}
		}},
		{name: "dns01 and external-dns", change: func(s *tlsFlags) {
			s.email, s.solver, s.provider, s.zone, s.credentialsFile, s.externalDNS =
				email, "dns01", cloudflare, "example.com", cfEnv, true
		}, check: func(t *testing.T, p publicTLS) {
			if p.ACME == nil || p.ACME.DNS != p.DNS || p.DNS.Credentials["CF_API_TOKEN"] != "t" || !p.ExternalDNS {
				t.Errorf("got %+v", p)
			}
		}},
		{name: "external-dns alone", change: func(s *tlsFlags) {
			s.provider, s.credentialsFile, s.externalDNS = "route53", "r53.env", true
		}, check: func(t *testing.T, p publicTLS) {
			if p.ACME != nil || p.DNS == nil || !p.ExternalDNS {
				t.Errorf("got %+v", p)
			}
		}},
		{name: "route53 with a role", change: func(s *tlsFlags) {
			s.provider, s.externalDNS = "route53", true
		}, check: func(t *testing.T, p publicTLS) {
			if len(p.DNS.Credentials) != 0 {
				t.Errorf("credentials = %v", p.DNS.Credentials)
			}
		}},
		{name: "remote's port", change: func(s *tlsFlags) {
			s.remote, s.provider, s.zone = "git.example.com:8443", cloudflare, "example.com"
			s.credentialsFile, s.externalDNS = cfEnv, true
		}},
		{name: "server without email", change: func(s *tlsFlags) { s.serverSet = true },
			err: "--acme-server needs --acme-email"},
		{name: "solver without email", change: func(s *tlsFlags) { s.solverSet = true },
			err: "--acme-solver needs --acme-email"},
		{name: "roots without email", change: func(s *tlsFlags) { s.caFile = "roots.pem" },
			err: "--acme-ca-file needs --acme-email"},
		{name: "bad solver", change: func(s *tlsFlags) { s.solver = "tls-alpn" }, err: "unknown ACME solver"},
		{name: "dns01 without provider", change: func(s *tlsFlags) { s.email, s.solver = email, "dns01" },
			err: "needs --dns-provider"},
		{name: "unknown server", change: func(s *tlsFlags) { s.email, s.server = email, "https://acme.example.com/dir" },
			err: "--acme-ca-file"},
		{name: "bad roots", change: func(s *tlsFlags) { s.email, s.caFile = email, "roots.pem" }, err: "PEM"},
		{name: "missing roots", change: func(s *tlsFlags) { s.email, s.caFile = email, "nope.pem" },
			err: "--acme-ca-file"},
		{name: "unknown provider", change: func(s *tlsFlags) { s.provider, s.externalDNS = "linode", true },
			err: "unknown DNS provider"},
		{name: "provider unused", change: func(s *tlsFlags) { s.provider, s.credentialsFile = cloudflare, cfEnv },
			err: "only used by"},
		{name: "provider unused by http01", change: func(s *tlsFlags) {
			s.email, s.provider, s.credentialsFile = email, cloudflare, cfEnv
		}, err: "only used by"},
		{name: "cloudflare without credentials", change: func(s *tlsFlags) { s.provider, s.externalDNS = cloudflare, true },
			err: "--dns-credentials-file"},
		{name: "wrong credentials", change: func(s *tlsFlags) {
			s.provider, s.credentialsFile, s.externalDNS = "digitalocean", cfEnv, true
		}, err: "doesn't use CF_API_TOKEN"},
		{name: "host outside zone", change: func(s *tlsFlags) {
			s.provider, s.zone, s.credentialsFile, s.externalDNS = cloudflare, "example.org", cfEnv, true
		}, err: "--remote git.example.com isn't in --dns-zone example.org"},
		{name: "zone without provider", change: func(s *tlsFlags) { s.zone = "example.com" },
			err: "--dns-zone needs --dns-provider"},
		{name: "credentials without provider", change: func(s *tlsFlags) { s.credentialsFile = cfEnv },
			err: "--dns-credentials-file needs --dns-provider"},
		{name: "external-dns without provider", change: func(s *tlsFlags) { s.externalDNS = true },
			err: "--external-dns needs --dns-provider"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := settings(files)
			if tc.change != nil {
				tc.change(&s)
			}
			got, err := parsePublicTLS(s)
			if tc.err != "" {
				if err == nil || !strings.Contains(err.Error(), tc.err) {
					t.Fatalf("err = %v, want one with %q", err, tc.err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if tc.check != nil {
				tc.check(t, got)
			}
		})
	}
}
