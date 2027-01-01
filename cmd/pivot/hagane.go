package main

import (
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/Masterminds/semver/v3"

	"hyperspike.io/pivot/internal/git"
	"hyperspike.io/pivot/internal/kubernetes"
)

// haganeLocal is where pivot run reaches a Hagane: hagane serve's port in
// its pod, forwarded to the same port here. It's plain HTTP; TLS ends at the
// Ingress.
const haganeLocal = "localhost:" + kubernetes.HaganeHTTPPort

// haganeReadyTimeout bounds the wait for a new Hagane: its Postgres, gitdb,
// migrations and bootstrap, the slowest part of a run, and for its bot's
// token.
const haganeReadyTimeout = 20 * time.Minute

// minHaganeOperator is the first forge-operator release with what pivot
// needs of the Hagane kind: signing, webhook hosts, token Secret templates
// (v0.12.0), and OAuthApps on a Hagane for Argo CD's SSO (v0.13.0).
const minHaganeOperator = "v0.13.0"

// haganeOperator is whether forge-operator version runs a Hagane as pivot
// needs: minHaganeOperator or later. A version that isn't a release, such as
// a branch's image, is taken at its word.
func haganeOperator(version string) bool {
	v, err := semver.NewVersion(version)
	if err != nil {
		return true
	}
	return !v.LessThan(semver.MustParse(minHaganeOperator))
}

// haganeOwnerFlag is the flag naming the person pivot run invites to own the
// Hagane.
const haganeOwnerFlag = "hagane-owner"

// checkHaganeRun refuses what pivot run can't do yet with --forge hagane
// (docs/design/hagane.md), each with why, so none of it is found out
// halfway through a run. owner is --hagane-owner, and user --user, the bot
// pivot works as.
func checkHaganeRun(v git.Versions, renovate, actions, crucible bool, user, owner string) error {
	var errs []error
	refuse := func(cond bool, format string, args ...interface{}) {
		if cond {
			errs = append(errs, fmt.Errorf(format, args...))
		}
	}
	refuse(!haganeOperator(v.ForgeOperator), "--forge-operator-version %s: the Hagane kind is in forge-operator %s "+
		"and later", v.ForgeOperator, minHaganeOperator)
	refuse(renovate, "--renovate: Renovate's UI signs in through an OAuthApp, which Hagane doesn't have yet")
	refuse(v.ImageUpdater != "", "--image-updater: it needs a registry token that lasts; "+
		"Hagane's are rotated every 20 days")
	refuse(actions, "--actions: Hagane's runners are HaganeRunnerScaleSets, which pivot doesn't make yet")
	refuse(crucible, "--crucible: workload clusters' git isn't set up for a Hagane yet")
	refuse(owner == "", "--%s: name the person to invite as the Hagane's owner", haganeOwnerFlag)
	refuse(owner != "" && strings.EqualFold(owner, user),
		"--%s %s: the owner can't share a login with the bot pivot works as, --user %s", haganeOwnerFlag, owner, user)
	refuse(strings.EqualFold(owner, kubernetes.ArgoReader), "--%s: %q is Argo CD's bot", haganeOwnerFlag, owner)
	if len(errs) == 0 {
		return nil
	}
	return fmt.Errorf("--forge hagane can't be run with these yet: %w", errors.Join(errs...))
}
