package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"sort"
	"strings"
	"time"

	gogit "github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/object"
	"github.com/spf13/cobra"
	"github.com/spf13/viper"
	"go.uber.org/zap"

	"hyperspike.io/pivot/internal/chart"
	"hyperspike.io/pivot/internal/git"
	"hyperspike.io/pivot/internal/kubernetes"
)

var checkCmd = &cobra.Command{
	Use:   "check",
	Short: "check that a cluster can run pivot (--pre), or that what pivot set up is healthy",
	Long: `pivot check --pre checks that the cluster can run pivot run, before it
changes anything: the Kubernetes version against every pinned chart,
cluster-admin rights, a default StorageClass, the Gateway API's CRDs and
--gateway-class (or with --expose ingress an IngressClass), the chart
registries, the names --remote and --argocd-host, and that neither infra/ nor
an earlier run's namespaces are there.

pivot check, after a bootstrap, checks the pivot CA, the Forge, the Gateway, Argo CD's
OAuthApps, the pivot AppProject and its ApplicationSets, that every
Application is synced and healthy, and what infra/ has that Gitea doesn't.

It exits 1 if any check fails. It only reads; it changes nothing.`,
	Args: cobra.NoArgs,
	Run: func(cmd *cobra.Command, args []string) {
		ctx := context.TODO()
		log := quietLogger(cmd)
		pre, _ := cmd.Flags().GetBool("pre")
		namespace := flagOrEnv(cmd, "namespace", "PIVOT_NAMESPACE")
		k8s, err := kubernetes.NewK8s(ctx, log, viper.GetString("PIVOT_CONTEXT"), namespace, false)
		var checks []kubernetes.Check
		if err != nil {
			checks = append(checks, kubernetes.Check{Name: "Kubernetes", Outcome: kubernetes.Fail,
				Detail: fmt.Sprintf("can't load the kubeconfig: %v", err)})
		}
		if pre {
			expose, err := kubernetes.ParseExpose(flagOrEnv(cmd, "expose", envOf["expose"]))
			if err != nil {
				checks = append(checks, kubernetes.Check{Name: "--expose", Outcome: kubernetes.Fail, Detail: err.Error()})
			}
			if k8s != nil && expose == kubernetes.ExposeGateway {
				k8s.UseGateway(flagOrEnv(cmd, "gateway-class", envOf["gateway-class"]))
			}
			if k8s != nil {
				checks = append(checks, k8s.Preflight()...)
			}
			checks = append(checks, checkNoRepo(repoDir))
			for _, f := range []string{"remote", "argocd-host"} {
				checks = append(checks, checkResolves("--"+f, flagOrEnv(cmd, f, envOf[f])))
			}
			forge, err := kubernetes.ParseForge(flagOrEnv(cmd, "forge", envOf["forge"]))
			if err != nil {
				checks = append(checks, kubernetes.Check{Name: "--forge", Outcome: kubernetes.Fail, Detail: err.Error()})
				forge = kubernetes.Forgejo
			}
			argo := previewArgoSettings(flagOrEnv(cmd, "argocd-host", envOf["argocd-host"]),
				flagOrEnv(cmd, "remote", envOf["remote"]), namespace, forge)
			versions := versionsFromFlags()
			// PIVOT_CRUCIBLE is read like pivot run's other settings;
			// --crucible is pivot check's own.
			if hub, _ := cmd.Flags().GetBool("crucible"); hub && versions.Crucible == "" {
				versions.Crucible = git.DefaultVersions.Crucible
				versions.ArgoCDAgent = git.DefaultVersions.ArgoCDAgent
			}
			argo.Agents = versions.ArgoCDAgent != ""
			if expose == kubernetes.ExposeGateway {
				argo.Gateway = &kubernetes.GatewayRef{Name: kubernetes.GatewayName, Namespace: namespace}
			}
			if dns, _ := cmd.Flags().GetBool("external-dns"); dns && versions.ExternalDNS == "" {
				versions.ExternalDNS = git.DefaultVersions.ExternalDNS
			}
			if gk, _ := cmd.Flags().GetBool("gatekeeper"); gk && versions.Gatekeeper == "" {
				versions.Gatekeeper = git.DefaultVersions.Gatekeeper
			}
			if iu, _ := cmd.Flags().GetBool("image-updater"); iu && versions.ImageUpdater == "" {
				versions.ImageUpdater = git.DefaultVersions.ImageUpdater
			}
			if rn, _ := cmd.Flags().GetBool("renovate"); rn && versions.RenovateOperator == "" {
				versions.RenovateOperator = git.DefaultVersions.RenovateOperator
			}
			if versions.RenovateOperator != "" {
				checks = append(checks, checkUIResolves("--renovate-host",
					flagOrEnv(cmd, "renovate-host", envOf["renovate-host"])))
			}
			if s, _ := cmd.Flags().GetString("secrets"); s == kubernetes.SecretsOpenBao && versions.VaultOperator == "" {
				versions.VaultOperator = git.DefaultVersions.VaultOperator
				versions.ExternalSecrets = git.DefaultVersions.ExternalSecrets
			}
			checks = append(checks, checkCharts(ctx, log, k8s, versions, argo)...)
		} else {
			if k8s != nil {
				checks = append(checks, k8s.Health()...)
			}
			checks = append(checks, checkRepo(repoDir))
		}
		if err := printChecks(cmd.OutOrStdout(), cmd.Flag("format").Value.String(), checks); err != nil {
			// The logger is silent with -f json, so say it here.
			fmt.Fprintln(os.Stderr, "failed to print the checks:", err)
			os.Exit(1)
		}
		if failed(checks) {
			os.Exit(1)
		}
	},
}

