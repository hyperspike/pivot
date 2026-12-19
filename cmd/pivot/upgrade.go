package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/Masterminds/semver/v3"
	"github.com/spf13/cobra"
	"github.com/spf13/viper"
	"go.uber.org/zap"
	"k8s.io/cli-runtime/pkg/genericiooptions"
	"sigs.k8s.io/yaml"

	"hyperspike.io/pivot/internal/chart"
	"hyperspike.io/pivot/internal/git"
	"hyperspike.io/pivot/internal/kubernetes"
	"hyperspike.io/pivot/internal/proxy"
)

var upgradeCmd = &cobra.Command{
	Use:   "upgrade [component...]",
	Short: "upgrade the components in an infra repo to the charts this pivot pins",
	Long: `pivot upgrade moves the components of an infra repo that pivot run made to
the releases this pivot pins: by default all of them, or the ones named
(argo-cd, cert-manager, cloudnative-pg, valkey-operator, forge-operator).

For each component whose chart differs from the one the repo pins, it pulls
the new chart and checks it, as pivot run does, renders it with the repo's
values.yaml, and pushes it to the forge's package registry. Then, on a new
branch, it commits the chart's new digest to init/init.yaml, adds any
cluster-scoped kinds or namespaces the new chart needs to the pivot
AppProject, and updates the version in README.md: a commit per component.

It never changes what's running. Pushing a chart changes nothing, since Argo
CD pulls charts by the digest in git. Review the branch, push it, and merge it
through a pull request with a merge commit or a squash, which Gitea signs;
Argo CD rolls it out once it's merged.

It works from main, which must have everything the forge's main has, as of
the last fetch: pull it first. When it's done, main is checked out again.

A component whose README lists the release this pivot pins, or no release,
but whose chart differs, is only upgraded when it's named: pivot can't tell
which chart is newer.

--dry-run only reports what would change: it doesn't push or commit, and
renders for Kubernetes ` + kubernetes.DryRunKubeVersion + ` without asking the cluster.`,
	Run: func(cmd *cobra.Command, args []string) {
		ctx := context.TODO()
		log := getLogger(cmd)
		dryRun, _ := cmd.Flags().GetBool("dry-run")
		dir, _ := cmd.Flags().GetString("dir")
		branch, _ := cmd.Flags().GetString("branch")
		if err := upgrade(ctx, log, cmd.OutOrStdout(), upgradeOptions{
			dir:          dir,
			branch:       branch,
			components:   args,
			dryRun:       dryRun,
			kubeContext:  viper.GetString("PIVOT_CONTEXT"),
			namespace:    flagOrEnv(cmd, "namespace", "PIVOT_NAMESPACE"),
			user:         flagOrEnv(cmd, "user", "PIVOT_USER"),
			passwordFile: cmd.Flag("password-file").Value.String(),
		}); err != nil {
			log.Fatalw("pivot upgrade failed", "error", err)
		}
	},
}

type upgradeOptions struct {
	dir, branch  string
	components   []string
	dryRun       bool
	kubeContext  string
	namespace    string
	user         string
	passwordFile string
}

// forwardReadyTimeout bounds the wait for the port-forward to Gitea.
const forwardReadyTimeout = time.Minute

// localRemote is the infra repo's remote for the forge, as pivot run adds it.
const localRemote = "local"

// componentRepos are the GitHub repos the components are released from, as
// the infra repo's README links them.
var componentRepos = map[string]string{
	chart.ArgoCD:         "argoproj/argo-cd",
	chart.CertManager:    "cert-manager/cert-manager",
	chart.CloudNativePG:  "cloudnative-pg/cloudnative-pg",
	chart.ValkeyOperator: "hyperspike/valkey-operator",
	chart.ForgeOperator:  "hyperspike/forge-operator",
	chart.Crucible:       "hyperspike/crucible",
	chart.ArgoCDAgent:    "argoproj-labs/argocd-agent",
}

// componentByName returns the component a name on the command line names:
// the component's own name, such as argo-cd, or its directory, argocd.
func componentByName(name string) (string, bool) {
	for component, r := range chart.Releases {
		if name == component || name == r.Name {
			return component, true
		}
	}
	return "", false
}

