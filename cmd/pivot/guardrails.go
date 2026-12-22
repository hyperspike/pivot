package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/spf13/viper"

	"hyperspike.io/pivot/internal/chart"
	"hyperspike.io/pivot/internal/git"
	"hyperspike.io/pivot/internal/kubernetes"
)

// gatekeeperVersion is the Gatekeeper release to install: none without
// --gatekeeper.
func gatekeeperVersion() string {
	if !viper.GetBool("PIVOT_GATEKEEPER") {
		return ""
	}
	if v := viper.GetString("PIVOT_GATEKEEPER_VERSION"); v != "" {
		return v
	}
	return git.DefaultVersions.Gatekeeper
}

// installGatekeeper installs Gatekeeper, then applies pivot's policies and
// commits them to their own directory, which the init ApplicationSet syncs.
// Call it before Argo CD's AppProject is made, which allows the policies'
// kinds once they're applied.
func installGatekeeper(ctx context.Context, in *installer) error {
	values, err := chart.Releases[chart.Gatekeeper].Values()
	if err != nil {
		return err
	}
	if err := in.install(ctx, chart.Gatekeeper, values); err != nil {
		return err
	}
	if err := in.k8s.CreateGatekeeperPolicies(); err != nil {
		return err
	}
	files, err := kubernetes.GatekeeperPolicyFiles()
	if err != nil {
		return err
	}
	if err := in.repo.AddManifests(kubernetes.GatekeeperPolicies, files); err != nil {
		return fmt.Errorf("adding Gatekeeper's policies to the repo: %w", err)
	}
	return nil
}

// notifySettings are the --notify settings pivot run reads, as viper has
// them.
type notifySettings struct {
	service, to, credentialsFile string
	readFile                     func(string) ([]byte, error)
}

// notifyFromFlags reads pivot run's --notify settings: nil without
// --notify.
func notifyFromFlags() (*kubernetes.Notify, error) {
	return parseNotify(notifySettings{
		service:         viper.GetString("PIVOT_NOTIFY"),
		to:              viper.GetString("PIVOT_NOTIFY_TO"),
		credentialsFile: viper.GetString("PIVOT_NOTIFY_CREDENTIALS_FILE"),
		readFile:        func(p string) ([]byte, error) { return os.ReadFile(filepath.Clean(p)) },
	})
}

// parseNotify checks s and turns it into a Notify, or nil without a
// service.
func parseNotify(s notifySettings) (*kubernetes.Notify, error) {
	if s.service == "" {
		switch {
		case s.to != "":
			return nil, errors.New("--notify-to needs --notify")
		case s.credentialsFile != "":
			return nil, errors.New("--notify-credentials-file needs --notify")
		}
		return nil, nil
	}
	svc, err := kubernetes.ParseNotifyService(s.service)
	if err != nil {
		return nil, fmt.Errorf("--notify: %w", err)
	}
	n := &kubernetes.Notify{Service: svc, To: s.to}
	if s.credentialsFile != "" {
		raw, err := s.readFile(s.credentialsFile)
		if err != nil {
			return nil, fmt.Errorf("--notify-credentials-file: %w", err)
		}
		if n.Credentials, err = kubernetes.ParseNotifyCredentials(svc, raw); err != nil {
			return nil, fmt.Errorf("--notify-credentials-file %s: %w", s.credentialsFile, err)
		}
	}
	if err := n.Validate(); err != nil {
		return nil, err
	}
	return n, nil
}
