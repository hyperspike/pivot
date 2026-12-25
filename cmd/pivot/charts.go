package main

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"sync"
	"time"

	"go.uber.org/zap"
	"oras.land/oras-go/v2/errdef"
	"oras.land/oras-go/v2/registry/remote/errcode"

	"hyperspike.io/pivot/internal/chart"
	"hyperspike.io/pivot/internal/git"
)

// componentVersions are v's releases, by the name the chart package calls
// each component. crucible, argocd-agent, external-dns, vault-operator,
// external-secrets, gatekeeper, argocd-image-updater and renovate-operator are there only if v installs them.
func componentVersions(v git.Versions) map[string]string {
	out := map[string]string{
		chart.ArgoCD:         v.ArgoCD,
		chart.CertManager:    v.CertManager,
		chart.CloudNativePG:  v.CNPG,
		chart.ValkeyOperator: v.ValkeyOperator,
		chart.ForgeOperator:  v.ForgeOperator,
	}
	if v.Crucible != "" {
		out[chart.Crucible] = v.Crucible
	}
	if v.ArgoCDAgent != "" {
		out[chart.ArgoCDAgent] = v.ArgoCDAgent
	}
	if v.ExternalDNS != "" {
		out[chart.ExternalDNS] = v.ExternalDNS
	}
	if v.VaultOperator != "" {
		out[chart.VaultOperator] = v.VaultOperator
	}
	if v.ExternalSecrets != "" {
		out[chart.ExternalSecrets] = v.ExternalSecrets
	}
	if v.Gatekeeper != "" {
		out[chart.Gatekeeper] = v.Gatekeeper
	}
	if v.ImageUpdater != "" {
		out[chart.ImageUpdater] = v.ImageUpdater
	}
	if v.RenovateOperator != "" {
		out[chart.RenovateOperator] = v.RenovateOperator
	}
	return out
}

// sameRelease reports whether a release tag and a chart's appVersion name
// the same release; some charts leave the "v" off.
func sameRelease(tag, appVersion string) bool {
	return strings.TrimPrefix(tag, "v") == strings.TrimPrefix(appVersion, "v")
}

// pinnedCharts returns the pins of the components installed at the release
// their pin is for, by component, and the names of the others, which pivot
// has no chart for.
func pinnedCharts(v git.Versions) (map[string]chart.Pin, []string) {
	pins := map[string]chart.Pin{}
	var unpinned []string
	for name, version := range componentVersions(v) {
		p, ok := chart.DefaultPins[name]
		if ok && sameRelease(version, p.ComponentRelease()) {
			pins[name] = p
		} else {
			unpinned = append(unpinned, name)
		}
	}
	sort.Strings(unpinned)
	return pins, unpinned
}

// pullPinned pulls and checks a pinned chart; a variable so tests can
// stand in for the upstream registries.
var pullPinned = chart.PullPinned

// pullTries bounds how many times pivot tries to fetch a chart from a
// registry that doesn't answer, or answers with a 429 or a 5xx.
const pullTries = 5

// pullCharts pulls and checks the charts of the components v installs at
// their pinned release, by component. Each component is installed from its
// chart (#164), so a component that has no chart pinned for its version, or
// whose chart can't be pulled, is an error, as is a chart that fails its
// check. All of them are reported, and the charts that were pulled are
// returned too, for a dry run to carry on with.
func pullCharts(ctx context.Context, log *zap.SugaredLogger, v git.Versions) (map[string]*chart.Chart, error) {
	var errs []error
	pins, unpinned := pinnedCharts(v)
	versions := componentVersions(v)
	for _, name := range unpinned {
		want := ""
		if p, ok := chart.DefaultPins[name]; ok {
			want = "; this pivot installs " + p.ComponentRelease()
		}
		errs = append(errs, fmt.Errorf("%s %s: %w%s", name, versions[name], errUnpinned, want))
	}
	charts, err := pullPins(ctx, log, pins)
	return charts, errors.Join(append(errs, err)...)
}