// plannedUpgrade is a component whose chart pivot upgrade changes.
type plannedUpgrade struct {
	component string
	release   chart.Release
	from      git.ChartElement
	chart     *chart.Chart
	digest    string
	tag       string
	// current is the release the repo has, from its README, if it says.
	current string
	// allow is what the AppProject is missing for the new chart.
	allow git.Allowed
}

func upgrade(ctx context.Context, log *zap.SugaredLogger, out io.Writer, o upgradeOptions) error {
	repo, err := git.OpenRepo(ctx, log, o.dir)
	if err != nil {
		return err
	}
	if err := readyToUpgrade(repo, o); err != nil {
		return err
	}
	initYAML, err := repo.ReadFile(git.InitFile)
	if err != nil {
		return err
	}
	elements, err := git.ChartElements(initYAML, kubernetes.ChartsAppSet)
	if errors.Is(err, git.ErrNoCharts) {
		return fmt.Errorf("%w. It was bootstrapped before pivot installed components from their charts, "+
			"and pivot upgrade can't move it; see \"Repos with vendored manifests\" in docs/upgrading.md", err)
	}
	if err != nil {
		return err
	}
	// The versions the repo installs, as far as its README says: pivot
	// run lists them there, and pivot upgrade keeps them current.
	readme, err := repo.ReadFile("README.md")
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	byPath := map[string]git.ChartElement{}
	for _, e := range elements {
		byPath[e.Path] = e
	}

	wanted, err := selectComponents(o.components)
	if err != nil {
		return err
	}
	pins := map[string]chart.Pin{}
	for _, name := range wanted {
		if _, ok := byPath[chart.Releases[name].Name]; !ok {
			printf(out, "%s: not in the %s ApplicationSet, so not upgraded\n", name, kubernetes.ChartsAppSet)
			continue
		}
		pins[name] = chart.DefaultPins[name]
	}
	pullCtx, cancel := context.WithTimeout(ctx, chartPullTimeout)
	charts, err := pullPins(pullCtx, log, pins)
	cancel()
	if err != nil {
		return fmt.Errorf("pulling the charts: %w", err)
	}

	named := map[string]bool{}
	if len(o.components) > 0 {
		for _, name := range wanted {
			named[name] = true
		}
	}
	plan, err := planUpgrades(out, charts, byPath, readme, named)
	if err != nil {
		return err
	}
	if len(plan) == 0 {
		printf(out, "Nothing to upgrade.\n")
		return nil
	}

	var k8s *kubernetes.K8s
	k8s, err = kubernetes.NewK8s(ctx, log, o.kubeContext, o.namespace, o.dryRun)
	if err != nil {
		return err
	}
	kubeVersion, apis, err := k8s.Server()
	if err != nil {
		return fmt.Errorf("reading the cluster's version and APIs: %w", err)
	}
	cluster := chart.Cluster{KubeVersion: kubeVersion, APIVersions: apis}
	project := initYAML
	for _, p := range plan {
		// The digest is edited as text, so check now, before anything is
		// pushed, that it can be.
		if _, err := git.SetDigest(initYAML, p.from.Digest, p.digest); err != nil {
			return fmt.Errorf("%s: %w", p.component, err)
		}
		values, err := repo.ReadFile(filepath.Join(p.release.Name, git.ValuesFile))
		if err != nil {
			return err
		}
		if drifted(p.release, values) {
			printf(out, "%s: %s/%s differs from this pivot's defaults (internal/chart/values/%s.yaml), "+
				"from your edits or a change in pivot; it's left as it is, so compare them\n",
				p.component, p.release.Name, git.ValuesFile, p.release.Name)
		}
		// Rendered with the repo's values, as Argo CD will: a chart that
		// needs other values fails here, not in Argo CD.
		m, err := p.chart.Render(ctx, p.release, cluster, values)
		if err != nil {
			return fmt.Errorf("%s: %w; change %s/%s for the new chart, commit it and run pivot upgrade again",
				p.component, err, p.release.Name, git.ValuesFile)
		}
		kinds, namespaces := k8s.Footprint(p.release.Namespace, m.PreInstall, m.Objects, m.PostInstall, m.UpgradeOnly)
		want := git.Allowed{Namespaces: namespaces}
		for _, gk := range kinds {
			want.Kinds = append(want.Kinds, git.GroupKind{Group: gk.Group, Kind: gk.Kind})
		}
		// Against the AppProject as the earlier components leave it, so
		// each kind is added once, by the first component that needs it.
		if project, p.allow, err = git.AllowInProject(project, kubernetes.Project, want); err != nil {
			return err
		}
		from := p.current
		if from == "" {
			from = shortDigest(p.from.Digest)
		}
		printf(out, "%s: %s → %s (chart %s)%s\n", p.component, from, p.tag, p.chart.Version,
			describeAllow(p.allow))
	}
	if o.dryRun {
		printf(out, "Dry run: nothing pushed or committed.\n")
		return nil
	}

	if err := pushUpgrades(ctx, log, k8s, o, plan); err != nil {
		return err
	}
	if err := commitUpgrades(repo, o.branch, plan); err != nil {
		return err
	}
	printf(out, `
Committed to branch %s in %s/. Review it, then push it and open a pull request:

  pivot proxy &
  git -C %s push local %s
  # open a pull request at https://localhost:3000/infra/infra

Merge it with a merge commit or a squash, not a fast-forward or rebase: Argo CD
only syncs a signed commit at the head of main, and Gitea signs the commit it
makes, not these.

Argo CD syncs init first, which updates the charts ApplicationSet, then each component.
`, o.branch, o.dir, o.dir, o.branch)
	return nil
}

