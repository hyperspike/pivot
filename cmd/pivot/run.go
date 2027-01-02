package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	gogit "github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing/transport"
	"github.com/spf13/cobra"
	"github.com/spf13/viper"
	"go.uber.org/zap"

	"hyperspike.io/pivot/internal/chart"
	"hyperspike.io/pivot/internal/git"
	"hyperspike.io/pivot/internal/kubernetes"
	"hyperspike.io/pivot/internal/proxy"
)

var runCmd = &cobra.Command{
	Use:   "run",
	Short: "start pivoting",
	Long: `run bootstraps the cluster once: it installs a forge (Forgejo, or Gitea
with --forge gitea), Argo CD and the operators, commits the infra repo and
pushes it to the forge, and leaves the cluster to Argo CD.

--dry-run still makes infra/, pulls and renders the charts, and commits;
it skips only the cluster and the pushes. Delete infra/ before a real run.`,
	Run: func(cmd *cobra.Command, args []string) {
		ctx := context.TODO()
		// With --progress the log goes to a file, and the terminal shows
		// the steps.
		var log *zap.SugaredLogger
		var progress *board
		if viper.GetBool("PIVOT_PROGRESS") {
			progress = newBoard(os.Stdout, isTerminal(os.Stdout))
			path := viper.GetString("PIVOT_LOG_FILE")
			fileLog, closeLog, err := progressLogger(path, progress)
			if err != nil {
				getLogger(cmd).Fatalw("failed to open --log-file", "error", err)
			}
			defer closeLog()
			log = fileLog
			log.Infow("Pivoting", "version", Version, "commit", Commit)
			_, _ = fmt.Fprintf(os.Stdout, "pivot run %s: the log is in %s\n", Version, path)
			go progress.run()
		} else {
			log = getLogger(cmd)
		}
		watch := newStopwatch(log)
		watch.board = progress
		if _, err := os.Stat(repoDir); err == nil {
			log.Fatalf("%s/ already exists. pivot run does not resume or reconcile an earlier run; "+
				"see \"Re-running pivot\" in TUTORIAL.md to start over", repoDir)
		} else if !os.IsNotExist(err) {
			log.Fatalw("failed to check for "+repoDir+"/", "error", err)
		}
		// Checked before the repo is made and the charts are pulled, so a
		// mistake the user can fix right away is reported right away.
		dryRun := viper.GetBool("PIVOT_DRY_RUN")
		forge, err := kubernetes.ParseForge(viper.GetString("PIVOT_FORGE"))
		if err != nil {
			log.Fatalw("check --forge", "error", err)
		}
		k8s, err := kubernetes.NewK8s(ctx, log,
			viper.GetString("PIVOT_CONTEXT"), viper.GetString("PIVOT_NAMESPACE"), dryRun)
		if err != nil {
			log.Fatalw("failed to create k8s", "error", err)
		}
		// The Forge, its directory in infra/, its Application and its
		// in-cluster host are all named after the forge: forgejo, or
		// gitea as before.
		if err := k8s.UseForge(forge.Name()); err != nil {
			log.Fatalw("check --forge", "error", err)
		}
		profile, err := kubernetes.ParseProfile(viper.GetString("PIVOT_PROFILE"))
		if err != nil {
			log.Fatalw("check --profile", "error", err)
		}
		k8s.UseProfile(profile)
		expose, err := kubernetes.ParseExpose(viper.GetString("PIVOT_EXPOSE"))
		if err != nil {
			log.Fatalw("check --expose", "error", err)
		}
		if forge == kubernetes.Hagane {
			if err := checkHaganeRun(versionsFromFlags(), viper.GetBool("PIVOT_RENOVATE"),
				viper.GetBool("PIVOT_ACTIONS"), viper.GetBool("PIVOT_CRUCIBLE"),
				viper.GetString("PIVOT_USER"), viper.GetString("PIVOT_HAGANE_OWNER")); err != nil {
				log.Fatalw("check --forge", "error", err)
			}
			k8s.UseHagane()
		}
		if expose == kubernetes.ExposeGateway {
			class := viper.GetString("PIVOT_GATEWAY_CLASS")
			if class == "" {
				log.Fatalw("check --gateway-class", "error", "--expose gateway needs a GatewayClass")
			}
			k8s.UseGateway(class)
		}
		public, err := publicTLSFromFlags(cmd)
		if err != nil {
			log.Fatalw("check the --acme-* and --dns-* flags", "error", err)
		}
		if err := k8s.UseACME(public.ACME); err != nil {
			log.Fatalw("check the --acme-* flags", "error", err)
		}
		secrets, err := secretsBackend()
		if err != nil {
			log.Fatalw("check --secrets", "error", err)
		}
		notify, err := notifyFromFlags()
		if err != nil {
			log.Fatalw("check the --notify flags", "error", err)
		}
		if err := checkSecrets(secrets, viper.GetBool("PIVOT_CRUCIBLE")); err != nil {
			log.Fatalw("check --secrets", "error", err)
		}
		hubGit := workloadGit()
		if viper.GetBool("PIVOT_CRUCIBLE") {
			if err := hubGit.Validate(viper.GetString("PIVOT_REMOTE"), k8s.Namespace()); err != nil {
				log.Fatalw("workload clusters can't be given git like this; "+
					"check --workload-git-host and --workload-allow-from", "error", err)
			}
			if err := k8s.CheckWorkloadGit(hubGit); err != nil {
				log.Fatalw("check --workload-allow-from and --expose", "error", err)
			}
		}
		actions := viper.GetBool("PIVOT_ACTIONS")
		if actions {
			kubeVersion, _, err := k8s.Server()
			if err != nil {
				log.Fatalw("failed to read the API server's version", "error", err)
			}
			if err := kubernetes.CheckUserNamespaces(kubeVersion); err != nil {
				log.Fatalw("check --actions", "error", err)
			}
		}
		renovate := viper.GetBool("PIVOT_RENOVATE")
		renovateHost := viper.GetString("PIVOT_RENOVATE_HOST")
		if renovate {
			if err := checkRenovateHost(renovateHost, viper.GetString("PIVOT_REMOTE"),
				viper.GetString("PIVOT_ARGOCD_HOST")); err != nil {
				log.Fatalw("check --renovate-host", "error", err)
			}
		}
		pass, err := readPassword(cmd.Flag("password-file").Value.String())
		if err != nil {
			log.Fatalw("failed to read password", "error", err)
		}
		r, err := git.CreateRepo(ctx, log, repoDir, versionsFromFlags())
		if err != nil {
			log.Fatalw("failed to create the "+repoDir+" repo"+removeHint(repoDir), "error", err)
		}
		// Every component is installed from its chart (#164). They're all
		// pulled and checked before anything is installed, so a chart
		// that fails its check, or can't be pulled, stops pivot before
		// it changes the cluster. They're pushed to the forge once it's
		// up, for Argo CD. A dry run only warns, and gets less time, so
		// it still works without the registries.
		pullTimeout := chartPullTimeout
		if dryRun {
			pullTimeout = dryRunChartPullTimeout
		}
		pullCtx, cancelPull := context.WithTimeout(ctx, pullTimeout)
		var charts map[string]*chart.Chart
		err = watch.time("pull charts", func() error {
			var err error
			charts, err = pullCharts(pullCtx, log, r.Versions)
			return err
		})
		cancelPull()
		if err != nil && dryRun {
			log.Warnw("dry run: failed to pull the components' charts", "error", err)
		} else if err != nil {
			log.Fatalw("failed to pull the components' charts"+removeHint(repoDir), "error", err)
		}
		in := &installer{
			log:    log,
			k8s:    k8s,
			repo:   r,
			charts: charts,
			dryRun: dryRun,
			watch:  watch,
		}
		readerPass, err := randString(32)
		if err != nil {
			log.Fatalw("failed to generate password", "error", err)
		}
		remote := viper.GetString("PIVOT_REMOTE")
		if err := k8s.UseRemote(remote); err != nil {
			log.Fatalw("check --remote", "error", err)
		}
		// The components are installed at once, each as soon as what it
		// needs is ready, rather than one after another. None of these
		// needs another, nor renders differently for another's APIs, so
		// they all start now: cert-manager, then the operators Argo CD
		// and the forge run on.
		var jobs struct{ certManager, valkeyOperator, cnpg, forgeOperator, argoCD *job }
		// With a Gateway, cert-manager's Gateway API support is on, for
		// HTTP-01's challenges.
		certManagerValues, err := chart.Releases[chart.CertManager].Values()
		if err == nil && k8s.Gateway() != nil {
			certManagerValues, err = chart.Releases[chart.CertManager].ValuesWith(kubernetes.CertManagerGatewaySettings())
		}
		if err != nil {
			log.Fatalw("failed to read cert-manager's values", "error", err)
		}
		if jobs.certManager, err = in.start(ctx, chart.CertManager, certManagerValues); err != nil {
			log.Fatalw("failed to install "+chart.CertManager, "error", err)
		}
		for _, s := range []struct {
			name string
			job  **job
		}{
			{chart.ValkeyOperator, &jobs.valkeyOperator},
			{chart.CloudNativePG, &jobs.cnpg},
			{chart.ForgeOperator, &jobs.forgeOperator},
		} {
			if *s.job, err = startRelease(ctx, in, s.name); err != nil {
				log.Fatalw("failed to install "+s.name, "error", err)
			}
		}
		if r.Versions.ExternalSecrets != "" {
			if _, err := startRelease(ctx, in, chart.ExternalSecrets); err != nil {
				log.Fatalw("failed to install External Secrets Operator", "error", err)
			}
		}
		if r.Versions.ExternalDNS != "" {
			if _, err := startExternalDNS(ctx, in, public.DNS, hostOnly(remote)); err != nil {
				log.Fatalw("failed to install external-dns", "error", err)
			}
		}
		if err := jobs.certManager.wait(); err != nil {
			log.Fatalw("failed to install cert-manager", "error", err)
		}
		// With --secrets openbao, OpenBao is the pivot CA, so it's
		// installed first; everything after issues from it the same way.
		var ca []byte
		err = watch.time("pivot CA", func() error {
			var err error
			if r.Versions.VaultOperator != "" {
				if err := installOpenBao(ctx, in); err != nil {
					return fmt.Errorf("installing OpenBao: %w", err)
				}
				ca, err = k8s.CreateOpenBaoCA()
			} else {
				ca, err = k8s.CreateCA()
			}
			return err
		})
		if err != nil {
			log.Fatalw("failed to create pivot CA", "error", err)
		}
		if err := k8s.WriteCAToFile("infra/cert-manager/pivot-ca.yaml"); err != nil {
			log.Fatalw("failed to write pivot CA to file", "error", err)
		}
		caYAML, err := os.ReadFile(filepath.Clean("infra/cert-manager/pivot-ca.yaml"))
		if err != nil {
			log.Fatalw("failed to read pivot CA file", "error", err)
		}
		if err := r.AddToKustomization("cert-manager", "pivot-ca.yaml", "resources", caYAML); err != nil {
			log.Fatalw("failed to add pivot CA to repo", "error", err)
		}
		if public.ACME != nil {
			if err := k8s.CreateACMEIssuer(); err != nil {
				log.Fatalw("failed to create the ACME issuer", "error", err)
			}
			issuer, err := k8s.ACMEIssuerYAML()
			if err != nil {
				log.Fatalw("failed to marshal the ACME issuer", "error", err)
			}
			if err := r.AddToKustomization("cert-manager", kubernetes.ACMEIssuer+".yaml", "resources", issuer); err != nil {
				log.Fatalw("failed to add the ACME issuer to the repo", "error", err)
			}
		}
		if ca != nil {
			if err := r.TrustCA("https://localhost:3000/", ca); err != nil {
				log.Fatalw("failed to trust pivot CA in the infra repo", "error", err)
			}
		} else {
			log.Infow("dry run: no CA issued, so Argo CD doesn't trust one for Gitea")
		}
		argoHost := viper.GetString("PIVOT_ARGOCD_HOST")
		// Argo CD syncs only signed commits. Trust the key pivot signs
		// its commits with before Argo CD is installed; the forge's
		// key is added once Gitea is up.
		_, pivotPublic, err := r.SigningKey()
		if err != nil {
			log.Fatalw("failed to read the commit signing key", "error", err)
		}
		pivotKey, err := gpgKey(pivotPublic)
		if err != nil {
			log.Fatalw("failed to read the commit signing key", "error", err)
		}
		signingKeys := []kubernetes.GPGKey{pivotKey}
		// With --image-updater, its bot commits to main too, signed with
		// a key of its own, which Argo CD trusts from the start.
		var botKey kubernetes.GPGKey
		var botPrivate []byte
		if r.Versions.ImageUpdater != "" {
			if botKey, botPrivate, err = imageUpdaterKey(); err != nil {
				log.Fatalw("failed to generate the image-updater bot's signing key", "error", err)
			}
			signingKeys = append(signingKeys, botKey)
		}
		// Argo CD trusts the CA for Gitea before it's installed, and signs
		// users in through Gitea. The OAuthApps that hold the client
		// credentials are created once Gitea exists; until then Argo CD
		// only has its local admin account, which stays as a break-glass.
		argo := kubernetes.ArgoSettings{
			ArgoHost:      argoHost,
			Forge:         forge,
			GiteaHost:     remote,
			InClusterHost: k8s.ForgeHost(),
			CA:            ca,
			Keys:          signingKeys,
			Agents:        r.Versions.ArgoCDAgent != "",
			Notify:        notify,
			Profile:       profile,
			Gateway:       k8s.Gateway(),
		}
		if public.ACME != nil {
			argo.PublicRoots = public.ACME.Roots
		}
		if r.Versions.Crucible != "" {
			argo.WorkloadGitHost = hubGit.Host
		}
		values, err := argoValues(argo)
		if err != nil {
			log.Fatalw("failed to build Argo CD's values", "error", err)
		}
		// Argo CD's cache is a Valkey, so valkey-operator goes first,
		// then the Valkey and the Secret with its password, which Argo
		// CD's pods wait for.
		if err := jobs.valkeyOperator.wait(); err != nil {
			log.Fatalw("failed to install "+chart.ValkeyOperator, "error", err)
		}
		redisPass, err := randString(32)
		if err != nil {
			log.Fatalw("failed to generate password", "error", err)
		}
		if err := k8s.CreateArgoRedis(redisPass); err != nil {
			log.Fatalw("failed to create Argo CD's Valkey", "error", err)
		}
		if jobs.argoCD, err = in.start(ctx, chart.ArgoCD, values); err != nil {
			log.Fatalw("failed to install Argo CD", "error", err)
		}
		argoRedis, err := k8s.ArgoRedisYAML()
		if err != nil {
			log.Fatalw("failed to marshal Argo CD's Valkey", "error", err)
		}
		if err := r.AddToKustomization("argocd", kubernetes.ArgoRedisFile, "resources", argoRedis); err != nil {
			log.Fatalw("failed to add Argo CD's Valkey to the repo", "error", err)
		}
		// The forge goes next, while Argo CD installs: its Postgres, then
		// the forge itself, are the slowest part of the run, and every
		// push waits for them.
		if err := k8s.CreateNamespace(k8s.Namespace()); err != nil {
			log.Fatalw("failed to create namespace", "error", err)
		}
		// Before the Repo, whose webhook is signed with the secret.
		webhookSecret, err := randString(32)
		if err != nil {
			log.Fatalw("failed to generate the webhook secret", "error", err)
		}
		if err := k8s.CreateArgoWebhook(argoHost, webhookSecret); err != nil {
			log.Fatalw("failed to set up the webhook from "+forge.Title()+" to Argo CD", "error", err)
		}
		if err := k8s.CreateArgoGateway(ca); err != nil {
			log.Fatalw("failed to let the Gateway serve Argo CD", "error", err)
		}
		cert, err := k8s.ArgoWebhookYAML()
		if err != nil {
			log.Fatalw("failed to marshal argocd-server's certificate", "error", err)
		}
		if err := r.AddToKustomization("argocd", "argocd-server-tls.yaml", "resources", cert); err != nil {
			log.Fatalw("failed to add argocd-server's certificate", "error", err)
		}
		user := viper.GetString("PIVOT_USER")
		valkey := viper.GetBool("PIVOT_VALKEY")
		renovateSettings := kubernetes.Renovate{Host: renovateHost, Remote: remote, Forge: forge, CA: ca,
			Gateway: k8s.Gateway()}
		if public.ACME != nil {
			renovateSettings.CA = public.ACME.Roots
		}
		if renovate {
			if err := prepareRenovate(in, renovateSettings); err != nil {
				log.Fatalw("failed to set up Renovate", "error", err)
			}
		}
		// The Forge gives Image Updater its bot, which Image Updater
		// itself, installed once Argo CD is, needn't be there for.
		if r.Versions.ImageUpdater != "" {
			k8s.UseImageUpdater()
		}
		for _, j := range []*job{jobs.cnpg, jobs.forgeOperator} {
			if err := j.wait(); err != nil {
				log.Fatalw("failed to install "+j.name, "error", err)
			}
		}
		if forge == kubernetes.Hagane {
			err = k8s.CreateHagane(user, remote, ca)
		} else {
			err = k8s.CreateGitea(forge, user, pass, readerPass, remote, valkey)
		}
		if err != nil {
			log.Fatalw("failed to create "+forge.Title(), "error", err)
		}
		hosts := kubernetes.GatewayHosts{Forge: remote, ArgoCD: argoHost}
		if renovate {
			hosts.Renovate = renovateHost
		}
		if r.Versions.Crucible != "" {
			hosts.Workloads = hubGit.Host
		}
		if err := k8s.CreateGateway(hosts); err != nil {
			log.Fatalw("failed to create the Gateway", "error", err)
		}
		forgeUp := watch.begin(forge.Name() + " up")
		if actions {
			if err := k8s.CreateRunner(); err != nil {
				log.Fatalw("failed to create the Actions runners", "error", err)
			}
		}
		if r.Versions.Crucible != "" {
			if err := k8s.CreateWorkloadGit(hubGit, user, readerPass, ca); err != nil {
				log.Fatalw("failed to set up git for workload clusters", "error", err)
			}
			objects, err := k8s.WorkloadsYAML()
			if err != nil {
				log.Fatalw("failed to marshal the workloads directory", "error", err)
			}
			if err := r.AddDirectory(kubernetes.Workloads, kubernetes.Workloads, "workloads.yaml", objects); err != nil {
				log.Fatalw("failed to add the workloads directory to the repo", "error", err)
			}
		}
		forgeFile := kubernetes.ForgeFile(k8s.ForgeName())
		if err := k8s.WriteGiteaToFile(filepath.Join(repoDir, forgeFile)); err != nil {
			log.Fatalw("failed to write the Forge to "+forgeFile, "error", err)
		}
		if err := r.AddExisting(forgeFile); err != nil {
			log.Fatalw("failed to add "+forgeFile+" to the repo", "error", err)
		}
		if err := r.GenerateKustomize(k8s.Namespace(), k8s.ForgeName()); err != nil {
			log.Fatalw("failed to generate kustomize", "error", err)
		}
		if forge == kubernetes.Hagane {
			bot, err := k8s.HaganeArgoYAML()
			if err != nil {
				log.Fatalw("failed to marshal Argo CD's bot", "error", err)
			}
			if err := r.AddToKustomization("argocd", "hagane-bot.yaml", "resources", bot); err != nil {
				log.Fatalw("failed to add Argo CD's bot", "error", err)
			}
		}
		if err := k8s.CreateArgoSSO(argoHost); err != nil {
			log.Fatalw("failed to create argocd oauth apps", "error", err)
		}
		apps, err := k8s.ArgoSSOYAML()
		if err != nil {
			log.Fatalw("failed to marshal argocd oauth apps", "error", err)
		}
		// In argocd/, not the forge's directory: the kustomization's namespace would
		// move them out of argocd, where Argo CD reads their Secrets.
		if err := r.AddToKustomization("argocd", "oauthapps.yaml", "resources", apps); err != nil {
			log.Fatalw("failed to add argocd oauth apps", "error", err)
		}
		// What needs Argo CD, while the forge comes up.
		if err := jobs.argoCD.wait(); err != nil {
			log.Fatalw("failed to install Argo CD", "error", err)
		}
		// The chart doesn't make it, so its credentials aren't committed.
		if notify != nil {
			if err := k8s.CreateNotificationsSecret(notify); err != nil {
				log.Fatalw("failed to store Argo CD Notifications' credentials", "error", err)
			}
		}
		if err := k8s.TrustArgoWebhook(webhookSecret); err != nil {
			log.Fatalw("failed to give Argo CD the webhook secret from "+forge.Title(), "error", err)
		}
		if r.Versions.Crucible != "" {
			if err := installCrucible(ctx, in, viper.GetString("PIVOT_AGENT_HOST")); err != nil {
				log.Fatalw("failed to install crucible", "error", err)
			}
		}
		if r.Versions.ImageUpdater != "" {
			// The forge's certificate at --remote is from the pivot
			// CA, unless it's from ACME.
			registryCA := ca
			if public.ACME != nil {
				registryCA = nil
			}
			if err := installImageUpdater(ctx, in, remote, registryCA, botKey, botPrivate); err != nil {
				log.Fatalw("failed to install Argo CD Image Updater", "error", err)
			}
		}
		if err := in.waitAll(); err != nil {
			log.Fatalw("failed to install the components", "error", err)
		}
		// Last of the charts, so its webhook sees none of their installs.
		if r.Versions.Gatekeeper != "" {
			if err := installGatekeeper(ctx, in); err != nil {
				log.Fatalw("failed to install Gatekeeper", "error", err)
			}
		}

		repoURL := "https://localhost:3000/infra/infra.git"
		if forge == kubernetes.Hagane {
			repoURL = "http://" + haganeLocal + "/infra/infra.git"
		}
		if err := r.AddRemote("local", repoURL); err != nil {
			log.Fatalw("failed to add remote", "error", err)
		}
		repoURL = "https://" + remote + "/infra/infra.git"
		if err := r.AddRemote("origin", repoURL); err != nil {
			log.Fatalw("failed to add remote", "error", err)
		}
		// The forge's Ingress at --remote serves a certificate from the
		// pivot CA too, so origin trusts it as local does. With ACME it's
		// publicly trusted instead, and git's sslCAInfo would replace the
		// system's CAs, so origin keeps them.
		if ca != nil && public.ACME == nil {
			if err := r.TrustCA("https://"+remote+"/", ca); err != nil {
				log.Fatalw("failed to trust pivot CA for "+remote+" in the infra repo", "error", err)
			}
		}
		// pivot run works as user: with its password, or on a Hagane,
		// which takes no passwords over Basic auth, with its bot token.
		pushPass := pass
		forgePod, forgePort := k8s.ForgePod(), ""
		forgeURL := "https://localhost:3000"
		if forge == kubernetes.Hagane && !dryRun {
			forgeURL = "http://" + haganeLocal
			forgePort = kubernetes.HaganeHTTPPort
			err := watch.time("hagane ready", func() error {
				_, err := k8s.WaitHaganeReady(haganeReadyTimeout)
				return err
			})
			if err != nil {
				forgeUp(err)
				log.Fatalw("Hagane never became ready; check the Hagane in namespace "+k8s.Namespace(), "error", err)
			}
			if forgePod, err = k8s.HaganeServePod(); err != nil {
				log.Fatalw("failed to find Hagane's pod", "error", err)
			}
			if pushPass, err = k8s.HaganeToken(user, haganeReadyTimeout); err != nil {
				log.Fatalw("failed to read the pivot bot's token", "error", err)
			}
		}
		if !dryRun {
			go func() {
				forwarder, err := proxy.NewForwarder(ctx, log, viper.GetString("PIVOT_CONTEXT"))
				if err != nil {
					log.Fatalw("failed to create forwarder", "error", err)
				}
				// Not a line for each connection on the board; its errors
				// go above it.
				if progress != nil {
					forwarder.Out, forwarder.ErrOut = io.Discard, progress
				}
				if err := forwarder.ForwardPorts(forgePod, k8s.Namespace(), forgePort); err != nil {
					log.Fatalw("failed to forward ports", "error", err)
				}
			}()
			client, err := caClient(ca)
			if err != nil {
				log.Fatalw("failed to load pivot CA", "error", err)
			}
			// Hagane's readiness is its Ready condition, waited for
			// above; through the forward, its API answering.
			healthURL := forgeURL + "/api/healthz"
			if forge == kubernetes.Hagane {
				healthURL = forgeURL + "/api/v1/signing-key.gpg"
			}
			if err := waitHealthy(client, healthURL); err != nil {
				forgeUp(err)
				log.Fatalw(forge.Title()+" never became healthy; check the Forge in namespace "+k8s.Namespace(),
					"error", err)
			}
			forgeUp(nil)
			forgeKey, err := fetchSigningKey(client, forgeURL+"/api/v1/signing-key.gpg")
			if err != nil {
				log.Fatalw("failed to fetch "+forge.Title()+"'s commit signing key; check the Forge's SigningReady "+
					"condition in namespace "+k8s.Namespace(), "error", err)
			}
			log.Infow("trusting commit signing keys", "pivot", pivotKey.ID, "forge", forgeKey.ID,
				"image-updater", botKey.ID)
			signingKeys = append(signingKeys, forgeKey)
			argo.Keys = signingKeys
			values, err := argoValues(argo)
			if err != nil {
				log.Fatalw("failed to build Argo CD's values", "error", err)
			}
			if err := r.WriteValues(chart.Releases[chart.ArgoCD].Name, values); err != nil {
				log.Fatalw("failed to add "+forge.Title()+"'s signing key to Argo CD's values", "error", err)
			}
			// A running repo-server sees the patch only once the kubelet
			// refreshes its mounted ConfigMap, a minute or so later, so
			// it's restarted, and imports every key as it starts.
			// WaitRepoServerKeys checks it has them last. That needn't
			// hold up the handoff: every commit pivot pushes is signed by
			// its own key, which Argo CD has trusted since it was
			// installed. Only the first merge needs Gitea's key, and a
			// comparison that fails before it loads passes on the next
			// refresh.
			if err := k8s.TrustGPGKeys(signingKeys); err != nil {
				log.Fatalw("failed to add the commit signing keys to Argo CD", "error", err)
			}
			if err := k8s.RestartRepoServer(); err != nil {
				log.Warnw("failed to restart Argo CD's repo server, so it trusts "+forge.Title()+"'s signing key "+
					"only once the kubelet refreshes its keys", "error", err)
			}
			if forge == kubernetes.Hagane {
				if err := watch.time("hagane gitdb users", func() error {
					return k8s.SyncHaganeGitdb(user, haganeReadyTimeout)
				}); err != nil {
					log.Fatalw("failed to put pivot's and Argo CD's bots into Hagane's gitdb", "error", err)
				}
			}
			err = watch.time("push infra", func() error {
				return pushWithRetry(log, func() error { return r.PushBasic("local", user, pushPass) })
			})
			if err != nil {
				log.Fatalw("failed to push the infra repo to "+forge.Title(), "error", err)
			}
			// After the infra push, which waits for forge-operator to
			// create the user and the org the charts belong to.
			registry := chart.Forge{
				Host:     "localhost:3000",
				Owner:    kubernetes.ChartsOwner,
				Client:   client,
				Username: user,
				Password: pass,
			}
			if forge == kubernetes.Hagane {
				registry.Host, registry.PlainHTTP = haganeLocal, true
				registry.Owner = kubernetes.ChartsOwner + "/" + kubernetes.HaganeChartsRepo
				registry.Password = pushPass
			}
			// Argo CD installs every component from its chart in the
			// forge, so it can't take over without them. The infra repo
			// is pushed by now, and pivot run can't resume, so this
			// means starting over.
			pushCtx, cancelPush := context.WithTimeout(ctx, chartPushTimeout)
			err = watch.time("push charts", func() error {
				return pushCharts(pushCtx, log, registry, sortedCharts(charts))
			})
			cancelPush()
			if err != nil {
				log.Fatalw("failed to push the components' charts to "+forge.Title()+"'s package registry, so Argo CD "+
					"can't take over; see \"Re-running pivot\" in TUTORIAL.md to start over", "error", err)
			}
			// forge-operator has made the bot by now, or soon will.
			if r.Versions.ImageUpdater != "" {
				if err := k8s.CreateImageUpdaterCredentials(); err != nil {
					log.Fatalw("failed to give Argo CD Image Updater the image-updater bot's tokens", "error", err)
				}
			}
		} else {
			forgeUp(nil)
			log.Infow("dry run: no forge to push the components' charts to", "charts", len(charts))
		}

		if dryRun {
			log.Infow("dry run: no forge to fetch its signing key from, so the pivot AppProject "+
				"doesn't trust it", "pivot", pivotKey.ID, "image-updater", botKey.ID)
		}
		// After the forge is up, and before the AppProject, which allows
		// the kinds and namespaces applied so far.
		if renovate {
			if err := installRenovate(ctx, in, renovateSettings); err != nil {
				log.Fatalw("failed to install renovate-operator", "error", err)
			}
		}
		var signingKeyIDs []string
		for _, key := range signingKeys {
			signingKeyIDs = append(signingKeyIDs, key.SignerIDs...)
		}
		components, err := chartApps(charts)
		if err != nil {
			log.Fatalw("failed to pin the components' charts", "error", err)
		}
		if err := k8s.CreateArgoInit(readerPass, signingKeyIDs, components); err != nil {
			log.Fatalw("failed to create argo init", "error", err)
		}
		if err := k8s.WriteArgoToFile("infra/init/init.yaml"); err != nil {
			log.Fatalw("failed to write argo to file", "error", err)
		}
		if err := r.AddExisting("init/init.yaml"); err != nil {
			log.Fatalw("failed to add existing argo", "error", err)
		}
		if err := r.GenerateKustomize("argocd", "init"); err != nil {
			log.Fatalw("failed to generate kustomize", "error", err)
		}
		if !dryRun {
			// The init Application already exists, so if init/ doesn't
			// reach Gitea, Argo CD can't sync it and never takes over.
			err := watch.time("push handoff", func() error {
				return pushWithRetry(log, func() error { return r.PushBasic("local", user, pushPass) })
			})
			if err != nil {
				unpushed, uerr := r.Unpushed("local")
				if uerr != nil {
					log.Errorw("failed to list unpushed commits", "error", uerr)
				}
				log.Fatalw("failed to push the Argo CD handoff to "+forge.Title()+", so Argo CD can't sync init/. "+
					"Run `pivot proxy`, then `git -C "+repoDir+" push local main`",
					"error", err, "unpushed", unpushed)
			}
			// Argo CD refuses the forge's signed merges until then. The
			// handoff is done, so a failure here isn't pivot run's.
			log.Info("waiting for Argo CD's repo server to trust the forge's signing key")
			if err := watch.time("repo server keys", k8s.WaitRepoServerKeys); err != nil {
				log.Warnw("Argo CD's repo server may not trust "+forge.Title()+"'s signing key yet, and refuses "+
					"its merges until it does; run `pivot check`", "error", err)
			}
		}
		// Last: the link is the one way in for a person, and works once.
		var invite string
		if forge == kubernetes.Hagane && !dryRun {
			owner := viper.GetString("PIVOT_HAGANE_OWNER")
			if invite, err = k8s.InviteHaganeOwner(owner); err != nil {
				log.Errorw("failed to invite "+owner+" to own the Hagane; run `kubectl -n "+k8s.Namespace()+
					" exec deploy/"+k8s.ForgeName()+" -c hagane -- /usr/local/bin/hagane local-account invite "+
					"<enterprise> "+owner+" --owner`", "error", err)
			}
		}
		watch.summary()
		if progress != nil {
			progress.stop()
		}
		if invite != "" {
			// Not logged: until it's used, the link is a credential.
			fmt.Println("\nEnrol as the Hagane's owner, with a passkey:\n" + invite)
			// Argo CD's admins are the infra org's admin team, and the
			// owner can't be a member until they've enrolled.
			fmt.Println("\nThen, to sign in to Argo CD at https://" + argoHost + " as an admin, add " +
				viper.GetString("PIVOT_HAGANE_OWNER") + " to the members of the infra Org's admin team in " +
				repoDir + "/" + forgeFile + ", and push.")
		}
	},
}

