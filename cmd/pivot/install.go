package main

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"sync"

	"go.uber.org/zap"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"hyperspike.io/pivot/internal/chart"
	"hyperspike.io/pivot/internal/git"
	"hyperspike.io/pivot/internal/kubernetes"
)

// installer adds components to the infra repo and installs them from their
// charts, rendered with the values it commits: what Argo CD renders once it
// takes over, so its first sync has nothing to change.
type installer struct {
	log    *zap.SugaredLogger
	k8s    *kubernetes.K8s
	repo   *git.Spool
	charts map[string]*chart.Chart
	dryRun bool
	// watch times the installs; nil times nothing.
	watch *stopwatch
	// applyJob, if set, is what a job runs instead of apply: for tests.
	applyJob func(ctx context.Context, name string, r chart.Release, values []byte) error

	// jobs are the installs start began, for waitAll.
	jobs []*job
	// failed is closed when the first of them fails, with failure its
	// error, so whatever waits on any job stops at once.
	failOnce sync.Once
	failed   chan struct{}
	failure  error
}

// job is a chart start installs in the background.
type job struct {
	in   *installer
	name string
	done chan struct{}
	err  error
}

// wait waits for j's install, or for any other job of its installer to
// fail first, and returns that error. A nil job is done.
func (j *job) wait() error {
	if j == nil {
		return nil
	}
	select {
	case <-j.done:
		return j.err
	case <-j.in.failed:
		return j.in.failure
	}
}

// start commits the directory of name, a component, with values, as
// install does, and applies its chart in the background once the jobs in
// after are done. Only the apply runs in the background: the infra repo is
// written from one goroutine, in the order the components are started.
func (in *installer) start(ctx context.Context, name string, values []byte, after ...*job) (*job, error) {
	r, ok := chart.Releases[name]
	if !ok {
		return nil, fmt.Errorf("%s has no release", name)
	}
	if err := in.repo.AddComponent(r.Name, r.Namespace, r.NamespaceLabels, values); err != nil {
		return nil, fmt.Errorf("adding %s to the repo: %w", r.Name, err)
	}
	return in.startApply(ctx, name, r, values, after...), nil
}

// startApply applies the chart of name, as apply does, in the background
// once the jobs in after are done.
func (in *installer) startApply(ctx context.Context, name string, r chart.Release, values []byte, after ...*job) *job {
	if in.failed == nil {
		in.failed = make(chan struct{})
	}
	j := &job{in: in, name: name, done: make(chan struct{})}
	in.jobs = append(in.jobs, j)
	go func() {
		defer close(j.done)
		for _, a := range after {
			if err := a.wait(); err != nil {
				j.err = fmt.Errorf("%s: not installed: %w", name, err)
				return
			}
		}
		in.log.Infow("installing", "component", name)
		apply := in.apply
		if in.applyJob != nil {
			apply = in.applyJob
		}
		j.err = in.timed(name, func() error { return apply(ctx, name, r, values) })
		if j.err != nil {
			j.err = fmt.Errorf("installing %s: %w", name, j.err)
			in.failOnce.Do(func() {
				in.failure = j.err
				close(in.failed)
			})
		}
	}()
	return j
}

// waitAll waits for every job start began and returns their errors.
func (in *installer) waitAll() error {
	errs := make([]error, 0, len(in.jobs))
	for _, j := range in.jobs {
		<-j.done
		errs = append(errs, j.err)
	}
	return errors.Join(errs...)
}

// timed runs fn as the phase name of in's stopwatch.
func (in *installer) timed(name string, fn func() error) error {
	if in.watch == nil {
		return fn()
	}
	return in.watch.time(name, fn)
}

// install commits the directory of name, a component, with values, then
// renders its chart with them and applies it. The chart is rendered for the
// cluster's APIs as they are now, with the CRDs of the components installed
// before it, as Argo CD will render it. A dry run skips a chart that wasn't
// pulled.
func (in *installer) install(ctx context.Context, name string, values []byte) error {
	r, ok := chart.Releases[name]
	if !ok {
		return fmt.Errorf("%s has no release", name)
	}
	if err := in.repo.AddComponent(r.Name, r.Namespace, r.NamespaceLabels, values); err != nil {
		return fmt.Errorf("adding %s to the repo: %w", r.Name, err)
	}
	return in.timed(name, func() error { return in.apply(ctx, name, r, values) })
}

// apply renders the chart of name, whose directory is committed, and applies
// it as r.
func (in *installer) apply(ctx context.Context, name string, r chart.Release, values []byte) error {
	c, ok := in.charts[name]
	if !ok {
		if in.dryRun {
			in.log.Warnw("dry run: no chart pulled, so it isn't rendered", "component", name)
			return nil
		}
		return fmt.Errorf("%s: no chart pulled", name)
	}
	kubeVersion, apiVersions, err := in.k8s.Server()
	if err != nil {
		return fmt.Errorf("reading the cluster's version and APIs for %s: %w", name, err)
	}
	cluster := chart.Cluster{KubeVersion: kubeVersion, APIVersions: apiVersions}
	m, err := c.Render(ctx, r, cluster, values)
	if err != nil {
		return err
	}
	// The namespace first, as the directory's kustomization has it: the
	// charts don't create their own.
	metadata := map[string]interface{}{"name": r.Namespace}
	if len(r.NamespaceLabels) > 0 {
		labels := map[string]interface{}{}
		for k, v := range r.NamespaceLabels {
			labels[k] = v
		}
		metadata["labels"] = labels
	}
	ns := []*unstructured.Unstructured{{Object: map[string]interface{}{
		"apiVersion": "v1",
		"kind":       "Namespace",
		"metadata":   metadata,
	}}}
	return in.k8s.ApplyRelease(r.Namespace, ns, m.PreInstall, m.Objects, m.PostInstall)
}

