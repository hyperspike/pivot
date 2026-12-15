package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	gogit "github.com/go-git/go-git/v5"
	"github.com/spf13/cobra"
	"github.com/spf13/viper"
	"golang.org/x/term"

	"hyperspike.io/pivot/internal/kubernetes"
)

var uninstallCmd = &cobra.Command{
	Use:   "uninstall",
	Short: "remove what pivot run installed from the cluster",
	Long: `pivot uninstall removes Gitea, Argo CD, the operators and cert-manager from
the cluster, in an order that lets each operator finalize its objects before
it goes:

  1. Argo CD's controllers, scaled to zero, then its Applications,
     ApplicationSets and AppProjects without their finalizers, so Argo CD
     stops reconciling and deletes nothing itself.
  2. Gitea's users, orgs, repos and OAuth apps, then the Forge, then Gitea's
     namespace, while forge-operator and CloudNativePG still run.
  3. The operators' other custom resources, then each operator, then Argo CD.
  4. cert-manager's custom resources, such as the pivot CA, then cert-manager.
  5. The components' CRDs, last.

It finds pivot's objects by the Argo CD Application that tracks them, or,
for ones no Application tracks, by pivot having applied them. It prints
what it will delete and asks first; --yes skips that, and --dry-run only
prints it.

If Argo CD manages Applications that aren't pivot's, it stops: removing
Argo CD would leave what they deployed unmanaged. --force removes their
Applications without deleting what they deployed.

Gitea holds the only copy of the infra repo other than infra/. pivot
uninstall keeps infra/ unless --remove-repo is given, which refuses if infra/
has commits Gitea doesn't.`,
	Args: cobra.NoArgs,
	Run: func(cmd *cobra.Command, args []string) {
		if err := uninstall(cmd); err != nil {
			fmt.Fprintln(os.Stderr, "pivot uninstall:", err)
			os.Exit(1)
		}
	},
}

// errDeclined is the error when the user doesn't confirm.
var errDeclined = errors.New("not confirmed; nothing was deleted")

func uninstall(cmd *cobra.Command) error {
	ctx := context.TODO()
	log := quietLogger(cmd)
	out := cmd.OutOrStdout()
	flags := cmd.Flags()
	dryRun, _ := flags.GetBool("dry-run")
	yes, _ := flags.GetBool("yes")
	force, _ := flags.GetBool("force")
	removeRepo, _ := flags.GetBool("remove-repo")
	asJSON := cmd.Flag("format").Value.String() == "json"
	if asJSON && !dryRun && !yes {
		return errors.New("-f json can't ask for confirmation; add --dry-run or --yes")
	}

	k8s, err := kubernetes.NewK8s(ctx, log, viper.GetString("PIVOT_CONTEXT"),
		flagOrEnv(cmd, "namespace", envOf["namespace"]), false)
	if err != nil {
		return fmt.Errorf("loading the kubeconfig: %w", err)
	}
	kubeContext, err := kubernetes.ContextName()
	if err != nil {
		return err
	}
	plan, err := k8s.PlanUninstall()
	if err != nil {
		return err
	}
	// infra/ is checked before anything is deleted, so --remove-repo
	// can't be refused halfway through.
	repo := repoState(repoDir)
	if removeRepo && repo.unpushed != "" {
		return fmt.Errorf("--remove-repo: %s; push it first, or remove %s/ yourself", repo.unpushed, repoDir)
	}

	if asJSON {
		enc := json.NewEncoder(out)
		enc.SetIndent("", "  ")
		if err := enc.Encode(plan); err != nil {
			return err
		}
	} else {
		printPlan(out, kubeContext, plan, repo)
	}
	if len(plan.Kept) > 0 && !force {
		return fmt.Errorf("this cluster is a crucible hub. pivot uninstall leaves %s and its Clusters, "+
			"NodePools and Seeds, but removes the Argo CD and cert-manager it relies on. Remove crucible first "+
			"(see docs/teardown.md), or give --force to leave it running without them",
			strings.Join(plan.Kept, ", "))
	}
	if len(plan.UserApps) > 0 && !force {
		return fmt.Errorf("%d of Argo CD's Applications aren't pivot's: %s. "+
			"Removing Argo CD leaves what they deployed unmanaged; move them first, or give --force",
			len(plan.UserApps), strings.Join(plan.UserApps, ", "))
	}
	if plan.Empty() {
		if !asJSON {
			printf(out, "Nothing of pivot's found on the cluster.\n")
		}
		return removeRepoDir(out, removeRepo && !dryRun, asJSON)
	}
	if dryRun {
		return nil
	}
	if !yes {
		if err := confirm(cmd.InOrStdin(), out, kubeContext); err != nil {
			return err
		}
	}
	err = k8s.Uninstall(plan, func(s kubernetes.Stage) {
		if !asJSON {
			printf(out, "==> %s (%d)\n", s.Name, len(s.Objects))
		}
	})
	if err != nil {
		return fmt.Errorf("%w\nNothing after this stage was deleted. Fix what it's waiting on, "+
			"then run pivot uninstall again: it picks up what's left", err)
	}
	if !asJSON {
		printf(out, "pivot is uninstalled.\n")
		if len(plan.Retained) > 0 {
			printf(out, "These PersistentVolumes were kept by their reclaim policy; delete them "+
				"with kubectl delete pv if you don't need them:\n")
			for _, pv := range plan.Retained {
				printf(out, "  %s\n", pv)
			}
		}
	}
	return removeRepoDir(out, removeRepo, asJSON)
}

