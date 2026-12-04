package main

import (
	"bufio"
	"context"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"github.com/spf13/viper"
	"go.uber.org/zap"

	"hyperspike.io/pivot/internal/git"
	"hyperspike.io/pivot/internal/kubernetes"
	"hyperspike.io/pivot/internal/proxy"
)

var runCmd = &cobra.Command{
	Use:   "run",
	Short: "start pivoting",
	Run: func(cmd *cobra.Command, args []string) {
		ctx := context.TODO()
		log := getLogger(cmd)
		r, err := git.CreateRepo(ctx, log, "infra")
		if err != nil {
			return
		}
		dryRun := cmd.Flag("dry-run").Value.String() == "true"
		k8s, err := kubernetes.NewK8s(ctx, log,
			cmd.Flag("context").Value.String(), cmd.Flag("namespace").Value.String(), dryRun)
		if err != nil {
			log.Fatalw("failed to create k8s", "error", err)
		}
		pass, err := readPassword(cmd.Flag("password-file").Value.String())
		if err != nil {
			log.Fatalw("failed to read password", "error", err)
		}
		readerPass, err := randString(32)
		if err != nil {
			log.Fatalw("failed to generate password", "error", err)
		}
		if err := k8s.ApplyKustomize("infra/cert-manager"); err != nil {
			log.Fatalw("failed to apply cert-manager", "error", err)
		}
		ca, err := k8s.CreateCA()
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
		if ca != nil {
			// Trust the CA for Gitea in ArgoCD before ArgoCD is installed.
			patch, err := kubernetes.ArgoTLSPatch(k8s.GiteaHost(), ca)
			if err != nil {
				log.Fatalw("failed to build argocd tls patch", "error", err)
			}
			if err := r.AddToKustomization("argocd", "tls-certs.yaml", "patches", patch); err != nil {
				log.Fatalw("failed to add argocd tls patch", "error", err)
			}
			if err := r.TrustCA("https://localhost:3000/", ca); err != nil {
				log.Fatalw("failed to trust pivot CA in the infra repo", "error", err)
			}
		} else {
			log.Infow("dry run: no CA issued, so ArgoCD's argocd-tls-certs-cm is left unpatched")
		}
		remote := cmd.Flag("remote").Value.String()
		argoHost := cmd.Flag("argocd-host").Value.String()
		// SSO through Gitea. The OAuthApps that hold the client
		// credentials are created once Gitea exists; until then Argo CD
		// only has its local admin account, which stays as a break-glass.
		oidc, err := kubernetes.ArgoOIDCPatch(argoHost, remote, ca)
		if err != nil {
			log.Fatalw("failed to build argocd oidc patch", "error", err)
		}
		if err := r.AddToKustomization("argocd", "oidc.yaml", "patches", oidc); err != nil {
			log.Fatalw("failed to add argocd oidc patch", "error", err)
		}
		rbac, err := kubernetes.ArgoRBACPatch()
		if err != nil {
			log.Fatalw("failed to build argocd rbac patch", "error", err)
		}
		if err := r.AddToKustomization("argocd", "rbac.yaml", "patches", rbac); err != nil {
			log.Fatalw("failed to add argocd rbac patch", "error", err)
		}
		if err := k8s.ApplyKustomize("infra/argocd"); err != nil {
			log.Fatalw("failed to apply argocd", "error", err)
		}
		if err := k8s.CreateNamespace("postgres-operator"); err != nil {
			log.Fatalw("failed to create postgres-operator namespace", "error", err)
		}
		if err := k8s.ApplyKustomize("infra/postgres-operator"); err != nil {
			log.Fatalw("failed to apply postgres-operator", "error", err)
		}
		if err := k8s.ApplyKustomize("infra/valkey-operator"); err != nil {
			log.Fatalw("failed to apply valkey-operator", "error", err)
		}
		if err := k8s.ApplyKustomize("infra/forge-operator"); err != nil {
			log.Fatalw("failed to apply forge-operator", "error", err)
		}
		if err := k8s.CreateNamespace(k8s.Namespace()); err != nil {
			log.Fatalw("failed to create namespace", "error", err)
		}
		user := cmd.Flag("user").Value.String()
		valkey := cmd.Flag("valkey").Value.String() == "true"
		if err := k8s.CreateGitea(user, pass, readerPass, remote, valkey); err != nil {
			log.Fatalw("failed to create gitea", "error", err)
		}
		if err := k8s.WriteGiteaToFile("infra/gitea/gitea.yaml"); err != nil {
			log.Fatalw("failed to write gitea to file", "error", err)
		}
		if err := r.AddExisting("gitea/gitea.yaml"); err != nil {
			log.Fatalw("failed to add existing gitea", "error", err)
		}
		if err := r.GenerateKustomize(k8s.Namespace(), "gitea"); err != nil {
			log.Fatalw("failed to generate kustomize", "error", err)
		}
		if err := k8s.CreateArgoSSO(argoHost); err != nil {
			log.Fatalw("failed to create argocd oauth apps", "error", err)
		}
		apps, err := k8s.ArgoSSOYAML()
		if err != nil {
			log.Fatalw("failed to marshal argocd oauth apps", "error", err)
		}
		// In argocd/, not gitea/: the kustomization's namespace would
		// move them out of argocd, where Argo CD reads their Secrets.
		if err := r.AddToKustomization("argocd", "oauthapps.yaml", "resources", apps); err != nil {
			log.Fatalw("failed to add argocd oauth apps", "error", err)
		}

		repoURL := "https://localhost:3000/infra/infra.git"
		if err := r.AddRemote("local", repoURL); err != nil {
			log.Fatalw("failed to add remote", "error", err)
		}
		repoURL = "https://" + remote + "/infra/infra.git"
		if err := r.AddRemote("origin", repoURL); err != nil {
			log.Fatalw("failed to add remote", "error", err)
		}
		if !dryRun {
			failed := true
			go func() {
				forwarder, err := proxy.NewForwarder(ctx, log, cmd.Flag("context").Value.String())
				if err != nil {
					log.Fatalw("failed to create forwarder", "error", err)
				}
				if err := forwarder.ForwardPorts("", k8s.Namespace(), ""); err != nil {
					log.Fatalw("failed to forward ports", "error", err)
				}
			}()
			client, err := caClient(ca)
			if err != nil {
				log.Fatalw("failed to load pivot CA", "error", err)
			}
			for tries := 0; tries < 60; tries++ {
				res, err := client.Get("https://localhost:3000/api/healthz")
				if err == nil {
					_ = res.Body.Close()
					break
				}
				time.Sleep(3 * time.Second)
			}
			for tries := 0; tries < 60; tries++ {
				if err := r.PushBasic("local", user, pass); err != nil {
					fmt.Printf("[try %d] push failed: %v\n", tries, err)
				} else {
					failed = false
					break
				}
				time.Sleep(3 * time.Second)
			}
			if failed {
				log.Fatal("failed to push to remote")
			}
		}

		if err := k8s.CreateArgoInit(readerPass); err != nil {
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
			for tries := 0; tries < 60; tries++ {
				if err := r.PushBasic("local", user, pass); err != nil {
					log.Warnf("push failed: %v", err, zap.Int("try", tries))
				} else {
					break
				}
				time.Sleep(3 * time.Second)
			}
		}

	},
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
		"file holding the Gitea admin password, or - for stdin (generated if not set) [env PIVOT_PASSWD]")
	runCmd.Flags().StringP("remote", "r", "git.local.net", "remote repository [env PIVOT_REMOTE]")
	if err := viper.BindPFlag("PIVOT_REMOTE", runCmd.Flags().Lookup("remote")); err != nil {
		panic(err)
	}
	runCmd.Flags().String("argocd-host", "argocd.local.net",
		"host Argo CD is served at, for SSO through Gitea [env PIVOT_ARGOCD_HOST]")
	if err := viper.BindPFlag("PIVOT_ARGOCD_HOST", runCmd.Flags().Lookup("argocd-host")); err != nil {
		panic(err)
	}
	runCmd.Flags().StringP("user", "u", "pivot", "remote user [env PIVOT_USER]")
	if err := viper.BindPFlag("PIVOT_USER", runCmd.Flags().Lookup("user")); err != nil {
		panic(err)
	}
	runCmd.Flags().BoolP("dry-run", "d", false, "dry run")
	if err := viper.BindPFlag("PIVOT_DRY_RUN", runCmd.Flags().Lookup("dry-run")); err != nil {
		panic(err)
	}
	runCmd.Flags().StringP("namespace", "n", kubernetes.DefaultNamespace,
		"namespace for Gitea and pivot's secrets [env PIVOT_NAMESPACE]")
	if err := viper.BindPFlag("PIVOT_NAMESPACE", runCmd.Flags().Lookup("namespace")); err != nil {
		panic(err)
	}
	runCmd.Flags().BoolP("valkey", "k", false, "enable valkey support")
	if err := viper.BindPFlag("PIVOT_VALKEY", runCmd.Flags().Lookup("valkey")); err != nil {
		panic(err)
	}
}