// readyToUpgrade returns an error unless repo can take an upgrade: it has
// nothing uncommitted, is on a main with what the forge's main has, and,
// unless it's a dry run, has no branch o.branch yet. It runs before
// anything is pulled or pushed, so a refusal costs nothing.
func readyToUpgrade(repo *git.Spool, o upgradeOptions) error {
	if err := repo.Clean(); err != nil {
		return fmt.Errorf("%w; commit or stash them first", err)
	}
	// The branch starts from HEAD, so HEAD must be what the forge merged.
	switch err := repo.OnMain(localRemote); {
	case errors.Is(err, git.ErrNotOnMain):
		return fmt.Errorf("%w; check out main first, then pull it from the forge", err)
	case errors.Is(err, git.ErrBehind):
		return fmt.Errorf("%w; pull it first, with pivot proxy running: git -C %s pull local main", err, o.dir)
	case err != nil:
		return err
	}
	if !o.dryRun {
		if err := repo.CanBranch(o.branch); err != nil {
			return branchError(err)
		}
	}
	return nil
}

// planUpgrades returns the components whose pulled chart differs from the
// one the repo pins, by its charts ApplicationSet's elements, byPath, and
// reports those it leaves: up to date, newer in the repo's README, or at
// the same release but with another chart, unless named on the command line.
func planUpgrades(out io.Writer, charts map[string]*chart.Chart, byPath map[string]git.ChartElement,
	readme []byte, named map[string]bool) ([]*plannedUpgrade, error) {
	var plan []*plannedUpgrade
	for _, name := range componentNames(charts) {
		c, r := charts[name], chart.Releases[name]
		a, err := c.Artifact()
		if err != nil {
			return nil, err
		}
		from := byPath[r.Name]
		// Argo CD installs into the element's namespace, so render and
		// size up the chart for that one, should it differ from pivot's.
		if from.Namespace != "" {
			r.Namespace = from.Namespace
		}
		if from.Digest == a.Digest.String() {
			printf(out, "%s: up to date, chart %s\n", name, c.Version)
			continue
		}
		tag := componentVersions(git.DefaultVersions)[name]
		current, _ := git.ReadmeVersion(readme, componentRepos[name])
		if newer(current, tag) {
			printf(out, "%s: the repo has %s, newer than this pivot's %s; not downgraded\n", name, current, tag)
			continue
		}
		// No release in the README, as when its row was edited, so the
		// repo's chart could be newer: only on request.
		if current == "" && !named[name] {
			printf(out, "%s: the README doesn't say which release the repo has, so its chart could be newer "+
				"than this pivot's %s; name %s to replace it with this pivot's\n", name, c.Version, name)
			continue
		}
		// The same release with another chart: either could be the newer
		// chart, as when one was pushed by hand, so only on request.
		if current != "" && sameRelease(current, tag) && !named[name] {
			printf(out, "%s: the repo has %s, as this pivot does, but another chart than its %s; "+
				"name %s to replace it with this pivot's\n", name, current, c.Version, name)
			continue
		}
		plan = append(plan, &plannedUpgrade{
			component: name, release: r, from: from, chart: c,
			digest: a.Digest.String(), tag: tag, current: current,
		})
	}
	return plan, nil
}