// envOf names the environment variable pivot run reads each flag from.
var envOf = map[string]string{
	"remote":        "PIVOT_REMOTE",
	"argocd-host":   "PIVOT_ARGOCD_HOST",
	"renovate-host": "PIVOT_RENOVATE_HOST",
	"namespace":     "PIVOT_NAMESPACE",
	"forge":         "PIVOT_FORGE",
	"expose":        "PIVOT_EXPOSE",
	"gateway-class": "PIVOT_GATEWAY_CLASS",
}

// flagOrEnv returns the flag's value if it was given, then env's, and then
// the flag's default. pivot check reads the same settings as pivot run, but
// doesn't bind them to viper: a key bound to two commands' flags reads
// only the last one bound, which would break pivot run's.
func flagOrEnv(cmd *cobra.Command, flag, env string) string {
	f := cmd.Flags().Lookup(flag)
	if f.Changed {
		return f.Value.String()
	}
	if v, ok := os.LookupEnv(env); ok && v != "" {
		return v
	}
	return f.Value.String()
}

// quietLogger is a logger for pivot check, whose output is its checks:
// it logs only warnings and errors, such as a chart pull that's retried.
func quietLogger(cmd *cobra.Command) *zap.SugaredLogger {
	if f := cmd.Flag("format"); f != nil && f.Value.String() == "json" {
		return zap.NewNop().Sugar()
	}
	return Logger.WithOptions(zap.IncreaseLevel(zap.WarnLevel)).Sugar()
}

// checkNoRepo checks that dir isn't there: pivot run won't start if it is.
func checkNoRepo(dir string) kubernetes.Check {
	name := dir + "/"
	_, err := os.Stat(dir)
	switch {
	case os.IsNotExist(err):
		return kubernetes.Check{Name: name, Outcome: kubernetes.Pass, Detail: "not there yet"}
	case err != nil:
		return kubernetes.Check{Name: name, Outcome: kubernetes.Fail, Detail: err.Error()}
	}
	return kubernetes.Check{Name: name, Outcome: kubernetes.Fail,
		Detail: "already exists, and pivot run won't start; see \"Re-running pivot\" in TUTORIAL.md"}
}

// lookupHost resolves a name; a variable so tests can stand in for DNS.
var lookupHost = net.DefaultResolver.LookupHost

// checkResolves checks that host resolves from here. Argo CD needs it to
// resolve from inside the cluster too, which pivot can't check without
// running a pod there, so a name that resolves is only a warning's worth
// of certain.
func checkResolves(flag, host string) kubernetes.Check {
	return checkHost(flag, host, "; Argo CD needs it to resolve from inside the cluster",
		"; check that it does from inside the cluster too")
}

