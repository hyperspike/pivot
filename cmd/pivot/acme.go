package main

import (
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"

	"github.com/spf13/cobra"
	"github.com/spf13/viper"

	"hyperspike.io/pivot/internal/git"
	"hyperspike.io/pivot/internal/kubernetes"
)

// publicTLS are the settings of --acme-* and --dns-*: how the public hosts'
// certificates are issued, and how their names are published.
type publicTLS struct {
	// ACME is nil when the public hosts' certificates are from the pivot
	// CA.
	ACME *kubernetes.ACME
	// DNS is the provider DNS-01 and external-dns use; nil if neither is.
	DNS *kubernetes.DNS
	// ExternalDNS is whether to install external-dns.
	ExternalDNS bool
}

// publicTLSSettings are the --acme-* and --dns-* settings pivot run reads,
// as viper has them.
type publicTLSSettings struct {
	email, server, solver, caFile     string
	provider, zone, credentialsFile   string
	externalDNS, serverSet, solverSet bool
	remote, argoHost                  string
	// renovateHost is empty without --renovate.
	renovateHost string
	readFile     func(string) ([]byte, error)
}

// publicTLSFromFlags reads pivot run's --acme-* and --dns-* settings.
func publicTLSFromFlags(cmd *cobra.Command) (publicTLS, error) {
	renovateHost := ""
	if viper.GetBool("PIVOT_RENOVATE") {
		renovateHost = viper.GetString("PIVOT_RENOVATE_HOST")
	}
	return parsePublicTLS(publicTLSSettings{
		renovateHost:    renovateHost,
		email:           viper.GetString("PIVOT_ACME_EMAIL"),
		server:          viper.GetString("PIVOT_ACME_SERVER"),
		solver:          viper.GetString("PIVOT_ACME_SOLVER"),
		caFile:          viper.GetString("PIVOT_ACME_CA_FILE"),
		provider:        viper.GetString("PIVOT_DNS_PROVIDER"),
		zone:            viper.GetString("PIVOT_DNS_ZONE"),
		credentialsFile: viper.GetString("PIVOT_DNS_CREDENTIALS_FILE"),
		externalDNS:     viper.GetBool("PIVOT_EXTERNAL_DNS"),
		serverSet:       changedOrEnv(cmd, "acme-server", "PIVOT_ACME_SERVER"),
		solverSet:       changedOrEnv(cmd, "acme-solver", "PIVOT_ACME_SOLVER"),
		remote:          viper.GetString("PIVOT_REMOTE"),
		argoHost:        viper.GetString("PIVOT_ARGOCD_HOST"),
		readFile:        func(p string) ([]byte, error) { return os.ReadFile(filepath.Clean(p)) },
	})
}

// changedOrEnv reports whether cmd's flag was given, or its environment
// variable set.
func changedOrEnv(cmd *cobra.Command, flag, env string) bool {
	if f := cmd.Flags().Lookup(flag); f != nil && f.Changed {
		return true
	}
	v, ok := os.LookupEnv(env)
	return ok && v != ""
}

// parsePublicTLS checks s and turns it into publicTLS. ACME is on with
// --acme-email; the other --acme-* flags need it. A DNS provider is needed
// by DNS-01 and external-dns, and only by them.
func parsePublicTLS(s publicTLSSettings) (publicTLS, error) {
	var out publicTLS
	solver, err := kubernetes.ParseSolver(s.solver)
	if err != nil {
		return out, fmt.Errorf("--acme-solver: %w", err)
	}
	if s.email == "" {
		switch {
		case s.serverSet:
			return out, errors.New("--acme-server needs --acme-email, which turns ACME on")
		case s.solverSet:
			return out, errors.New("--acme-solver needs --acme-email, which turns ACME on")
		case s.caFile != "":
			return out, errors.New("--acme-ca-file needs --acme-email, which turns ACME on")
		}
	}
	if s.provider != "" {
		p, err := kubernetes.ParseDNSProvider(s.provider)
		if err != nil {
			return out, fmt.Errorf("--dns-provider: %w", err)
		}
		out.DNS = &kubernetes.DNS{Provider: p, Zone: s.zone}
		if s.credentialsFile != "" {
			raw, err := s.readFile(s.credentialsFile)
			if err != nil {
				return out, fmt.Errorf("--dns-credentials-file: %w", err)
			}
			if out.DNS.Credentials, err = kubernetes.ParseDNSCredentials(p, raw); err != nil {
				return out, fmt.Errorf("--dns-credentials-file %s: %w", s.credentialsFile, err)
			}
		}
		if err := out.DNS.Validate(); err != nil {
			return out, err
		}
		for _, h := range []struct{ flag, host string }{{"--remote", s.remote}, {"--argocd-host", s.argoHost},
			{"--renovate-host", s.renovateHost}} {
			if h.host == "" {
				continue
			}
			if host := hostOnly(h.host); !out.DNS.InZone(host) {
				return out, fmt.Errorf("%s %s isn't in --dns-zone %s", h.flag, host, s.zone)
			}
		}
	} else {
		switch {
		case s.zone != "":
			return out, errors.New("--dns-zone needs --dns-provider")
		case s.credentialsFile != "":
			return out, errors.New("--dns-credentials-file needs --dns-provider")
		}
	}
	out.ExternalDNS = s.externalDNS
	if out.ExternalDNS && out.DNS == nil {
		return out, errors.New("--external-dns needs --dns-provider")
	}
	if s.email != "" {
		a := &kubernetes.ACME{Email: s.email, Server: s.server, Solver: solver}
		if solver == kubernetes.DNS01 {
			a.DNS = out.DNS
		}
		if s.caFile != "" {
			if a.Roots, err = s.readFile(s.caFile); err != nil {
				return out, fmt.Errorf("--acme-ca-file: %w", err)
			}
		} else {
			a.Roots, _ = kubernetes.KnownRoots(s.server)
		}
		if err := a.Validate(); err != nil {
			return out, err
		}
		out.ACME = a
	}
	if out.DNS != nil && !out.ExternalDNS && (out.ACME == nil || out.ACME.Solver != kubernetes.DNS01) {
		return out, fmt.Errorf("--dns-provider is only used by --acme-solver %s and --external-dns; give one",
			kubernetes.DNS01)
	}
	return out, nil
}

// hostOnly is host without a port.
func hostOnly(host string) string {
	if h, _, err := net.SplitHostPort(host); err == nil {
		return h
	}
	return host
}

// externalDNSVersion is the external-dns release to install: none without
// --external-dns.
func externalDNSVersion() string {
	if !viper.GetBool("PIVOT_EXTERNAL_DNS") {
		return ""
	}
	if v := viper.GetString("PIVOT_EXTERNAL_DNS_VERSION"); v != "" {
		return v
	}
	return git.DefaultVersions.ExternalDNS
}