// pullPins pulls and checks the charts pins pin, by component. Every chart
// that couldn't be pulled or failed its check is reported, and the charts
// that were pulled are returned too.
func pullPins(ctx context.Context, log *zap.SugaredLogger, pins map[string]chart.Pin) (map[string]*chart.Chart, error) {
	sources, err := chart.Sources()
	if err != nil {
		return nil, err
	}
	var errs []error
	names := make([]string, 0, len(pins))
	for name := range pins {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		if _, ok := sources[name]; !ok {
			return nil, fmt.Errorf("chart %s is pinned but has no source", name)
		}
	}
	// pullWorkers at a time, in order. Each chart gets an even share of
	// the time left between the charts that haven't started, counted in
	// rounds of pullWorkers, so a registry that drops packets can't use up
	// the time of the charts after it.
	pulled := make([]*chart.Chart, len(names))
	failed := make([]error, len(names))
	sem := make(chan struct{}, pullWorkers)
	var wg sync.WaitGroup
	for i, name := range names {
		sem <- struct{}{}
		if ctx.Err() != nil {
			<-sem
			failed[i] = fmt.Errorf("ran out of time pulling the charts of %v: %w", names[i:], ctx.Err())
			break
		}
		rounds := (len(names) - i + pullWorkers - 1) / pullWorkers
		chartCtx, cancel := chartBudget(ctx, rounds)
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer func() { <-sem }()
			defer cancel()
			pulled[i], failed[i] = pullOne(chartCtx, log, name, sources[name], pins[name])
		}()
	}
	wg.Wait()
	charts := make(map[string]*chart.Chart, len(names))
	for i, name := range names {
		if failed[i] != nil {
			errs = append(errs, failed[i])
		}
		if pulled[i] != nil {
			charts[name] = pulled[i]
		}
	}
	return charts, errors.Join(errs...)
}

// pullWorkers is how many charts are pulled at once.
const pullWorkers = 4

// pullOne pulls and checks the chart of component name from src.
func pullOne(ctx context.Context, log *zap.SugaredLogger, name string, src chart.Source,
	pin chart.Pin) (*chart.Chart, error) {
	c, err := pullWithRetry(ctx, log, name, func() (*chart.Chart, error) {
		return pullPinned(ctx, src, pin)
	})
	if errors.Is(err, errUnreachable) {
		msg := "couldn't reach the chart's registry"
		switch {
		case misconfigured(err):
			msg = "pivot's connection to the chart's registry is set up wrong; " +
				"it got plain HTTP where it expected TLS: check HTTPS_PROXY"
		case refused(err):
			msg = "the chart's registry turned pivot away; " +
				"the network may block it, or the repository may have moved or gone private"
		case missing(err):
			msg = "the chart's registry doesn't have it; " +
				"the repository may have moved, or the version been deleted or retagged"
		}
		return nil, fmt.Errorf("chart %s from %s: %s: %w", name, src.Repository, msg, err)
	}
	if err != nil {
		return nil, err
	}
	a, err := c.Artifact()
	if err != nil {
		return nil, err
	}
	log.Infow("pulled and checked chart", "chart", c.Name, "version", c.Version,
		"archive", c.Digest, "signer", c.Signer, "manifest", a.Digest)
	return c, nil
}

// errUnpinned marks a component version this pivot pins no chart for.
var errUnpinned = errors.New("no chart is pinned for this version, so pivot can't install it")

// chartBudget returns a context for pulling one of the left charts, with
// an even share of the time ctx has left, so that a registry that drops
// packets can't use up the time of the charts after it.
func chartBudget(ctx context.Context, left int) (context.Context, context.CancelFunc) {
	deadline, ok := ctx.Deadline()
	if !ok || left < 1 {
		return context.WithCancel(ctx)
	}
	return context.WithTimeout(ctx, time.Until(deadline)/time.Duration(left))
}

// refused reports whether err is a registry answering 401 or 403.
func refused(err error) bool {
	var res *errcode.ErrorResponse
	return errors.As(err, &res) &&
		(res.StatusCode == http.StatusUnauthorized || res.StatusCode == http.StatusForbidden)
}

// missing reports whether err is a registry that doesn't have the chart:
// a 404 fetching it.
func missing(err error) bool {
	var fe *chart.FetchError
	if !errors.As(err, &fe) {
		return false
	}
	var res *errcode.ErrorResponse
	return errors.Is(err, errdef.ErrNotFound) ||
		errors.As(err, &res) && res.StatusCode == http.StatusNotFound
}

// errUnreachable marks a chart pivot couldn't fetch from its registry, as
// opposed to one that failed its check.
var errUnreachable = errors.New("the chart's registry couldn't be reached")