// repoDir is where pivot run creates the infra repo.
const repoDir = "infra"

// removeHint tells the user what to delete before running again after
// CreateRepo fails. It is empty when CreateRepo failed before making dir.
func removeHint(dir string) string {
	if _, err := os.Stat(dir); err != nil {
		return ""
	}
	return "; remove " + dir + "/ before running again"
}

// chartPullTimeout bounds pulling the components' charts, so that a
// registry that never answers can't hang pivot run.
const chartPullTimeout = 5 * time.Minute

// dryRunChartPullTimeout is chartPullTimeout for a dry run, which only
// warns if the pull fails, so a network that drops traffic to the
// registries doesn't hold it up for long.
const dryRunChartPullTimeout = 30 * time.Second

// chartPushTimeout bounds pushing the charts to the forge, so a registry
// that keeps failing can't hold up the handoff to Argo CD.
const chartPushTimeout = 10 * time.Minute

// retries and retryInterval bound how long pivot waits for Gitea, first
// for its health check and then for each push.
const retries = 60

var retryInterval = 3 * time.Second

// authRetries bounds how many pushes in a row may fail authentication.
// Right after Gitea is healthy that is expected, because forge-operator
// hasn't created the user or the infra repo yet; well after, the password
// is wrong.
const authRetries = 20

