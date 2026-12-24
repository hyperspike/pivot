package main

import (
	"context"
	"errors"
	"fmt"

	"github.com/spf13/viper"

	"hyperspike.io/pivot/internal/chart"
	"hyperspike.io/pivot/internal/git"
	"hyperspike.io/pivot/internal/kubernetes"
)

// renovateVersion is the renovate-operator release to install: none without
// --renovate.
func renovateVersion() string {
	if !viper.GetBool("PIVOT_RENOVATE") {
		return ""
	}
	return git.DefaultVersions.RenovateOperator
}

// checkRenovateHost checks --renovate-host: the UI has the whole host, so it
// can't be the forge's or Argo CD's.
func checkRenovateHost(host, remote, argoHost string) error {
	switch hostOnly(host) {
	case "":
		return errors.New("--renovate needs a --renovate-host")
	case hostOnly(remote):
		return fmt.Errorf("--renovate-host %s is --remote; give the UI a host of its own", host)
	case hostOnly(argoHost):
		return fmt.Errorf("--renovate-host %s is --argocd-host; give the UI a host of its own", host)
	}
	return nil
}

// prepareRenovate commits Renovate's config, and creates what
// renovate-operator needs beside its chart. Call it before CreateGitea,
// which gives the bot access to the infra repo.
func prepareRenovate(in *installer, s kubernetes.Renovate) error {
	config, err := kubernetes.RenovateConfig(s.Remote)
	if err != nil {
		return err
	}
	if err := in.repo.Commit("Add Renovate's config",
		map[string][]byte{kubernetes.RenovateConfigFile: config}); err != nil {
		return fmt.Errorf("adding %s to the repo: %w", kubernetes.RenovateConfigFile, err)
	}
	var secrets kubernetes.RenovateSecrets
	for _, v := range []*string{&secrets.ValkeyPassword, &secrets.SessionKey, &secrets.Webhook} {
		if *v, err = randString(32); err != nil {
			return err
		}
	}
	in.k8s.UseRenovate(s.Forge)
	return in.k8s.CreateRenovate(s, secrets)
}

// installRenovate installs renovate-operator and the RenovateJob, and
// commits their directory. The forge must be up: the operator reads its
// OIDC discovery document as it starts, and exits if it can't, and the
// forge makes the client its UI signs users in with.
func installRenovate(ctx context.Context, in *installer, s kubernetes.Renovate) error {
	clientID, err := in.k8s.RenovateClientID()
	if err != nil {
		return err
	}
	r := chart.Releases[chart.RenovateOperator]
	values, err := r.ValuesWith(s.Settings(clientID))
	if err != nil {
		return err
	}
	if err := in.install(ctx, chart.RenovateOperator, values); err != nil {
		return err
	}
	if err := in.k8s.CreateRenovateJob(s); err != nil {
		return fmt.Errorf("creating the RenovateJob: %w", err)
	}
	objects, err := in.k8s.RenovateYAML()
	if err != nil {
		return err
	}
	if err := in.repo.AddToKustomization(r.Name, kubernetes.RenovateFile, "resources", objects); err != nil {
		return fmt.Errorf("adding %s to the repo: %w", kubernetes.RenovateFile, err)
	}
	return nil
}