// printf writes to out, pivot upgrade's report; a report that can't be
// written doesn't stop it.
func printf(out io.Writer, format string, a ...interface{}) {
	_, _ = fmt.Fprintf(out, format, a...)
}

// selectComponents returns the components names names, sorted, or every
// component if there are none.
func selectComponents(names []string) ([]string, error) {
	set := map[string]bool{}
	if len(names) == 0 {
		for name := range chart.DefaultPins {
			set[name] = true
		}
	}
	for _, n := range names {
		c, ok := componentByName(n)
		if !ok {
			known := make([]string, 0, len(chart.Releases))
			for name := range chart.Releases {
				known = append(known, name)
			}
			sort.Strings(known)
			return nil, fmt.Errorf("unknown component %q; want one of %s", n, strings.Join(known, ", "))
		}
		set[c] = true
	}
	out := make([]string, 0, len(set))
	for name := range set {
		out = append(out, name)
	}
	sort.Strings(out)
	return out, nil
}

// newer reports whether release a is newer than b. Either can lack the
// leading "v"; a release that isn't semver is never newer.
func newer(a, b string) bool {
	va, err := semver.NewVersion(a)
	if err != nil {
		return false
	}
	vb, err := semver.NewVersion(b)
	if err != nil {
		return false
	}
	return va.GreaterThan(vb)
}

// shortDigest shortens a digest to its algorithm and 12 hex digits.
func shortDigest(d string) string {
	if i := strings.IndexByte(d, ':'); i >= 0 && len(d) > i+13 {
		return d[:i+13]
	}
	return d
}

// describeAllow says what's added to the AppProject, if anything.
func describeAllow(a git.Allowed) string {
	if a.Empty() {
		return ""
	}
	var parts []string
	for _, gk := range a.Kinds {
		kind := gk.Kind
		if gk.Group != "" {
			kind += "." + gk.Group
		}
		parts = append(parts, kind)
	}
	parts = append(parts, a.Namespaces...)
	return "; the pivot AppProject now allows " + strings.Join(parts, ", ")
}

// drifted reports whether the values committed for r differ from this
// pivot's: pivot's own values, then, for Argo CD, the settings pivot run
// generated for the cluster, exactly as it writes them.
func drifted(r chart.Release, committed []byte) bool {
	base, err := r.Values()
	if err != nil {
		return true
	}
	if bytes.Equal(committed, base) {
		return false
	}
	// By name: planUpgrades sets r's namespace to its element's.
	if r.Name != chart.Releases[chart.ArgoCD].Name {
		return true
	}
	prefix, err := r.SettingsPrefix()
	if err != nil || !bytes.HasPrefix(committed, prefix) {
		return true
	}
	// What follows the comment must be settings pivot generates, as
	// ValuesWith writes them: a key pivot doesn't generate, at any depth,
	// is drift too. Their values are the cluster's, so they can be anything.
	settings := map[string]interface{}{}
	if err := yaml.Unmarshal(committed[len(prefix):], &settings); err != nil {
		return true
	}
	// Every setting pivot can generate: the CA, the keys and Agents are optional.
	generated, err := kubernetes.ArgoSettings{CA: []byte("-"), Keys: []kubernetes.GPGKey{{}}, Agents: true}.Values()
	if err != nil || !generatedKeys(settings, generated, "") {
		return true
	}
	regenerated, err := r.ValuesWith(settings)
	return err != nil || !bytes.Equal(committed, regenerated)
}