// repo is what pivot uninstall found of the infra repo.
type repo struct {
	// exists is whether there's a repo at all.
	exists bool
	// unpushed says what's in it that Gitea doesn't have, if anything:
	// that's lost with Gitea.
	unpushed string
}

// repoState reports on the infra repo at dir.
func repoState(dir string) repo {
	r, err := gogit.PlainOpen(dir)
	if errors.Is(err, gogit.ErrRepositoryNotExists) {
		return repo{}
	}
	if err != nil {
		return repo{exists: true, unpushed: "can't read it: " + err.Error()}
	}
	unpushed, known, err := unpushedCommits(r, "local")
	switch {
	case err != nil:
		return repo{exists: true, unpushed: "can't compare it with Gitea's: " + err.Error()}
	case !known:
		return repo{exists: true, unpushed: dir + "/ has never been pushed to or fetched from Gitea"}
	case len(unpushed) > 0:
		return repo{exists: true,
			unpushed: fmt.Sprintf("%s/ has %d commit(s) Gitea doesn't", dir, len(unpushed))}
	}
	return repo{exists: true}
}

// printPlan writes what pivot uninstall will delete.
func printPlan(w io.Writer, kubeContext string, t *kubernetes.Teardown, r repo) {
	printf(w, "pivot uninstall, context %q\n\n", kubeContext)
	if len(t.Kept) > 0 {
		printf(w, "Left running, with everything of theirs:\n")
		for _, c := range t.Kept {
			printf(w, "  %s\n", c)
		}
		printf(w, "\n")
	}
	if len(t.UserApps) > 0 {
		printf(w, "Applications that aren't pivot's; what they deployed is left unmanaged:\n")
		for _, a := range t.UserApps {
			printf(w, "  %s\n", a)
		}
		printf(w, "\n")
	}
	for i, s := range t.Stages {
		printf(w, "%d. %s\n", i+1, s.Name)
		for _, o := range s.Stop {
			printf(w, "     scale to zero: %s\n", o.String())
		}
		for _, o := range s.Objects {
			printf(w, "     %s\n", o.String())
		}
	}
	if len(t.Retained) > 0 {
		printf(w, "\nPersistentVolumes their reclaim policy keeps, which stay after their namespace goes:\n")
		for _, pv := range t.Retained {
			printf(w, "  %s\n", pv)
		}
	}
	if len(t.Skipped) > 0 {
		printf(w, "\nWARNING: couldn't read %s, so objects of those weren't looked for.\n",
			strings.Join(t.Skipped, ", "))
	}
	switch {
	case !r.exists:
		printf(w, "\nThere's no %s/ here. Gitea holds the infra repo, and it's about to go.\n", repoDir)
	case r.unpushed != "":
		printf(w, "\nWARNING: %s, and Gitea is about to go.\n", r.unpushed)
	}
	printf(w, "\n")
}

// confirm asks the user to type the context's name.
func confirm(in io.Reader, out io.Writer, kubeContext string) error {
	if f, ok := in.(*os.File); ok && !term.IsTerminal(int(f.Fd())) {
		return errors.New("not a terminal, so it can't ask; give --yes to delete without asking")
	}
	printf(out, "Type the context's name, %s, to delete all of this: ", kubeContext)
	line, err := bufio.NewReader(in).ReadString('\n')
	if err != nil && !errors.Is(err, io.EOF) {
		return err
	}
	if strings.TrimSpace(line) != kubeContext {
		return errDeclined
	}
	return nil
}

// removeRepoDir removes infra/ if remove is set.
func removeRepoDir(out io.Writer, remove, quiet bool) error {
	if !remove {
		return nil
	}
	if err := os.RemoveAll(repoDir); err != nil {
		return fmt.Errorf("removing %s/: %w", repoDir, err)
	}
	if !quiet {
		printf(out, "Removed %s/.\n", repoDir)
	}
	return nil
}

func init() {
	rootCmd.AddCommand(uninstallCmd)
	f := uninstallCmd.Flags()
	f.StringP("namespace", "n", kubernetes.DefaultNamespace, "namespace passed to pivot run [env PIVOT_NAMESPACE]")
	f.BoolP("dry-run", "d", false, "only print what would be deleted")
	f.BoolP("yes", "y", false, "don't ask before deleting")
	f.Bool("force", false, "uninstall even if Argo CD manages Applications that aren't pivot's, leaving "+
		"what they deployed in place")
	f.Bool("remove-repo", false, "remove "+repoDir+"/ too, once the cluster is clean; refused if it has "+
		"commits Gitea doesn't")
}