// waitHealthy polls url until it answers, for up to retries tries.
func waitHealthy(client *http.Client, url string) error {
	var err error
	for try := 1; try <= retries; try++ {
		var res *http.Response
		if res, err = client.Get(url); err == nil {
			_ = res.Body.Close()
			if res.StatusCode == http.StatusOK {
				return nil
			}
			err = fmt.Errorf("GET %s: %s", url, res.Status)
		}
		if try < retries {
			time.Sleep(retryInterval)
		}
	}
	return err
}

// gpgKey reads public, an armored OpenPGP public key, into a GPGKey.
func gpgKey(public []byte) (kubernetes.GPGKey, error) {
	id, signers, err := git.KeyIDs(public)
	if err != nil {
		return kubernetes.GPGKey{}, err
	}
	return kubernetes.GPGKey{ID: id, SignerIDs: signers, Public: public}, nil
}

// fetchSigningKey fetches the forge's OpenPGP public key from url, Gitea's
// signing-key.gpg API, for up to retries tries. It can lag the health
// check while the forge imports its key: until then Gitea serves a 404 or
// an empty body, and a proxy in front of it or Gitea itself may serve a
// page while it starts. It returns at once on errors a retry can't fix,
// such as an untrusted certificate, a refused request or an armored key
// that doesn't parse.
func fetchSigningKey(client *http.Client, url string) (kubernetes.GPGKey, error) {
	var err error
	for try := 1; try <= retries; try++ {
		var body []byte
		if body, err = get(client, url); err == nil {
			var key kubernetes.GPGKey
			if key, err = gpgKey(body); err == nil {
				return key, nil
			}
			if !errors.Is(err, git.ErrNoKey) && bytes.Contains(body, []byte(armoredPublicKey)) {
				return kubernetes.GPGKey{}, err
			}
		} else if !retryableGet(err) {
			return kubernetes.GPGKey{}, err
		}
		if try < retries {
			time.Sleep(retryInterval)
		}
	}
	return kubernetes.GPGKey{}, err
}