// argoKeyedByCluster are the Argo CD settings whose keys come from the
// cluster, Gitea's hosts and the signing keys' IDs, not from pivot.
var argoKeyedByCluster = map[string]bool{
	"configs.tls.certificates": true,
	"configs.gpg.keys":         true,
}

// generatedKeys reports whether every key in have, at every depth, is one
// pivot generates, as want has it; at is have's path in the values.
func generatedKeys(have, want map[string]interface{}, at string) bool {
	for k, v := range have {
		w, ok := want[k]
		if !ok {
			return false
		}
		p := strings.TrimPrefix(at+"."+k, ".")
		hm, hasMap := v.(map[string]interface{})
		wm, wantsMap := w.(map[string]interface{})
		switch {
		case hasMap != wantsMap:
			return false
		case !hasMap || argoKeyedByCluster[p]:
			continue
		case !generatedKeys(hm, wm, p):
			return false
		}
	}
	return true
}

// pushUpgrades pushes the new charts to the forge through a port-forward,
// as the admin user, trusting only the pivot CA.
func pushUpgrades(ctx context.Context, log *zap.SugaredLogger, k8s *kubernetes.K8s,
	o upgradeOptions, plan []*plannedUpgrade) error {
	pass, err := upgradePassword(k8s, o.passwordFile, o.user)
	if err != nil {
		return err
	}
	ca, err := k8s.CA()
	if err != nil {
		return fmt.Errorf("reading the pivot CA: %w", err)
	}
	client, err := caClient(ca)
	if err != nil {
		return err
	}
	if _, err := k8s.FindForge(); err != nil {
		return fmt.Errorf("finding the forge to push the charts to: %w", err)
	}
	// ForwardPorts waits minutes for a pod that isn't Running; this
	// bounds that wait, and only that: the forward stops with the stop
	// channel.
	readyCtx, cancel := context.WithTimeout(ctx, forwardReadyTimeout)
	defer cancel()
	forwarder, err := proxy.NewForwarder(readyCtx, log, o.kubeContext)
	if err != nil {
		return err
	}
	// Not client-go's "Forwarding from" and "Handling connection" lines,
	// which would land in the report.
	forwarder.IOStreams = &genericiooptions.IOStreams{Out: io.Discard, ErrOut: os.Stderr}
	forwardErr := make(chan error, 1)
	// Local port 0, which the forward picks itself, not 3000, which pivot
	// proxy may be holding.
	go func() { forwardErr <- forwarder.ForwardPorts(k8s.ForgePod(), k8s.Namespace(), ":3000") }()
	defer close(forwarder.StopChannel)
	select {
	case err := <-forwardErr:
		if err == nil {
			err = errors.New("it ended before it was ready")
		}
		return fmt.Errorf("forwarding a port to Gitea: %w", err)
	case <-forwarder.ReadyChannel:
	case <-readyCtx.Done():
		return fmt.Errorf("forwarding a port to Gitea: %w", readyCtx.Err())
	}
	port, err := forwarder.LocalPort()
	if err != nil {
		return fmt.Errorf("forwarding a port to Gitea: %w", err)
	}
	host := fmt.Sprintf("localhost:%d", port)
	if err := waitHealthy(client, "https://"+host+"/api/healthz"); err != nil {
		return fmt.Errorf("gitea isn't healthy: %w", err)
	}
	forge := chart.Forge{
		Host:     host,
		Owner:    kubernetes.ChartsOwner,
		Client:   client,
		Username: o.user,
		Password: pass,
	}
	charts := make([]*chart.Chart, 0, len(plan))
	for _, p := range plan {
		charts = append(charts, p.chart)
	}
	pushCtx, cancel := context.WithTimeout(ctx, chartPushTimeout)
	defer cancel()
	if err := pushCharts(pushCtx, log, forge, charts); err != nil {
		return fmt.Errorf("pushing the charts to the forge; nothing is committed: %w", err)
	}
	return nil
}