// checkUIResolves checks that host, a UI only browsers open, resolves from
// here.
func checkUIResolves(flag, host string) kubernetes.Check {
	return checkHost(flag, host, "; browsers need it to reach the UI", "")
}

// checkHost looks host up, adding warn or pass to what it reports.
func checkHost(flag, host, warn, pass string) kubernetes.Check {
	name := flag + " " + host
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	addrs, err := lookupHost(ctx, host)
	if err != nil {
		return kubernetes.Check{Name: name, Outcome: kubernetes.Warn,
			Detail: "doesn't resolve from here" + warn + ": " + err.Error()}
	}
	return kubernetes.Check{Name: name, Outcome: kubernetes.Pass,
		Detail: "resolves to " + strings.Join(addrs, ", ") + " from here" + pass}
}

// preChartTimeout bounds pulling the charts in pivot check --pre.
const preChartTimeout = 2 * time.Minute

// previewArgoSettings stands in for the settings pivot run generates for
// Argo CD, with a placeholder CA and signing key, so the preflight renders
// Argo CD's chart with values of the same shape as pivot run's.
func previewArgoSettings(argoHost, remote, namespace string, forge kubernetes.Forge) kubernetes.ArgoSettings {
	return kubernetes.ArgoSettings{
		ArgoHost:      argoHost,
		Forge:         forge,
		GiteaHost:     remote,
		InClusterHost: forge.Name() + "." + namespace + ".svc",
		CA:            []byte("-----BEGIN CERTIFICATE-----\npreflight\n-----END CERTIFICATE-----\n"),
		Keys: []kubernetes.GPGKey{{ID: "0000000000000000",
			Public: []byte("-----BEGIN PGP PUBLIC KEY BLOCK-----\npreflight\n-----END PGP PUBLIC KEY BLOCK-----\n")}},
	}
}

// checkCharts pulls and checks the chart of every component at the
// releases pivot run would install, as it does, and renders each for the
// cluster with the values pivot run gives it: that checks the registries
// are reachable, the charts' signatures, and each chart's kubeVersion
// against the cluster's.
func checkCharts(ctx context.Context, log *zap.SugaredLogger, k8s *kubernetes.K8s, versions git.Versions,
	argo kubernetes.ArgoSettings) []kubernetes.Check {
	pullCtx, cancel := context.WithTimeout(ctx, preChartTimeout)
	charts, err := pullCharts(pullCtx, log, versions)
	cancel()
	var out []kubernetes.Check
	if err != nil {
		for _, e := range unjoin(err) {
			out = append(out, kubernetes.Check{Name: "charts", Outcome: kubernetes.Fail, Detail: e.Error()})
		}
	}
	var cluster *chart.Cluster
	noCluster := "no kubeconfig"
	if k8s != nil {
		if kubeVersion, apis, err := k8s.Server(); err == nil {
			cluster = &chart.Cluster{KubeVersion: kubeVersion, APIVersions: apis}
		} else {
			noCluster = err.Error()
		}
	}
	for _, name := range componentNames(charts) {
		c := charts[name]
		check := kubernetes.Check{Name: "chart " + name}
		if cluster == nil {
			// Without the cluster's version, its kubeVersion went unchecked.
			check.Outcome = kubernetes.Warn
			check.Detail = fmt.Sprintf("%s pulled and checked, but not rendered for the cluster: %s",
				c.Version, noCluster)
			out = append(out, check)
			continue
		}
		r := chart.Releases[name]
		var values []byte
		var err error
		if name == chart.ArgoCD {
			values, err = argoValues(argo)
		} else {
			values, err = r.Values()
		}
		if err == nil {
			_, err = c.Render(ctx, r, *cluster, values)
		}
		if err != nil {
			check.Outcome, check.Detail = kubernetes.Fail, err.Error()
		} else {
			check.Outcome = kubernetes.Pass
			check.Detail = fmt.Sprintf("%s pulled, checked and renders for %s", c.Version, cluster.KubeVersion)
		}
		out = append(out, check)
	}
	return out
}