// armoredPublicKey starts an armored OpenPGP public key.
const armoredPublicKey = "-----BEGIN PGP PUBLIC KEY BLOCK-----"

// statusError is get's error for a response that isn't 200 OK.
type statusError struct {
	url    string
	status string
	code   int
}

func (e *statusError) Error() string { return fmt.Sprintf("GET %s: %s", e.url, e.status) }

// retryableGet reports whether a GET that failed with err may succeed if
// tried again: a connection error, or a status the forge serves while it
// starts. TLS verification failures and other statuses won't change.
func retryableGet(err error) bool {
	var status *statusError
	if errors.As(err, &status) {
		switch status.code {
		case http.StatusNotFound, http.StatusRequestTimeout, http.StatusTooManyRequests:
			return true
		}
		return status.code >= 500
	}
	var (
		unknownAuthority x509.UnknownAuthorityError
		hostname         x509.HostnameError
		invalid          x509.CertificateInvalidError
		verification     *tls.CertificateVerificationError
	)
	return !errors.As(err, &unknownAuthority) && !errors.As(err, &hostname) &&
		!errors.As(err, &invalid) && !errors.As(err, &verification)
}

// get returns the body of a successful GET of url.
func get(client *http.Client, url string) ([]byte, error) {
	res, err := client.Get(url)
	if err != nil {
		return nil, err
	}
	defer func() { _ = res.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(res.Body, 1<<20))
	if err != nil {
		return nil, err
	}
	if res.StatusCode != http.StatusOK {
		return nil, &statusError{url: url, status: res.Status, code: res.StatusCode}
	}
	return body, nil
}

