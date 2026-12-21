package main

import (
	"context"
	"fmt"

	"github.com/spf13/viper"

	"hyperspike.io/pivot/internal/chart"
	"hyperspike.io/pivot/internal/git"
	"hyperspike.io/pivot/internal/kubernetes"
)

// secretsBackend returns --secrets: empty, for the pivot CA in
// cert-manager and no secrets store, or kubernetes.SecretsOpenBao.
func secretsBackend() (string, error) {
	switch s := viper.GetString("PIVOT_SECRETS"); s {
	case "", kubernetes.SecretsOpenBao:
		return s, nil
	default:
		return "", fmt.Errorf("unknown --secrets %q: want %s, or none", s, kubernetes.SecretsOpenBao)
	}
}

// checkSecrets checks that --secrets can be used with the rest of pivot
// run's flags. A crucible hub's agent CA is an intermediate CA issued from
// the pivot CA, which OpenBao's PKI role doesn't issue.
func checkSecrets(backend string, crucible bool) error {
	if backend == kubernetes.SecretsOpenBao && crucible {
		return fmt.Errorf("--secrets %s can't be used with --crucible yet: "+
			"argocd-agent's CA is an intermediate of the pivot CA, which OpenBao doesn't issue", backend)
	}
	return nil
}

// openBaoVersions are the vault-operator and External Secrets Operator
// releases to install: none without --secrets openbao.
func openBaoVersions() (vaultOperator, externalSecrets string) {
	if viper.GetString("PIVOT_SECRETS") != kubernetes.SecretsOpenBao {
		return "", ""
	}
	vaultOperator = viper.GetString("PIVOT_VAULT_OPERATOR_VERSION")
	if vaultOperator == "" {
		vaultOperator = git.DefaultVersions.VaultOperator
	}
	externalSecrets = viper.GetString("PIVOT_EXTERNAL_SECRETS_VERSION")
	if externalSecrets == "" {
		externalSecrets = git.DefaultVersions.ExternalSecrets
	}
	return vaultOperator, externalSecrets
}

// installOpenBao installs vault-operator, then the Vault resource it runs
// OpenBao from, committed beside the chart's values. cert-manager must be
// installed: OpenBao becomes the pivot CA once it's up, with
// K8s.CreateOpenBaoCA.
func installOpenBao(ctx context.Context, in *installer) error {
	r := chart.Releases[chart.VaultOperator]
	values, err := r.Values()
	if err != nil {
		return err
	}
	if err := in.install(ctx, chart.VaultOperator, values); err != nil {
		return err
	}
	if err := in.k8s.CreateOpenBao(); err != nil {
		return fmt.Errorf("creating OpenBao: %w", err)
	}
	objects, err := in.k8s.OpenBaoYAML()
	if err != nil {
		return err
	}
	if err := in.repo.AddToKustomization(r.Name, "openbao.yaml", "resources", objects); err != nil {
		return fmt.Errorf("adding OpenBao to the repo: %w", err)
	}
	return nil
}
