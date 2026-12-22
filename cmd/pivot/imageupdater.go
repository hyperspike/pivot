package main

import (
	"context"
	"fmt"

	"github.com/spf13/viper"

	"hyperspike.io/pivot/internal/chart"
	"hyperspike.io/pivot/internal/git"
	"hyperspike.io/pivot/internal/kubernetes"
)

// imageUpdaterVersion is the Argo CD Image Updater release to install: none
// without --image-updater. It has no flag of its own: the chart's values
// run its image in an init container too, at the release pivot pins.
func imageUpdaterVersion() string {
	if !viper.GetBool("PIVOT_IMAGE_UPDATER") {
		return ""
	}
	return git.DefaultVersions.ImageUpdater
}

// imageUpdaterKey generates the key Image Updater's bot signs its commits
// with, and returns it as a GPGKey for Argo CD to trust, with its armored
// private key.
func imageUpdaterKey() (kubernetes.GPGKey, []byte, error) {
	private, public, err := git.NewBotKey(kubernetes.ImageUpdaterBot, kubernetes.ImageUpdaterEmail)
	if err != nil {
		return kubernetes.GPGKey{}, nil, err
	}
	key, err := gpgKey(public)
	if err != nil {
		return kubernetes.GPGKey{}, nil, err
	}
	return key, private, nil
}

// installImageUpdater installs Image Updater in Argo CD's namespace, with
// its bot's private signing key, key, in a Secret it doesn't commit. It
// reads the forge's registry at remote, whose certificate chains to ca, or
// to a public root if ca is nil.
func installImageUpdater(ctx context.Context, in *installer, remote string, ca []byte, key kubernetes.GPGKey,
	private []byte) error {
	if err := in.k8s.CreateImageUpdaterSigningKey(private); err != nil {
		return fmt.Errorf("storing the image-updater bot's signing key: %w", err)
	}
	r := chart.Releases[chart.ImageUpdater]
	values, err := r.ValuesWith(kubernetes.ImageUpdaterSettings(remote, ca, key.ID))
	if err != nil {
		return err
	}
	if err := in.repo.AddSharedComponent(r.Name, r.Namespace, values, kubernetes.ImageUpdatersFile,
		kubernetes.ImageUpdatersYAML(remote)); err != nil {
		return fmt.Errorf("adding %s to the repo: %w", r.Name, err)
	}
	return in.apply(ctx, chart.ImageUpdater, r, values)
}