// pushWithRetry calls push, retrying while Gitea comes up. It returns at
// once on errors a retry can't fix, and otherwise the last error if every
// try fails.
func pushWithRetry(log *zap.SugaredLogger, push func() error) error {
	authFailures := 0
	var err error
	for try := 1; try <= retries; try++ {
		if err = push(); err == nil {
			return nil
		}
		switch {
		case errors.Is(err, gogit.ErrRemoteNotFound),
			errors.Is(err, gogit.ErrNonFastForwardUpdate),
			errors.Is(err, transport.ErrInvalidAuthMethod):
			return err
		case errors.Is(err, transport.ErrAuthenticationRequired),
			errors.Is(err, transport.ErrAuthorizationFailed):
			if authFailures++; authFailures >= authRetries {
				return fmt.Errorf("%w (%d tries in a row; is the password right?)", err, authFailures)
			}
			// Expected at first: forge-operator is still making the user.
			log.Infow("waiting", "for", "the forge to accept pivot's user", "error", err, "try", try)
			if try < retries {
				time.Sleep(retryInterval)
			}
			continue
		default:
			authFailures = 0
		}
		log.Warnw("push failed", "error", err, "try", try, "of", retries)
		if try < retries {
			time.Sleep(retryInterval)
		}
	}
	return err
}

