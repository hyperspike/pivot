package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"sort"
	"strings"
	"time"

	"go.uber.org/zap"
	"oras.land/oras-go/v2/registry/remote/errcode"

	"hyperspike.io/pivot/internal/chart"
	"hyperspike.io/pivot/internal/git"
)

// componentVersions are v's releases, by the name the chart package calls
// each component.
func componentVersions(v git.Versions) map[string]string {
	return map[string]string{
		chart.ArgoCD:         v.ArgoCD,
		chart.CertManager:    v.CertManager,
		chart.CloudNativePG:  v.CNPG,
		chart.ValkeyOperator: v.ValkeyOperator,
		chart.ForgeOperator:  v.ForgeOperator,
	}
}

// sameRelease reports whether a release tag and a chart's appVersion name
// the same release; some charts leave the "v" off.
func sameRelease(tag, appVersion string) bool {
	return strings.TrimPrefix(tag, "v") == strings.TrimPrefix(appVersion, "v")
}

// pinnedCharts returns the pins of the components installed at the release
// their pin is for, by component, and the names of the others, which have
// no pinned chart yet (#164).
func pinnedCharts(v git.Versions) (map[string]chart.Pin, []string) {
	pins := map[string]chart.Pin{}
	var unpinned []string
	for name, version := range componentVersions(v) {
		p, ok := chart.DefaultPins[name]
		if ok && sameRelease(version, p.AppVersion) {
			pins[name] = p
		} else {
			unpinned = append(unpinned, name)
		}
	}
	sort.Strings(unpinned)
	return pins, unpinned
}

// pullCharts pulls and checks the charts of the components v installs at
// their pinned release, in name order.
func pullCharts(ctx context.Context, log *zap.SugaredLogger, v git.Versions) ([]*chart.Chart, error) {
	sources, err := chart.Sources()
	if err != nil {
		return nil, err
	}
	pins, unpinned := pinnedCharts(v)
	if len(unpinned) > 0 {
		log.Warnw("no pinned chart for these components' versions, so their charts aren't pushed to the forge",
			"components", unpinned)
	}
	names := make([]string, 0, len(pins))
	for name := range pins {
		names = append(names, name)
	}
	sort.Strings(names)
	charts := make([]*chart.Chart, 0, len(names))
	for _, name := range names {
		c, err := chart.PullPinned(ctx, sources[name], pins[name])
		if err != nil {
			return nil, err
		}
		a, err := c.Artifact()
		if err != nil {
			return nil, err
		}
		log.Infow("pulled and checked chart", "chart", c.Name, "version", c.Version,
			"archive", c.Digest, "signer", c.Signer, "manifest", a.Digest)
		charts = append(charts, c)
	}
	return charts, nil
}

// pushCharts pushes charts to forge, retrying while the forge comes up.
func pushCharts(ctx context.Context, log *zap.SugaredLogger, forge chart.Forge, charts []*chart.Chart) error {
	for _, c := range charts {
		repo, err := forge.Repository(c.Name)
		if err != nil {
			return err
		}
		err = retryForge(log, func() error {
			desc, err := chart.Push(ctx, repo, c)
			if err == nil {
				log.Infow("pushed chart to the forge", "chart", c.Name, "version", c.Version,
					"repository", forge.Host+"/"+forge.Owner+"/"+c.Name, "manifest", desc.Digest)
			}
			return err
		})
		if err != nil {
			return err
		}
	}
	return nil
}

// retryForge calls fn, retrying errors the forge may stop returning:
// connection errors, and a 404, a 429 or a 5xx from the registry. A 401
// or a 403 is retried only authRetries times, as with pushes: right after
// the forge comes up its user may not exist yet.
func retryForge(log *zap.SugaredLogger, fn func() error) error {
	authFailures := 0
	var err error
	for try := 1; try <= retries; try++ {
		if err = fn(); err == nil {
			return nil
		}
		var res *errcode.ErrorResponse
		switch {
		case errors.As(err, &res):
			switch code := res.StatusCode; {
			case code == http.StatusUnauthorized || code == http.StatusForbidden:
				if authFailures++; authFailures >= authRetries {
					return fmt.Errorf("%w (%d tries in a row; is the password right?)", err, authFailures)
				}
			case code == http.StatusNotFound, code == http.StatusTooManyRequests, code >= 500:
				authFailures = 0
			default:
				return err
			}
		case retryableNet(err):
			authFailures = 0
		default:
			return err
		}
		log.Warnw("chart push failed", "error", err, "try", try, "of", retries)
		if try < retries {
			time.Sleep(retryInterval)
		}
	}
	return err
}

// retryableNet reports whether err is a network error a retry may fix: a
// failed dial, read or write, or a connection the port-forward dropped.
// Not a TLS verification failure, a cancellation or a timeout, which with
// chart.PushTimeout is long already, nor any other error the client
// returns, every one of which is a net.Error.
func retryableNet(err error) bool {
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return true
	}
	var opErr *net.OpError
	return errors.As(err, &opErr) && !opErr.Timeout() && retryableGet(err)
}
