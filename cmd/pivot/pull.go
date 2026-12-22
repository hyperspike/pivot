package main

import (
	"context"
	"errors"
	"fmt"
	"io"

	"github.com/go-git/go-git/v5/plumbing"
	"github.com/spf13/cobra"
	"github.com/spf13/viper"
	"go.uber.org/zap"

	"hyperspike.io/pivot/internal/git"
	"hyperspike.io/pivot/internal/kubernetes"
)

var pullCmd = &cobra.Command{
	Use:   "pull",
	Short: "fetch the infra repo from the forge and fast-forward main",
	Long: `pivot pull fetches every branch of the infra repo from the forge, and
fast-forwards main to the forge's, so it has what's been merged. It reaches the
forge through a port-forward of its own, as the admin user, as pivot commit
does, so it needs neither pivot proxy nor the forge's --remote host.

If another branch is checked out, and the forge's copy of it has commits it
doesn't, from the forge's web editor say, it's fast-forwarded too. --main then
checks main out, as you'd do once the branch's pull request is merged.

A branch that's checked out moves with the worktree, which mustn't have changes
to tracked files. A branch with commits the forge's doesn't have is left as it
is: pivot pull only fast-forwards.`,
	Args: cobra.NoArgs,
	Run: func(cmd *cobra.Command, args []string) {
		ctx := context.TODO()
		log := getLogger(cmd)
		dir, _ := cmd.Flags().GetString("dir")
		toMain, _ := cmd.Flags().GetBool("main")
		kubeContext := viper.GetString("PIVOT_CONTEXT")
		if err := pullInfra(ctx, log, cmd.OutOrStdout(), pullOptions{
			dir: dir, toMain: toMain,
			connect: forgeConnector(ctx, log, kubeContext, flagOrEnv(cmd, "namespace", "PIVOT_NAMESPACE"),
				flagOrEnv(cmd, "user", "PIVOT_USER"), cmd.Flag("password-file").Value.String()),
		}); err != nil {
			log.Fatalw("pivot pull failed", "error", err)
		}
	},
}

type pullOptions struct {
	dir    string
	toMain bool
	// connect reaches the forge. Call the func it returns when done with it.
	connect func() (*forgeRemote, func(), error)
}

// pullInfra fetches the infra repo from the forge and fast-forwards main,
// and the branch that's checked out.
func pullInfra(ctx context.Context, log *zap.SugaredLogger, out io.Writer, o pullOptions) error {
	repo, err := git.OpenRepo(ctx, log, o.dir)
	if err != nil {
		return err
	}
	current, err := repo.Branch()
	if err != nil {
		return err
	}
	main := plumbing.Main.Short()
	if o.toMain && current != main {
		// Before anything's fetched, so a worktree that can't switch
		// fails at once.
		if err := repo.Clean(); err != nil {
			return fmt.Errorf("%w; commit or stash them before --main", err)
		}
	}

	forge, stop, err := o.connect()
	if err != nil {
		return err
	}
	defer stop()
	if err := repo.Fetch(localRemote, forge.repoURL, forge.user, forge.pass, forge.ca); err != nil {
		return fmt.Errorf("fetching from the forge: %w", err)
	}

	move, err := repo.FastForward(main, localRemote)
	if errors.Is(err, git.ErrDiverged) {
		return fmt.Errorf("%w. The forge doesn't take pushes to main: move them to a branch, "+
			"then reset main to %s/main", err, localRemote)
	}
	if err != nil {
		return err
	}
	reportMove(out, main, move)

	if current != main {
		move, err := repo.FastForward(current, localRemote)
		switch {
		case errors.Is(err, git.ErrDiverged):
			printf(out, "%s isn't pulled: %v\n", current, err)
		case err != nil:
			return err
		default:
			reportMove(out, current, move)
		}
		if !o.toMain {
			printf(out, "%s is checked out; pivot pull --main checks main out.\n", current)
			return nil
		}
		if err := repo.Switch(main); err != nil {
			return err
		}
		printf(out, "Checked main out.\n")
	}
	return nil
}

// reportMove says how far FastForward moved branch.
func reportMove(out io.Writer, branch string, m *git.Move) {
	if m == nil {
		printf(out, "%s is up to date.\n", branch)
		return
	}
	commits := "commits"
	if m.Commits == 1 {
		commits = "commit"
	}
	printf(out, "%s: %s..%s, %d new %s.\n", branch, m.From.String()[:7], m.To.String()[:7], m.Commits, commits)
}

func init() {
	rootCmd.AddCommand(pullCmd)
	pullCmd.Flags().String("dir", repoDir, "the infra repo pivot run made")
	pullCmd.Flags().Bool("main", false, "check main out after pulling")
	pullCmd.Flags().StringP("namespace", "n", kubernetes.DefaultNamespace,
		"namespace passed to pivot run [env PIVOT_NAMESPACE]")
	pullCmd.Flags().StringP("user", "u", "pivot", "forge admin passed to pivot run [env PIVOT_USER]")
	pullCmd.Flags().String("password-file", "",
		"file holding the forge admin password, or - for stdin; read from the cluster if not set [env PIVOT_PASSWD]")
}
