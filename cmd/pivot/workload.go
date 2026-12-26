package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"strings"

	"github.com/spf13/cobra"
	"github.com/spf13/viper"
	"go.uber.org/zap"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"hyperspike.io/pivot/internal/git"
	"hyperspike.io/pivot/internal/kubernetes"
)

var workloadCmd = &cobra.Command{
	Use:   "workload",
	Short: "manage workload clusters' access to a hub",
}

var workloadAddCmd = &cobra.Command{
	Use:   "add <cluster>",
	Short: "give a workload cluster a git repo on the hub, and read-only access to it",
	Long: `pivot workload add gives a workload cluster a repo of its own in the hub's
Gitea, workloads/<cluster>, and a Gitea user that can read that repo and
nothing else. It needs a hub: a cluster pivot run --crucible set up.

It commits the forge-operator objects to workloads/<cluster>/git.yaml in the
infra repo, on a new branch, and changes nothing that's running. Review the
branch, push it, and merge it through a pull request with a merge commit or a
squash, which Gitea signs. forge-operator then makes the repo and the user,
and writes the user's token to the Secret <cluster>-git in the namespace
workloads.

It works from main, which must have everything the forge's main has, as of
the last fetch: pull it first. When it's done, main is checked out again.`,
	Args: cobra.ExactArgs(1),
	Run: func(cmd *cobra.Command, args []string) {
		log := getLogger(cmd)
		dir, _ := cmd.Flags().GetString("dir")
		branch, _ := cmd.Flags().GetString("branch")
		if err := addWorkload(context.TODO(), log, cmd.OutOrStdout(), args[0], dir, branch); err != nil {
			log.Fatalw("pivot workload add failed", "error", err)
		}
	},
}

// gitServer is how the infra repo says workload clusters reach Gitea.
type gitServer struct {
	// host is the workload clusters' hostname for it, namespace where it
	// runs, and forge the Forge's name.
	host, namespace, forge string
}

// errNoWorkloadGit is returned for an infra repo that doesn't serve git to
// workload clusters.
var errNoWorkloadGit = errors.New("the infra repo doesn't serve git to workload clusters")

// workloadGitServer reads how workload clusters reach the forge from rf,
// the infra repo's Forge and its file.
func workloadGitServer(rf repoForge) (gitServer, error) {
	objs, err := manifestObjects(rf.data)
	if err != nil {
		return gitServer{}, fmt.Errorf("%s: %w", rf.file, err)
	}
	for _, o := range objs {
		if o.GetName() != kubernetes.WorkloadGitIngress {
			continue
		}
		switch o.GetKind() {
		case "Ingress":
		case "HTTPRoute":
			// pivot's route has the one host, its Gateway listener's.
			hosts, _, _ := unstructured.NestedStringSlice(o.Object, "spec", "hostnames")
			if len(hosts) == 0 || hosts[0] == "" {
				return gitServer{}, fmt.Errorf("%s: the HTTPRoute %s has no hostname", rf.file, kubernetes.WorkloadGitIngress)
			}
			return gitServer{host: hosts[0], namespace: o.GetNamespace(), forge: rf.forge.GetName()}, nil
		default:
			continue
		}
		rules, _, _ := unstructured.NestedSlice(o.Object, "spec", "rules")
		for _, r := range rules {
			rule, _ := r.(map[string]interface{})
			if host, _, _ := unstructured.NestedString(rule, "host"); host != "" {
				return gitServer{host: host, namespace: o.GetNamespace(), forge: rf.forge.GetName()}, nil
			}
		}
		return gitServer{}, fmt.Errorf("%s: the Ingress %s has no host", rf.file, kubernetes.WorkloadGitIngress)
	}
	return gitServer{}, errNoWorkloadGit
}

func addWorkload(ctx context.Context, log *zap.SugaredLogger, out io.Writer, name, dir, branch string) error {
	w, err := kubernetes.NewWorkload(name)
	if err != nil {
		return err
	}
	if branch == "" {
		branch = "pivot-workload-" + w.Name
	}
	repo, err := git.OpenRepo(ctx, log, dir)
	if err != nil {
		return err
	}
	if err := readyToUpgrade(repo, upgradeOptions{dir: dir, branch: branch}); err != nil {
		return err
	}
	rf, err := findRepoForge(repo)
	if err != nil {
		return err
	}
	server, err := workloadGitServer(rf)
	if errors.Is(err, errNoWorkloadGit) {
		return fmt.Errorf("%w: it isn't a hub's, or an earlier pivot made it; "+
			"see \"Workload clusters' git\" in docs/workflow.md", err)
	}
	if err != nil {
		return err
	}
	file := path.Join(w.Name, "git.yaml")
	if _, err := repo.ReadFile(path.Join(kubernetes.Workloads, file)); err == nil {
		return fmt.Errorf("%s is already in the infra repo", path.Join(kubernetes.Workloads, file))
	} else if !os.IsNotExist(err) {
		return err
	}
	objects, err := w.YAML(server.forge, server.namespace, server.host)
	if err != nil {
		return err
	}
	if err := onBranch(repo, branch, func() error {
		return repo.AddToKustomization(kubernetes.Workloads, file, "resources", objects)
	}); err != nil {
		return err
	}
	printf(out, `Committed to branch %[1]s in %[2]s/. Review it, then push it and open a pull request:

  pivot proxy &
  git -C %[2]s push local %[1]s
  # open a pull request at https://localhost:3000/infra/infra

Merge it with a merge commit or a squash, not a fast-forward or rebase. Then
%[3]s can pull:

  repo       %[4]s
  user       %[5]s, which can only read that repo
  token      Secret %[6]s/%[7]s, key token
  CA         ConfigMap %[6]s/%[8]s, key ca.crt
`, branch, dir, w.Name, kubernetes.WorkloadRepoURL(server.host, w.Name), w.User,
		kubernetes.Workloads, w.TokenSecret, kubernetes.WorkloadGitCA)
	return nil
}

// workloadGit is the workload clusters' way to Gitea that the flags of pivot
// run ask for.
func workloadGit() kubernetes.WorkloadGit {
	w := kubernetes.WorkloadGit{Host: viper.GetString("PIVOT_WORKLOAD_GIT_HOST")}
	for _, a := range strings.Split(viper.GetString("PIVOT_WORKLOAD_ALLOW_FROM"), ",") {
		if a = strings.TrimSpace(a); a != "" {
			w.AllowFrom = append(w.AllowFrom, a)
		}
	}
	return w
}

func init() {
	rootCmd.AddCommand(workloadCmd)
	workloadCmd.AddCommand(workloadAddCmd)
	workloadAddCmd.Flags().String("dir", repoDir, "the infra repo pivot run made")
	workloadAddCmd.Flags().String("branch", "",
		"branch to commit to; it must not exist (default \"pivot-workload-<cluster>\")")
}