// unjoin returns the errors errors.Join joined in err, or err alone.
func unjoin(err error) []error {
	var j interface{ Unwrap() []error }
	if errors.As(err, &j) {
		return j.Unwrap()
	}
	return []error{err}
}

// checkRepo reports what the infra repo at dir has that the local remote,
// the in-cluster Gitea, doesn't, as far as the last push or fetch knows:
// commits only on a workstation are lost with it.
func checkRepo(dir string) kubernetes.Check {
	name := dir + "/"
	repo, err := gogit.PlainOpen(dir)
	if errors.Is(err, gogit.ErrRepositoryNotExists) {
		return kubernetes.Check{Name: name, Outcome: kubernetes.Warn,
			Detail: "no repo here, so its commits weren't checked; run pivot check where pivot run made it"}
	}
	if err != nil {
		return kubernetes.Check{Name: name, Outcome: kubernetes.Fail, Detail: err.Error()}
	}
	unpushed, known, err := unpushedCommits(repo, "local")
	if err != nil {
		return kubernetes.Check{Name: name, Outcome: kubernetes.Fail, Detail: err.Error()}
	}
	if !known {
		return kubernetes.Check{Name: name, Outcome: kubernetes.Warn,
			Detail: fmt.Sprintf("%d commit(s) on this branch, and no local/main: never pushed to or fetched from Gitea",
				len(unpushed))}
	}
	if len(unpushed) == 0 {
		return kubernetes.Check{Name: name, Outcome: kubernetes.Pass,
			Detail: "nothing on this branch that Gitea doesn't have, as of the last push or fetch"}
	}
	listed := unpushed
	if len(listed) > maxListed {
		listed = append(listed[:maxListed:maxListed], fmt.Sprintf("and %d more", len(unpushed)-maxListed))
	}
	return kubernetes.Check{Name: name, Outcome: kubernetes.Warn,
		Detail: fmt.Sprintf("%d commit(s) on this branch that Gitea doesn't have: %s",
			len(unpushed), strings.Join(listed, "; "))}
}

// maxListed is how many unpushed commits checkRepo names.
const maxListed = 5

// unpushedCommits lists, newest first, the commits on HEAD that remote
// doesn't have, as far as the last push or fetch knows: neither its main
// nor, when HEAD is a branch, its copy of that branch, such as one pushed
// for a pull request. It reports whether remote's main is known at all.
func unpushedCommits(repo *gogit.Repository, remote string) ([]string, bool, error) {
	head, err := repo.Head()
	if err != nil {
		return nil, false, err
	}
	branches := []string{plumbing.Main.Short()}
	if head.Name().IsBranch() && head.Name().Short() != plumbing.Main.Short() {
		branches = append(branches, head.Name().Short())
	}
	known := false
	// Every commit remote already has, so a branch merged and then pulled
	// doesn't count.
	have := map[plumbing.Hash]bool{}
	for i, b := range branches {
		ref, err := repo.Reference(plumbing.NewRemoteReferenceName(remote, b), true)
		if errors.Is(err, plumbing.ErrReferenceNotFound) {
			continue
		}
		if err != nil {
			return nil, false, err
		}
		known = known || i == 0
		iter, err := repo.Log(&gogit.LogOptions{From: ref.Hash()})
		if err != nil {
			return nil, false, err
		}
		if err := iter.ForEach(func(c *object.Commit) error { have[c.Hash] = true; return nil }); err != nil {
			return nil, false, err
		}
	}
	// Walk every parent of every commit remote lacks, so commits reachable
	// only through a merge's other parents count too.
	var commits []*object.Commit
	seen := map[plumbing.Hash]bool{}
	queue := []plumbing.Hash{head.Hash()}
	for len(queue) > 0 {
		h := queue[0]
		queue = queue[1:]
		if have[h] || seen[h] {
			continue
		}
		seen[h] = true
		c, err := repo.CommitObject(h)
		if err != nil {
			return nil, false, err
		}
		commits = append(commits, c)
		queue = append(queue, c.ParentHashes...)
	}
	sort.SliceStable(commits, func(i, j int) bool {
		return commits[i].Committer.When.After(commits[j].Committer.When)
	})
	out := make([]string, 0, len(commits))
	for _, c := range commits {
		subject, _, _ := strings.Cut(c.Message, "\n")
		out = append(out, c.Hash.String()[:7]+" "+subject)
	}
	return out, known, nil
}