// versionsFromFlags returns the component versions given on the command
// line; empty ones fall back to git.DefaultVersions.
func versionsFromFlags() git.Versions {
	vaultOperator, externalSecrets := openBaoVersions()
	return git.Versions{
		ArgoCD:           viper.GetString("PIVOT_ARGOCD_VERSION"),
		CertManager:      viper.GetString("PIVOT_CERT_MANAGER_VERSION"),
		ValkeyOperator:   viper.GetString("PIVOT_VALKEY_OPERATOR_VERSION"),
		CNPG:             viper.GetString("PIVOT_CNPG_VERSION"),
		ForgeOperator:    viper.GetString("PIVOT_FORGE_OPERATOR_VERSION"),
		Crucible:         crucibleVersion(),
		ArgoCDAgent:      agentVersion(),
		ExternalDNS:      externalDNSVersion(),
		Gatekeeper:       gatekeeperVersion(),
		ImageUpdater:     imageUpdaterVersion(),
		RenovateOperator: renovateVersion(),
		Pivot:            Version,
		VaultOperator:    vaultOperator,
		ExternalSecrets:  externalSecrets,
	}
}

// agentVersion is the argocd-agent release to install: none without
// --crucible. It has no flag, since it has to be the one crucible installs
// on workload clusters.
func agentVersion() string {
	if !viper.GetBool("PIVOT_CRUCIBLE") {
		return ""
	}
	return git.DefaultVersions.ArgoCDAgent
}

// crucibleVersion is the crucible release to install: none without
// --crucible.
func crucibleVersion() string {
	if !viper.GetBool("PIVOT_CRUCIBLE") {
		return ""
	}
	if v := viper.GetString("PIVOT_CRUCIBLE_VERSION"); v != "" {
		return v
	}
	return git.DefaultVersions.Crucible
}

// readPassword reads the Gitea admin password from path ("-" for stdin),
// then from PIVOT_PASSWD, and otherwise generates one. It is never taken
// from a flag, which would leak it into shell history and the process list.
func readPassword(path string) (string, error) {
	var raw string
	switch path {
	case "":
		raw = os.Getenv("PIVOT_PASSWD")
	case "-":
		line, err := bufio.NewReader(os.Stdin).ReadString('\n')
		if err != nil && err != io.EOF {
			return "", err
		}
		raw = line
	default:
		b, err := os.ReadFile(filepath.Clean(path))
		if err != nil {
			return "", err
		}
		raw = string(b)
	}
	if pass := strings.TrimRight(raw, "\r\n"); pass != "" {
		return pass, nil
	}
	if path != "" {
		return "", fmt.Errorf("password from %q is empty", path)
	}
	return randString(16)
}

