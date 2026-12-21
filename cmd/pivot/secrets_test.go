package main

import (
	"testing"

	"github.com/spf13/viper"

	"hyperspike.io/pivot/internal/git"
	"hyperspike.io/pivot/internal/kubernetes"
)

func TestSecretsBackend(t *testing.T) {
	t.Cleanup(viper.Reset)
	for _, tc := range []struct {
		in, want string
		err      bool
	}{
		{in: "", want: ""},
		{in: "openbao", want: kubernetes.SecretsOpenBao},
		{in: "vault", err: true},
		{in: "OpenBao", err: true},
	} {
		viper.Set("PIVOT_SECRETS", tc.in)
		got, err := secretsBackend()
		if (err != nil) != tc.err || got != tc.want {
			t.Errorf("--secrets %q: got %q, %v", tc.in, got, err)
		}
	}
}

func TestCheckSecrets(t *testing.T) {
	if err := checkSecrets(kubernetes.SecretsOpenBao, true); err == nil {
		t.Error("--secrets openbao with --crucible should fail: OpenBao doesn't issue the agent CA")
	}
	for _, tc := range []struct {
		backend  string
		crucible bool
	}{{"", true}, {"", false}, {kubernetes.SecretsOpenBao, false}} {
		if err := checkSecrets(tc.backend, tc.crucible); err != nil {
			t.Errorf("--secrets %q, --crucible %v: %v", tc.backend, tc.crucible, err)
		}
	}
}

func TestOpenBaoVersions(t *testing.T) {
	t.Cleanup(viper.Reset)
	if vo, eso := openBaoVersions(); vo != "" || eso != "" {
		t.Errorf("without --secrets: %q, %q, want neither installed", vo, eso)
	}
	viper.Set("PIVOT_SECRETS", kubernetes.SecretsOpenBao)
	vo, eso := openBaoVersions()
	if vo != git.DefaultVersions.VaultOperator || eso != git.DefaultVersions.ExternalSecrets {
		t.Errorf("--secrets openbao: %q, %q, want the defaults", vo, eso)
	}
	viper.Set("PIVOT_VAULT_OPERATOR_VERSION", "v1.25.0")
	if vo, _ := openBaoVersions(); vo != "v1.25.0" {
		t.Errorf("--vault-operator-version v1.25.0: %q", vo)
	}
	v := versionsFromFlags()
	if v.VaultOperator != "v1.25.0" || v.ExternalSecrets != git.DefaultVersions.ExternalSecrets {
		t.Errorf("versionsFromFlags() = %+v", v)
	}
}
