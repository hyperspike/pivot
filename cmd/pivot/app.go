package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/spf13/cobra"
	"github.com/spf13/viper"
	"go.uber.org/zap"

	"hyperspike.io/pivot/internal/git"
	"hyperspike.io/pivot/internal/kubernetes"
)

var appCmd = &cobra.Command{
	Use:   "app",
	Short: "manage the apps in an infra repo",
}

var appAddCmd = &cobra.Command{
	Use:   "add <name>",
	Short: "scaffold an app's directory in the infra repo",
	Long: `pivot app add scaffolds an app in the infra repo pivot run made: a directory,
<name>/, with a Namespace and a kustomization that sets it, and an element for
it in the apps ApplicationSet in init/init.yaml. Put the app's manifests in the
directory and list them in its kustomization.

The apps' Applications are in their own AppProject, apps, which pivot app add
adds to init/init.yaml the first time. It's narrower than the pivot AppProject
the platform is in: it syncs only from the infra repo, only to the apps'
namespaces, and allows no cluster-scoped kind but Namespace. It keeps the
pivot AppProject's sourceIntegrity, so Argo CD syncs only signed commits.

--secrets, in a repo bootstrapped with --secrets openbao, also commits the
namespace's eso-reader ServiceAccount and an openbao SecretStore, for
ExternalSecrets to read secret/<namespace>/* from OpenBao, and adds the
namespace to the Vault resource's caNamespaces, so the store can check
OpenBao's certificate.

Argo CD's credentials for the infra repo are scoped to the pivot AppProject, so
pivot app add also gives the apps AppProject a copy, infra-repo-apps, on the
cluster of the current (or --context) kubeconfig context. It's the only thing it
changes on the cluster, and is left alone once it's there.

Like pivot upgrade, it commits to a new branch, which you push and merge
through a pull request. It works from
main, which must have everything the forge's main has, as of the last fetch.

--dry-run prints the files it would commit, and commits nothing.`,
	Args: cobra.ExactArgs(1),
	Run: func(cmd *cobra.Command, args []string) {
		log := getLogger(cmd)
		dir, _ := cmd.Flags().GetString("dir")
		branch, _ := cmd.Flags().GetString("branch")
		namespace, _ := cmd.Flags().GetString("app-namespace")
		secrets, _ := cmd.Flags().GetBool("secrets")
		dryRun, _ := cmd.Flags().GetBool("dry-run")
		if namespace == "" {
			namespace = args[0]
		}
		if branch == "" {
			branch = "app-" + args[0]
		}
		ctx := context.TODO()
		if err := addApp(ctx, log, cmd.OutOrStdout(), appOptions{
			dir: dir, branch: branch, secrets: secrets, dryRun: dryRun,
			app: git.App{Name: args[0], Namespace: namespace},
			repoSecret: func(project string) error {
				k8s, err := kubernetes.NewK8s(ctx, log, viper.GetString("PIVOT_CONTEXT"), kubernetes.DefaultNamespace, false)
				if err != nil {
					return err
				}
				return k8s.CreateRepoSecretFor(project)
			},
		}); err != nil {
			log.Fatalw("pivot app add failed", "error", err)
		}
	},
}

type appOptions struct {
	dir, branch string
	app         git.App
	secrets     bool
	dryRun      bool
	// repoSecret gives an AppProject's Applications Argo CD's
	// credentials for the infra repo, on the cluster.
	repoSecret func(project string) error
}