// caClient returns an HTTP client that trusts only ca.
func caClient(ca []byte) (*http.Client, error) {
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(ca) {
		return nil, fmt.Errorf("no certificates found in CA bundle")
	}
	return &http.Client{
		Timeout:   10 * time.Second,
		Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}},
	}, nil
}

func randString(n int) (string, error) {
	const letters = "0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz-"
	ret := make([]byte, n)
	for i := 0; i < n; i++ {
		num, err := rand.Int(rand.Reader, big.NewInt(int64(len(letters))))
		if err != nil {
			return "", err
		}
		ret[i] = letters[num.Int64()]
	}

	return string(ret), nil
}

func init() {
	buf := make([]byte, 1)
	if _, err := io.ReadFull(rand.Reader, buf); err != nil {
		panic(fmt.Sprintf("crypto/rand is unavailable: Read() failed %#v", err))
	}
	rootCmd.AddCommand(runCmd)
	viper.AutomaticEnv()
	runCmd.Flags().String("password-file", "",
		"file holding the forge admin password, or - for stdin (generated if not set) [env PIVOT_PASSWD]")
	runCmd.Flags().StringP("remote", "r", "git.local.net", "remote repository [env PIVOT_REMOTE]")
	if err := viper.BindPFlag("PIVOT_REMOTE", runCmd.Flags().Lookup("remote")); err != nil {
		panic(err)
	}
	runCmd.Flags().String("argocd-host", "argocd.local.net",
		"host Argo CD is served at, for SSO through the forge [env PIVOT_ARGOCD_HOST]")
	if err := viper.BindPFlag("PIVOT_ARGOCD_HOST", runCmd.Flags().Lookup("argocd-host")); err != nil {
		panic(err)
	}
	runCmd.Flags().StringP("user", "u", "pivot", "remote user [env PIVOT_USER]")
	if err := viper.BindPFlag("PIVOT_USER", runCmd.Flags().Lookup("user")); err != nil {
		panic(err)
	}
	runCmd.Flags().BoolP("dry-run", "d", false,
		"generate and commit infra/ locally without touching the cluster; "+
			"delete infra/ before a real run [env PIVOT_DRY_RUN]")
	if err := viper.BindPFlag("PIVOT_DRY_RUN", runCmd.Flags().Lookup("dry-run")); err != nil {
		panic(err)
	}
	runCmd.Flags().StringP("namespace", "n", kubernetes.DefaultNamespace,
		"namespace for the forge and pivot's secrets [env PIVOT_NAMESPACE]")
	if err := viper.BindPFlag("PIVOT_NAMESPACE", runCmd.Flags().Lookup("namespace")); err != nil {
		panic(err)
	}
	runCmd.Flags().String("forge", string(kubernetes.Forgejo),
		"forge to run: forgejo, gitea, or hagane [env PIVOT_FORGE]")
	runCmd.Flags().String(haganeOwnerFlag, "admin",
		"with --forge hagane, the login of the person invited to own the Hagane [env PIVOT_HAGANE_OWNER]")
	if err := viper.BindPFlag("PIVOT_HAGANE_OWNER", runCmd.Flags().Lookup(haganeOwnerFlag)); err != nil {
		panic(err)
	}
	if err := viper.BindPFlag("PIVOT_FORGE", runCmd.Flags().Lookup("forge")); err != nil {
		panic(err)
	}
	runCmd.Flags().String("profile", string(kubernetes.DefaultProfile),
		"how much to run: cutdown (one Postgres instance, no Dex), standard, or ha (two of each Argo CD "+
			"server, repo server and ApplicationSet controller, Argo CD's cache with Sentinel, and a Valkey "+
			"for the forge) [env PIVOT_PROFILE]")
	if err := viper.BindPFlag("PIVOT_PROFILE", runCmd.Flags().Lookup("profile")); err != nil {
		panic(err)
	}
	runCmd.Flags().BoolP("valkey", "k", false,
		"run a Valkey for the forge's cache, sessions and queue; --profile ha always does [env PIVOT_VALKEY]")
	if err := viper.BindPFlag("PIVOT_VALKEY", runCmd.Flags().Lookup("valkey")); err != nil {
		panic(err)
	}
	runCmd.Flags().Bool("crucible", false,
		"make this cluster a crucible hub: install crucible-operator and argocd-agent's principal [env PIVOT_CRUCIBLE]")
	if err := viper.BindPFlag("PIVOT_CRUCIBLE", runCmd.Flags().Lookup("crucible")); err != nil {
		panic(err)
	}
	runCmd.Flags().String("agent-host", "argocd-agent.local.net",
		"with --crucible, the DNS name or IP address workload clusters reach the hub's argocd-agent principal at "+
			"[env PIVOT_AGENT_HOST]")
	if err := viper.BindPFlag("PIVOT_AGENT_HOST", runCmd.Flags().Lookup("agent-host")); err != nil {
		panic(err)
	}
	runCmd.Flags().String("workload-git-host", "workloads.local.net",
		"with --crucible, the DNS name workload clusters pull their git repos from; it can't be --remote "+
			"[env PIVOT_WORKLOAD_GIT_HOST]")
	if err := viper.BindPFlag("PIVOT_WORKLOAD_GIT_HOST", runCmd.Flags().Lookup("workload-git-host")); err != nil {
		panic(err)
	}
	runCmd.Flags().String("workload-allow-from", "",
		"with --crucible, the IPs or CIDRs, separated by commas, that may connect to --workload-git-host; "+
			"any if not set [env PIVOT_WORKLOAD_ALLOW_FROM]")
	if err := viper.BindPFlag("PIVOT_WORKLOAD_ALLOW_FROM", runCmd.Flags().Lookup("workload-allow-from")); err != nil {
		panic(err)
	}
	runCmd.Flags().String("acme-email", "",
		"get publicly trusted certificates for --remote and --argocd-host with ACME, with this account email "+
			"(from the pivot CA if not set) [env PIVOT_ACME_EMAIL]")
	runCmd.Flags().String("acme-server", kubernetes.LetsEncrypt,
		"ACME directory URL; Let's Encrypt staging is "+kubernetes.LetsEncryptStaging+" [env PIVOT_ACME_SERVER]")
	runCmd.Flags().String("acme-solver", string(kubernetes.HTTP01),
		"how the ACME server checks the hosts: http01 (through the Gateway or the Ingress, on port 80), "+
			"or dns01 (with --dns-provider) [env PIVOT_ACME_SOLVER]")
	runCmd.Flags().String("acme-ca-file", "",
		"PEM roots the ACME server's certificates chain to; pivot knows Let's Encrypt's [env PIVOT_ACME_CA_FILE]")
	runCmd.Flags().String("dns-provider", "",
		"DNS provider for --acme-solver dns01 and --external-dns: cloudflare, digitalocean or route53 "+
			"[env PIVOT_DNS_PROVIDER]")
	runCmd.Flags().String("dns-zone", "",
		"DNS zone --remote and --argocd-host are in, such as example.com; only it is used "+
			"[env PIVOT_DNS_ZONE]")
	runCmd.Flags().String("dns-credentials-file", "",
		"file of the DNS provider's credentials, as KEY=value lines: CF_API_TOKEN, DO_TOKEN, or "+
			"AWS_ACCESS_KEY_ID and AWS_SECRET_ACCESS_KEY [env PIVOT_DNS_CREDENTIALS_FILE]")
	runCmd.Flags().String("secrets", "",
		"where secrets are kept: openbao runs OpenBao as the pivot CA, and External Secrets Operator "+
			"to sync apps' secrets from it (the pivot CA's key is in a Secret if not set) [env PIVOT_SECRETS]")
	runCmd.Flags().Bool("external-dns", false,
		"install external-dns, which publishes --remote and --argocd-host with --dns-provider "+
			"[env PIVOT_EXTERNAL_DNS]")
	runCmd.Flags().Bool("gatekeeper", false,
		"install OPA Gatekeeper, with baseline Pod policies that only warn [env PIVOT_GATEKEEPER]")
	runCmd.Flags().Bool("image-updater", false,
		"install Argo CD Image Updater, which commits new image tags from the forge's registry to main "+
			"as a bot with its own signing key (see docs/image-updater.md) [env PIVOT_IMAGE_UPDATER]")
	runCmd.Flags().Bool("renovate", false,
		"install renovate-operator, which runs Renovate as a bot that opens pull requests for the apps' "+
			"dependencies and says when pivot has a new release (see docs/renovate.md) [env PIVOT_RENOVATE]")
	runCmd.Flags().String("renovate-host", "renovate.local.net",
		"host of renovate-operator's UI, with --renovate [env PIVOT_RENOVATE_HOST]")
	runCmd.Flags().String("expose", string(kubernetes.ExposeGateway),
		"how the forge, Argo CD and Renovate are served: gateway, through a Gateway of --gateway-class, "+
			"or ingress, through Ingresses of class nginx (see docs/dns-and-tls.md) [env PIVOT_EXPOSE]")
	runCmd.Flags().String("gateway-class", kubernetes.DefaultGatewayClass,
		"GatewayClass of the Gateway pivot makes, with --expose gateway [env PIVOT_GATEWAY_CLASS]")
	runCmd.Flags().Bool("progress", false,
		"show each step and how long it takes, and write the log to --log-file instead, "+
			"for watching a run live [env PIVOT_PROGRESS]")
	runCmd.Flags().String("log-file", "pivot-run.log",
		"where the log goes, with --progress [env PIVOT_LOG_FILE]")
	runCmd.Flags().Bool("actions", false,
		"run Actions runners for the infra org's repos, in user namespaces; needs Kubernetes 1.33+ "+
			"and nodes that support them (see docs/actions.md) [env PIVOT_ACTIONS]")
	runCmd.Flags().String("notify", "",
		"send word of failed syncs and degraded Applications with Argo CD Notifications: webhook, slack "+
			"or email [env PIVOT_NOTIFY]")
	runCmd.Flags().String("notify-to", "",
		"the Slack channel, or the email address, --notify sends to [env PIVOT_NOTIFY_TO]")
	runCmd.Flags().String("notify-credentials-file", "",
		"file of --notify's settings, as KEY=value lines: WEBHOOK_URL (and WEBHOOK_AUTHORIZATION), "+
			"SLACK_TOKEN, or EMAIL_HOST, EMAIL_PORT, EMAIL_FROM (and EMAIL_USERNAME, EMAIL_PASSWORD) "+
			"[env PIVOT_NOTIFY_CREDENTIALS_FILE]")
	for _, f := range []struct{ flag, env string }{
		{"acme-email", "PIVOT_ACME_EMAIL"},
		{"acme-server", "PIVOT_ACME_SERVER"},
		{"acme-solver", "PIVOT_ACME_SOLVER"},
		{"acme-ca-file", "PIVOT_ACME_CA_FILE"},
		{"dns-provider", "PIVOT_DNS_PROVIDER"},
		{"dns-zone", "PIVOT_DNS_ZONE"},
		{"dns-credentials-file", "PIVOT_DNS_CREDENTIALS_FILE"},
		{"external-dns", "PIVOT_EXTERNAL_DNS"},
		{"secrets", "PIVOT_SECRETS"},
		{"gatekeeper", "PIVOT_GATEKEEPER"},
		{"actions", "PIVOT_ACTIONS"},
		{"image-updater", "PIVOT_IMAGE_UPDATER"},
		{"renovate", "PIVOT_RENOVATE"},
		{"progress", "PIVOT_PROGRESS"},
		{"log-file", "PIVOT_LOG_FILE"},
		{"expose", "PIVOT_EXPOSE"},
		{"gateway-class", "PIVOT_GATEWAY_CLASS"},
		{"renovate-host", "PIVOT_RENOVATE_HOST"},
		{"notify", "PIVOT_NOTIFY"},
		{"notify-to", "PIVOT_NOTIFY_TO"},
		{"notify-credentials-file", "PIVOT_NOTIFY_CREDENTIALS_FILE"},
	} {
		if err := viper.BindPFlag(f.env, runCmd.Flags().Lookup(f.flag)); err != nil {
			panic(err)
		}
	}
	for _, f := range []struct{ flag, env, def string }{
		{"argocd-version", "PIVOT_ARGOCD_VERSION", git.DefaultVersions.ArgoCD},
		{"cert-manager-version", "PIVOT_CERT_MANAGER_VERSION", git.DefaultVersions.CertManager},
		{"valkey-operator-version", "PIVOT_VALKEY_OPERATOR_VERSION", git.DefaultVersions.ValkeyOperator},
		{"cnpg-version", "PIVOT_CNPG_VERSION", git.DefaultVersions.CNPG},
		{"forge-operator-version", "PIVOT_FORGE_OPERATOR_VERSION", git.DefaultVersions.ForgeOperator},
		{"crucible-version", "PIVOT_CRUCIBLE_VERSION", git.DefaultVersions.Crucible},
		{"external-dns-version", "PIVOT_EXTERNAL_DNS_VERSION", git.DefaultVersions.ExternalDNS},
		{"gatekeeper-version", "PIVOT_GATEKEEPER_VERSION", git.DefaultVersions.Gatekeeper},
		{"vault-operator-version", "PIVOT_VAULT_OPERATOR_VERSION", git.DefaultVersions.VaultOperator},
		{"external-secrets-version", "PIVOT_EXTERNAL_SECRETS_VERSION", git.DefaultVersions.ExternalSecrets},
	} {
		runCmd.Flags().String(f.flag, f.def,
			"release tag to install; it must be one pivot pins a chart for [env "+f.env+"]")
		if err := viper.BindPFlag(f.env, runCmd.Flags().Lookup(f.flag)); err != nil {
			panic(err)
		}
	}
}