// failed reports whether any check failed.
func failed(checks []kubernetes.Check) bool {
	for _, c := range checks {
		if c.Outcome == kubernetes.Fail {
			return true
		}
	}
	return false
}

// printChecks writes checks as a list, or as JSON when format is "json".
func printChecks(w io.Writer, format string, checks []kubernetes.Check) error {
	if format == "json" {
		if checks == nil {
			checks = []kubernetes.Check{}
		}
		enc := json.NewEncoder(w)
		enc.SetIndent("", "  ")
		return enc.Encode(checks)
	}
	width := 0
	for _, c := range checks {
		width = max(width, len(c.Name))
	}
	counts := map[kubernetes.Outcome]int{}
	for _, c := range checks {
		counts[c.Outcome]++
		if _, err := fmt.Fprintf(w, "%s %-*s  %s\n", mark[c.Outcome], width, c.Name, c.Detail); err != nil {
			return err
		}
	}
	outcomes := []string{}
	for _, o := range []kubernetes.Outcome{kubernetes.Pass, kubernetes.Warn, kubernetes.Fail} {
		outcomes = append(outcomes, fmt.Sprintf("%d %s", counts[o], o))
	}
	_, err := fmt.Fprintf(w, "\n%s\n", strings.Join(outcomes, ", "))
	return err
}

// mark is how each outcome starts its line.
var mark = map[kubernetes.Outcome]string{
	kubernetes.Pass: "ok  ",
	kubernetes.Warn: "WARN",
	kubernetes.Fail: "FAIL",
}

func init() {
	rootCmd.AddCommand(checkCmd)
	checkCmd.Flags().Bool("pre", false, "check that the cluster can run pivot run, before running it")
	checkCmd.Flags().StringP("namespace", "n", kubernetes.DefaultNamespace,
		"namespace passed to pivot run [env PIVOT_NAMESPACE]")
	checkCmd.Flags().StringP("remote", "r", "git.local.net", "--remote passed to pivot run [env PIVOT_REMOTE]")
	checkCmd.Flags().String("argocd-host", "argocd.local.net",
		"--argocd-host passed to pivot run [env PIVOT_ARGOCD_HOST]")
	checkCmd.Flags().String("forge", string(kubernetes.Forgejo),
		"--forge passed to pivot run [env PIVOT_FORGE]")
	checkCmd.Flags().Bool("crucible", false,
		"--crucible passed to pivot run: check crucible's and argocd-agent's charts too [env PIVOT_CRUCIBLE]")
	checkCmd.Flags().Bool("external-dns", false,
		"--external-dns passed to pivot run: check external-dns's chart too [env PIVOT_EXTERNAL_DNS]")
	checkCmd.Flags().Bool("gatekeeper", false,
		"--gatekeeper passed to pivot run: check Gatekeeper's chart too [env PIVOT_GATEKEEPER]")
	checkCmd.Flags().Bool("image-updater", false,
		"--image-updater passed to pivot run: check Argo CD Image Updater's chart too [env PIVOT_IMAGE_UPDATER]")
	checkCmd.Flags().Bool("renovate", false,
		"--renovate passed to pivot run: check renovate-operator's chart too [env PIVOT_RENOVATE]")
	checkCmd.Flags().String("renovate-host", "renovate.local.net",
		"--renovate-host passed to pivot run, checked with --renovate [env PIVOT_RENOVATE_HOST]")
	checkCmd.Flags().String("expose", string(kubernetes.ExposeGateway),
		"--expose passed to pivot run: check for the Gateway API and --gateway-class, or an IngressClass "+
			"[env PIVOT_EXPOSE]")
	checkCmd.Flags().String("gateway-class", kubernetes.DefaultGatewayClass,
		"--gateway-class passed to pivot run [env PIVOT_GATEWAY_CLASS]")
	checkCmd.Flags().String("secrets", "",
		"--secrets passed to pivot run: check vault-operator's and External Secrets Operator's charts too "+
			"[env PIVOT_SECRETS]")
}