// pullWithRetry calls pull, retrying while the registry is unreachable,
// up to pullTries times, waiting longer each time, or until ctx is done.
// If the registry stays unreachable, or doesn't have the chart, or pivot's
// connection to it is misconfigured, neither of which is retried, the error
// wraps errUnreachable; any other error is returned as it is.
func pullWithRetry(ctx context.Context, log *zap.SugaredLogger, name string,
	pull func() (*chart.Chart, error)) (*chart.Chart, error) {
	var err error
	for try := 1; try <= pullTries; try++ {
		var c *chart.Chart
		if c, err = pull(); err == nil {
			return c, nil
		}
		if missing(err) || misconfigured(err) {
			break
		}
		if !unreachable(err) {
			return nil, err
		}
		if try == pullTries || ctx.Err() != nil {
			break
		}
		log.Warnw("chart pull failed", "chart", name, "error", err, "try", try, "of", pullTries)
		select {
		case <-ctx.Done():
		case <-time.After(pullBackoff(try)):
		}
		// Another try now would only fail on ctx, and hide why the last
		// one failed, such as a 403.
		if ctx.Err() != nil {
			break
		}
	}
	return nil, fmt.Errorf("%w: %w", errUnreachable, err)
}

// pullBackoff is how long to wait after the try'th failed pull: doubling
// from retryInterval, so that a registry rate-limiting pivot (a 429) gets
// longer to recover than the next few seconds. oras doesn't keep a 429's
// Retry-After, so pivot can't wait for exactly that long.
func pullBackoff(try int) time.Duration {
	return retryInterval << (try - 1)
}

// misconfigured reports whether err fetching a chart is pivot's own
// connection being set up wrong rather than the registry being down: plain
// HTTP where TLS was expected, such as an HTTPS_PROXY naming a plain HTTP
// proxy. Trying again won't fix it.
func misconfigured(err error) bool {
	var fe *chart.FetchError
	if !errors.As(err, &fe) {
		return false
	}
	var rh tls.RecordHeaderError
	return errors.Is(err, http.ErrSchemeMismatch) || errors.As(err, &rh)
}

// unreachable reports whether err means a registry couldn't be reached,
// is having trouble or turned pivot away: a 429 or a 5xx, a 401 or a 403
// (a public chart refused is a network that blocks it, not a bad chart), a
// transport error such as a dropped connection or a proxy refusing the
// CONNECT, or running out of time. Not a certificate that fails
// verification, which could be someone in the middle, nor a cancellation,
// nor anything about the chart itself. Reading the body, the transport's
// errors aren't url.Errors but net.OpErrors, such as a connection reset
// partway through a blob, so those count too, as does a body cut short by
// a connection closed partway through: the digest check that follows a
// full download still catches a chart that was tampered with. Only an
// error fetching the chart counts, a chart.FetchError: an error checking
// it, such as a cut-short signature, is the chart's.
func unreachable(err error) bool {
	var fe *chart.FetchError
	if !errors.As(err, &fe) {
		return false
	}
	var res *errcode.ErrorResponse
	if errors.As(err, &res) {
		switch code := res.StatusCode; {
		case code == http.StatusUnauthorized, code == http.StatusForbidden,
			code == http.StatusTooManyRequests, code >= 500:
			return true
		}
		return false
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	var urlErr *url.Error
	if errors.As(err, &urlErr) {
		return urlErr.Timeout() || !errors.Is(err, context.Canceled) && retryableGet(err)
	}
	var opErr *net.OpError
	if errors.As(err, &opErr) {
		return opErr.Timeout() || !errors.Is(err, context.Canceled) && retryableGet(err)
	}
	return errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF)
}

// pushCharts pushes charts to forge, retrying while the forge comes up.
// The first is pushed alone: it waits out the forge's user and org being
// made, and finds a forge with no package registry. The rest are pushed
// pushWorkers at a time. A chart that fails doesn't keep the rest from
// being pushed: the errors are joined, in charts' order. Once ctx is done,
// or the forge has no package registry, the charts left aren't tried.
func pushCharts(ctx context.Context, log *zap.SugaredLogger, forge chart.Forge, charts []*chart.Chart) error {
	if len(charts) == 0 {
		return nil
	}
	errs := make([]error, len(charts))
	errs[0] = pushOne(ctx, log, forge, charts[0])
	if errors.Is(errs[0], errNoRegistry) {
		for i, c := range charts[1:] {
			errs[i+1] = fmt.Errorf("chart %s: not pushed: %w", c.Name, errNoRegistry)
		}
		return errors.Join(errs...)
	}
	var mu sync.Mutex
	var stop error
	sem := make(chan struct{}, pushWorkers)
	var wg sync.WaitGroup
	for i, c := range charts[1:] {
		sem <- struct{}{}
		mu.Lock()
		if stop == nil {
			stop = ctx.Err()
		}
		s := stop
		mu.Unlock()
		if s != nil {
			<-sem
			errs[i+1] = fmt.Errorf("chart %s: not pushed: %w", c.Name, s)
			continue
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer func() { <-sem }()
			err := pushOne(ctx, log, forge, c)
			if errors.Is(err, errNoRegistry) {
				mu.Lock()
				stop = errNoRegistry
				mu.Unlock()
			}
			errs[i+1] = err
		}()
	}
	wg.Wait()
	return errors.Join(errs...)
}