// upgradePassword is the admin's password: from passwordFile ("-" for
// stdin), PIVOT_PASSWD if it isn't empty, or else the Secret pivot run
// keeps it in. An empty PIVOT_PASSWD counts as unset, as it does for
// pivot run.
func upgradePassword(k8s *kubernetes.K8s, passwordFile, user string) (string, error) {
	// readPassword trims the line end, and would generate a password for
	// a PIVOT_PASSWD of only that, so such a value counts as unset too.
	if passwordFile != "" || strings.TrimRight(os.Getenv("PIVOT_PASSWD"), "\r\n") != "" {
		return readPassword(passwordFile)
	}
	pass, err := k8s.GetPivotPassword(user)
	if err != nil {
		return "", fmt.Errorf("reading %s's password from the cluster; pass --password-file: %w", user, err)
	}
	return pass, nil
}

// commitUpgrades commits each upgrade to a new branch: its digest, what the
// AppProject must allow for it, and its version in the README. It checks
// main out again when it's done, or fails; if it fails, it deletes the
// branch too, so a run that fixes the cause can make it again.
func commitUpgrades(repo *git.Spool, branch string, plan []*plannedUpgrade) error {
	return onBranch(repo, branch, func() error { return commitPlan(repo, plan) })
}

// onBranch runs commit on a new branch, then checks main out again. If
// commit fails, it deletes the branch.
func onBranch(repo *git.Spool, branch string, commit func() error) (err error) {
	if err := repo.NewBranch(branch); err != nil {
		return branchError(err)
	}
	defer func() {
		cerr := repo.CheckoutMain()
		switch {
		case cerr != nil && err == nil:
			err = fmt.Errorf("checking main out again: %w", cerr)
		case cerr != nil:
			err = fmt.Errorf("%w; checking main out again also failed, so branch %s is left: %v", err, branch, cerr)
		case err != nil:
			if derr := repo.DeleteBranch(branch); derr != nil {
				err = fmt.Errorf("%w; deleting branch %s also failed: %v", err, branch, derr)
			}
		}
	}()
	return commit()
}

// commitPlan commits each of plan's upgrades to the branch that's checked out.
func commitPlan(repo *git.Spool, plan []*plannedUpgrade) error {
	for _, p := range plan {
		initYAML, err := repo.ReadFile(git.InitFile)
		if err != nil {
			return err
		}
		if initYAML, err = git.SetDigest(initYAML, p.from.Digest, p.digest); err != nil {
			return err
		}
		if initYAML, _, err = git.AllowInProject(initYAML, kubernetes.Project, p.allow); err != nil {
			return err
		}
		files := map[string][]byte{git.InitFile: initYAML}
		if readme, err := repo.ReadFile("README.md"); err == nil {
			if updated, ok := git.SetReadmeVersion(readme, componentRepos[p.component], p.tag); ok {
				files["README.md"] = updated
			}
		}
		msg := fmt.Sprintf("Upgrade %s to %s\n\nChart %s %s, pushed to the forge as %s.",
			p.component, p.tag, p.chart.Name, p.chart.Version, p.digest)
		if !p.allow.Empty() {
			msg += "\nThe pivot AppProject" + strings.TrimPrefix(describeAllow(p.allow), "; the pivot AppProject") + "."
		}
		if err := repo.Commit(msg, files); err != nil {
			return err
		}
	}
	return nil
}

// branchError says what to do about a --branch that's already there.
func branchError(err error) error {
	if errors.Is(err, git.ErrBranchExists) {
		return fmt.Errorf("%w; delete it or pass another --branch", err)
	}
	return err
}

func init() {
	rootCmd.AddCommand(upgradeCmd)
	upgradeCmd.Flags().String("dir", repoDir, "the infra repo pivot run made")
	upgradeCmd.Flags().String("branch", "pivot-upgrade", "branch to commit the upgrade to; it must not exist")
	upgradeCmd.Flags().BoolP("dry-run", "d", false, "only report what would change")
	upgradeCmd.Flags().StringP("namespace", "n", kubernetes.DefaultNamespace,
		"namespace passed to pivot run [env PIVOT_NAMESPACE]")
	upgradeCmd.Flags().StringP("user", "u", "pivot", "Gitea admin passed to pivot run [env PIVOT_USER]")
	upgradeCmd.Flags().String("password-file", "",
		"file holding the Gitea admin password, or - for stdin; read from the cluster if not set [env PIVOT_PASSWD]")
}