// startRelease starts installing name with pivot's values for it.
func startRelease(ctx context.Context, in *installer, name string) (*job, error) {
	values, err := chart.Releases[name].Values()
	if err != nil {
		return nil, fmt.Errorf("reading the values of %s: %w", name, err)
	}
	return in.start(ctx, name, values)
}

// installCrucible makes the cluster a crucible hub: the argocd-agent CA,
// an intermediate of the pivot CA committed with Argo CD's directory, then
// argocd-agent's principal, which workload clusters' agents reach at
// agentHost, then crucible-operator, which issues each agent a certificate
// from the CA. Argo CD, cert-manager and the pivot CA must be installed.
func installCrucible(ctx context.Context, in *installer, agentHost string) error {
	if err := in.k8s.CreateAgentCA(); err != nil {
		return fmt.Errorf("issuing the argocd-agent CA: %w", err)
	}
	ca, err := in.k8s.AgentCAYAML()
	if err != nil {
		return err
	}
	argo := chart.Releases[chart.ArgoCD].Name
	if err := in.repo.AddToKustomization(argo, kubernetes.AgentCAName+".yaml", "resources", ca); err != nil {
		return fmt.Errorf("adding the argocd-agent CA to the repo: %w", err)
	}
	if err := installPrincipal(ctx, in, agentHost); err != nil {
		return err
	}
	values, err := chart.Releases[chart.Crucible].Values()
	if err != nil {
		return err
	}
	return in.install(ctx, chart.Crucible, values)
}

// startExternalDNS starts installing external-dns, which publishes the
// Ingresses' hosts with d's provider, marking its records as owner's. Its
// credentials go in its namespace's DNSCredentials Secret, which isn't
// committed, before it starts.
func startExternalDNS(ctx context.Context, in *installer, d *kubernetes.DNS, owner string) (*job, error) {
	r := chart.Releases[chart.ExternalDNS]
	if err := in.k8s.CreateNamespace(r.Namespace); err != nil {
		return nil, fmt.Errorf("creating %s's namespace: %w", r.Name, err)
	}
	if err := in.k8s.CreateDNSCredentials(r.Namespace, d); err != nil {
		return nil, fmt.Errorf("storing %s's credentials: %w", r.Name, err)
	}
	values, err := r.ValuesWith(kubernetes.ExternalDNSSettings(d, owner, in.k8s.Gateway() != nil))
	if err != nil {
		return nil, err
	}
	return in.start(ctx, chart.ExternalDNS, values)
}

// installPrincipal installs argocd-agent's principal in Argo CD's namespace,
// with its certificates, for agents that reach it at agentHost.
func installPrincipal(ctx context.Context, in *installer, agentHost string) error {
	if err := in.k8s.CreatePrincipal(agentHost); err != nil {
		return fmt.Errorf("setting up argocd-agent's principal: %w", err)
	}
	objects, err := in.k8s.PrincipalYAML()
	if err != nil {
		return err
	}
	r := chart.Releases[chart.ArgoCDAgent]
	values, err := r.Values()
	if err != nil {
		return err
	}
	if err := in.repo.AddSharedComponent(r.Name, r.Namespace, values, kubernetes.PrincipalFile, objects); err != nil {
		return fmt.Errorf("adding %s to the repo: %w", r.Name, err)
	}
	return in.apply(ctx, chart.ArgoCDAgent, r, values)
}

// argoValues are the values Argo CD is installed with: pivot's, and the
// settings it generates for the cluster.
func argoValues(s kubernetes.ArgoSettings) ([]byte, error) {
	settings, err := s.Values()
	if err != nil {
		return nil, err
	}
	return chart.Releases[chart.ArgoCD].ValuesWith(settings)
}

// componentNames returns the names of charts' components, sorted.
func componentNames(charts map[string]*chart.Chart) []string {
	names := make([]string, 0, len(charts))
	for name := range charts {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// sortedCharts returns charts in component name order.
func sortedCharts(charts map[string]*chart.Chart) []*chart.Chart {
	out := make([]*chart.Chart, 0, len(charts))
	for _, name := range componentNames(charts) {
		out = append(out, charts[name])
	}
	return out
}

// chartApps returns the Applications that install charts, in component
// name order, each pinned to the digest of the OCI artifact pivot pushes.
func chartApps(charts map[string]*chart.Chart) ([]kubernetes.ChartApp, error) {
	apps := make([]kubernetes.ChartApp, 0, len(charts))
	for _, name := range componentNames(charts) {
		c, r := charts[name], chart.Releases[name]
		a, err := c.Artifact()
		if err != nil {
			return nil, err
		}
		apps = append(apps, kubernetes.ChartApp{
			Name:      r.Name,
			Namespace: r.Namespace,
			Chart:     c.Name,
			Digest:    a.Digest.String(),
		})
	}
	return apps, nil
}