// pushWorkers is how many charts are pushed to the forge at once.
const pushWorkers = 4

// pushOne pushes c to forge, retrying while the forge comes up.
func pushOne(ctx context.Context, log *zap.SugaredLogger, forge chart.Forge, c *chart.Chart) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("chart %s: not pushed: %w", c.Name, err)
	}
	repo, err := forge.Repository(c.Name)
	if err != nil {
		return fmt.Errorf("chart %s: %w", c.Name, err)
	}
	err = retryForge(ctx, log, c.Name, func() error {
		desc, err := chart.Push(ctx, repo, c)
		if err == nil {
			log.Infow("pushed chart to the forge", "chart", c.Name, "version", c.Version,
				"repository", forge.Host+"/"+forge.Owner+"/"+c.Name, "manifest", desc.Digest)
		}
		return err
	})
	if err != nil {
		return fmt.Errorf("chart %s: %w", c.Name, err)
	}
	return nil
}

// errNoRegistry marks a forge whose package registry kept answering 404.
var errNoRegistry = errors.New("the forge's package registry isn't there; are packages enabled?")

// notFoundRetries bounds how many pushes in a row may get a 404. Right
// after the forge comes up its org may not exist yet; well after, the
// forge has no package registry.
const notFoundRetries = 10

// retryForge calls fn, which pushes the chart name, retrying errors the forge may stop returning:
// connection errors, and a 404, a 429 or a 5xx from the registry, until
// ctx is done. A 401 or a 403 is retried only authRetries times in a row,
// as with pushes: right after the forge comes up its user may not exist
// yet. A 404 is retried only notFoundRetries times in a row.
func retryForge(ctx context.Context, log *zap.SugaredLogger, name string, fn func() error) error {
	authFailures, notFound := 0, 0
	var err error
	for try := 1; try <= retries; try++ {
		if ctxErr := ctx.Err(); ctxErr != nil {
			if err == nil {
				return ctxErr
			}
			return fmt.Errorf("%w (last try: %w)", ctxErr, err)
		}
		if err = fn(); err == nil {
			return nil
		}
		var res *errcode.ErrorResponse
		switch {
		case errors.As(err, &res):
			switch code := res.StatusCode; {
			case code == http.StatusUnauthorized || code == http.StatusForbidden:
				notFound = 0
				if authFailures++; authFailures >= authRetries {
					return fmt.Errorf("%w (%d tries in a row; is the password right?)", err, authFailures)
				}
			case code == http.StatusNotFound:
				authFailures = 0
				if notFound++; notFound >= notFoundRetries {
					return fmt.Errorf("%w: %w (%d tries in a row)", errNoRegistry, err, notFound)
				}
			case code == http.StatusTooManyRequests, code >= 500:
				authFailures, notFound = 0, 0
			default:
				return err
			}
		case retryableNet(err):
			authFailures, notFound = 0, 0
		default:
			return err
		}
		log.Warnw("chart push failed", "chart", name, "error", err, "try", try, "of", retries)
		if try < retries {
			select {
			case <-ctx.Done():
			case <-time.After(retryInterval):
			}
		}
	}
	return err
}

// retryableNet reports whether err is a network error a retry may fix: a
// failed dial, read or write, or a connection the port-forward dropped,
// such as the transport's "server closed idle connection". Not a TLS
// verification failure, a cancellation or a timeout, which with
// chart.PushTimeout is long already, nor a token realm that isn't a URL.
func retryableNet(err error) bool {
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return true
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, chart.ErrBadRealm) {
		return false
	}
	var urlErr *url.Error
	if errors.As(err, &urlErr) {
		return !urlErr.Timeout() && retryableGet(err)
	}
	var opErr *net.OpError
	return errors.As(err, &opErr) && !opErr.Timeout() && retryableGet(err)
}