// addApp commits app's scaffold to a new branch, or, in a dry run, prints it.
func addApp(ctx context.Context, log *zap.SugaredLogger, out io.Writer, o appOptions) error {
	if err := o.app.Validate(); err != nil {
		return err
	}
	repo, err := git.OpenRepo(ctx, log, o.dir)
	if err != nil {
		return err
	}
	if err := readyToBranch(repo, o.dir, o.branch, o.dryRun); err != nil {
		return err
	}
	files, err := appScaffold(repo, o)
	if err != nil {
		return err
	}
	if o.dryRun {
		printFiles(out, files)
		printf(out, "# and, on the cluster, Argo CD's credentials for the infra repo, for the %s AppProject\n",
			git.AppsProject)
		return nil
	}
	// Argo CD's credentials for the infra repo are scoped to the pivot
	// AppProject, so the apps one needs its own. They aren't in git, so
	// they're made on the cluster, before anything is committed.
	if err := o.repoSecret(git.AppsProject); err != nil {
		return fmt.Errorf("giving the %s AppProject Argo CD's credentials for the infra repo: %w", git.AppsProject, err)
	}
	msg := fmt.Sprintf("Add the %s app\n\nIn the apps AppProject, deploying to the %s namespace.",
		o.app.Name, o.app.Namespace)
	if o.secrets {
		msg += "\nWith an eso-reader ServiceAccount and an openbao SecretStore."
	}
	if err := onBranch(repo, o.branch, func() error { return repo.Commit(msg, files) }); err != nil {
		return err
	}
	printf(out, `Committed %s/ to branch %s in %s/. Add the app's manifests to it, list them
in %s/kustomization.yaml, and commit them to the branch. Then push it and open a
pull request:

  pivot proxy &
  git -C %s push local %s
  # open a pull request at https://localhost:3000/infra/infra

Merge it with a merge commit or a squash, which Gitea signs. Argo CD syncs init
first, which adds the %s Application to the apps ApplicationSet.
`, o.app.Name, o.branch, o.dir, o.app.Name, o.dir, o.branch, o.app.Name)
	if o.secrets {
		printf(out, `
Write the app's secrets to OpenBao under secret/%s/, such as:

  bao kv put secret/%s/db password=...

and read them with ExternalSecrets whose secretStoreRef is the %s SecretStore.
See "Adding an app's secret" in docs/secrets.md.
`, o.app.Namespace, o.app.Namespace, kubernetes.SecretStoreName)
	}
	return nil
}

// appScaffold returns the files, by their path in the repo, that add
// o.app: its new directory, init/init.yaml, and with --secrets the Vault
// resource's file.
func appScaffold(repo *git.Spool, o appOptions) (map[string][]byte, error) {
	initYAML, err := repo.ReadFile(git.InitFile)
	if err != nil {
		return nil, err
	}
	if err := git.CheckApp(initYAML, kubernetes.Project, o.app); err != nil {
		return nil, err
	}
	if _, err := os.Stat(filepath.Join(o.dir, o.app.Name)); err == nil {
		return nil, fmt.Errorf("%w: %s/%s already exists", git.ErrNotApp, o.dir, o.app.Name)
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	if initYAML, err = git.AddApp(initYAML, kubernetes.Project, kubernetes.INIT, o.app); err != nil {
		return nil, err
	}
	objects := map[string][]byte{}
	files := map[string][]byte{git.InitFile: initYAML}
	if o.secrets {
		vault, err := repo.ReadFile(git.OpenBaoFile)
		if errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("--secrets needs OpenBao, and %s has no %s: "+
				"the repo wasn't bootstrapped with --secrets openbao", o.dir, git.OpenBaoFile)
		}
		if err != nil {
			return nil, err
		}
		if vault, _, err = git.AddCANamespace(vault, git.OpenBaoFile, o.app.Namespace); err != nil {
			return nil, err
		}
		files[git.OpenBaoFile] = vault
		if objects["secrets.yaml"], err = kubernetes.AppSecretsYAML(o.app.Namespace); err != nil {
			return nil, err
		}
	}
	dir, err := git.AppFiles(o.app, objects)
	if err != nil {
		return nil, err
	}
	for name, content := range dir {
		files[name] = content
	}
	return files, nil
}

// printFiles writes each of files, by its path, to out.
func printFiles(out io.Writer, files map[string][]byte) {
	names := make([]string, 0, len(files))
	for name := range files {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		printf(out, "# %s\n%s\n", name, strings.TrimRight(string(files[name]), "\n"))
	}
}

func init() {
	rootCmd.AddCommand(appCmd)
	appCmd.AddCommand(appAddCmd)
	appAddCmd.Flags().String("dir", repoDir, "the infra repo pivot run made")
	appAddCmd.Flags().String("branch", "", "branch to commit to; it must not exist (default app-<name>)")
	appAddCmd.Flags().String("app-namespace", "", "the namespace the app deploys to (default <name>)")
	appAddCmd.Flags().Bool("secrets", false, "add a SecretStore for the app's secrets in OpenBao")
	appAddCmd.Flags().BoolP("dry-run", "d", false, "print the files it would commit, and commit nothing")
}
