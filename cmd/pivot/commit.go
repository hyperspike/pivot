package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"

	gogit "github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/spf13/cobra"
	"github.com/spf13/viper"
	"go.uber.org/zap"

	"hyperspike.io/pivot/internal/git"
	"hyperspike.io/pivot/internal/kubernetes"
)

// infraRepoPath is the infra repo's owner and name in the forge.
const infraRepoPath = kubernetes.ChartsOwner + "/infra"

var commitCmd = &cobra.Command{
	Use:   "commit",
	Short: "commit the infra repo's changes, push them to the forge and open a pull request",
	Long: `pivot commit commits the changes in the infra repo pivot run made, pushes
the branch to the forge, and opens a pull request for it into main. It reaches
the forge through a port-forward of its own, as the admin user, so it needs
neither pivot proxy nor the forge's --remote host to be reachable.

On main, it commits the changes, untracked files among them, to a new branch,
--branch, named after -m's first line if not set, and leaves it checked out.
main must have everything the forge's main has, as of the last fetch. With no
changes, --branch names a branch there already, such as one pivot upgrade or
pivot app add made, to push.

On another branch, it commits the changes, if there are any, to that branch,
then pushes it.

It signs the commit as git commit would: if commit.gpgsign is set, with
gpg.program (gpg by default) and user.signingkey, or the author's identity, as
git's config has them. -S signs whatever commit.gpgsign says, with the key
-S=<key> or --gpg-sign=<key> names if one is given, and --no-gpg-sign doesn't
sign. Only gpg.format openpgp
is supported. Argo CD doesn't need the commit signed: it checks the merge
commit, which the forge signs.

The pull request is reused if one is open for the branch already, so commit
again to add to it. --no-pr pushes without one. Merge it on the forge with a
merge commit or a squash: Argo CD only syncs commits the forge signs.`,
	Args: cobra.NoArgs,
	Run: func(cmd *cobra.Command, args []string) {
		ctx := context.TODO()
		log := getLogger(cmd)
		dir, _ := cmd.Flags().GetString("dir")
		branch, _ := cmd.Flags().GetString("branch")
		message, _ := cmd.Flags().GetString("message")
		title, _ := cmd.Flags().GetString("title")
		noPR, _ := cmd.Flags().GetBool("no-pr")
		sign, err := signOptions(cmd)
		if err != nil {
			log.Fatalw("pivot commit failed", "error", err)
		}
		kubeContext := viper.GetString("PIVOT_CONTEXT")
		namespace := flagOrEnv(cmd, "namespace", "PIVOT_NAMESPACE")
		user := flagOrEnv(cmd, "user", "PIVOT_USER")
		passwordFile := cmd.Flag("password-file").Value.String()
		if err := commitInfra(ctx, log, cmd.OutOrStdout(), commitOptions{
			dir: dir, branch: branch, message: message, title: title, noPR: noPR, sign: sign,
			connect: forgeConnector(ctx, log, kubeContext, namespace, user, passwordFile),
		}); err != nil {
			log.Fatalw("pivot commit failed", "error", err)
		}
	},
}

// forgeConnector returns a connect func that reaches the forge in
// namespace through a port-forward of its own, as user, whose password is
// in passwordFile, PIVOT_PASSWD or the cluster.
func forgeConnector(ctx context.Context, log *zap.SugaredLogger,
	kubeContext, namespace, user, passwordFile string) func() (*forgeRemote, func(), error) {
	return func() (*forgeRemote, func(), error) {
		k8s, err := kubernetes.NewK8s(ctx, log, kubeContext, namespace, false)
		if err != nil {
			return nil, nil, err
		}
		pass, err := upgradePassword(k8s, passwordFile, user)
		if err != nil {
			return nil, nil, err
		}
		conn, stop, err := forwardForge(ctx, log, k8s, kubeContext)
		if err != nil {
			return nil, nil, err
		}
		base := "https://" + conn.host
		return &forgeRemote{
			repoURL: base + "/" + infraRepoPath + ".git",
			apiURL:  base + "/api/v1",
			client:  conn.client,
			ca:      conn.ca,
			user:    user,
			pass:    pass,
		}, stop, nil
	}
}

type commitOptions struct {
	dir, branch    string
	message, title string
	noPR           bool
	sign           git.SignOptions
	// connect reaches the forge, once there's something to push. Call
	// the func it returns when done with it.
	connect func() (*forgeRemote, func(), error)
}

// forgeRemote is the forge's infra repo and API, as connect reaches them.
type forgeRemote struct {
	repoURL, apiURL string
	client          *http.Client
	ca              []byte
	user, pass      string
}

// commitInfra commits the infra repo's changes to a branch, pushes it, and
// opens a pull request for it, or finds the one that's open.
func commitInfra(ctx context.Context, log *zap.SugaredLogger, out io.Writer, o commitOptions) error {
	repo, err := git.OpenRepo(ctx, log, o.dir)
	if err != nil {
		return err
	}
	branch, err := commitToBranch(out, repo, o)
	if err != nil {
		return err
	}
	commits, err := repo.BranchCommits(branch, localRemote)
	if err != nil {
		return err
	}
	if len(commits) == 0 {
		return fmt.Errorf("branch %s has no commits main doesn't: nothing to push", branch)
	}

	forge, stop, err := o.connect()
	if err != nil {
		return fmt.Errorf("reaching the forge to push %s, which is committed; run pivot commit again to push it: %w",
			branch, err)
	}
	defer stop()
	if err := repo.PushBranch(localRemote, forge.repoURL, branch, forge.user, forge.pass, forge.ca); err != nil {
		if errors.Is(err, gogit.ErrNonFastForwardUpdate) {
			return fmt.Errorf("pushing %s: %w; the forge's %s has commits yours doesn't: pull them first, "+
				"with pivot proxy running: git -C %s pull local %s", branch, err, branch, o.dir, branch)
		}
		return fmt.Errorf("pushing %s: %w", branch, err)
	}
	printf(out, "Pushed %s to the forge.\n", branch)
	if o.noPR {
		printf(out, "Open a pull request for it into main at https://localhost:3000/%s, with pivot proxy running.\n",
			infraRepoPath)
		return nil
	}

	pr, created, err := pullRequest(forge, branch, prTitle(o.title, commits), prBody(commits))
	if err != nil {
		return fmt.Errorf("opening a pull request for %s, which is pushed: %w", branch, err)
	}
	if created {
		printf(out, "Opened pull request #%d:\n", pr.Number)
	} else {
		printf(out, "Pull request #%d was open already, and has the new commits:\n", pr.Number)
	}
	printf(out, `
  %s

or https://localhost:3000/%s/pulls/%d with pivot proxy running. Merge it with
a merge commit or a squash, which the forge signs, and Argo CD syncs it.
`, pr.HTMLURL, infraRepoPath, pr.Number)
	return nil
}

// commitToBranch commits the worktree's changes, if there are any, to the
// branch commitInfra pushes, and returns it.
func commitToBranch(out io.Writer, repo *git.Spool, o commitOptions) (string, error) {
	current, err := repo.Branch()
	if err != nil {
		return "", err
	}
	changes, err := repo.Changes()
	if err != nil {
		return "", err
	}
	if len(changes) > 0 && strings.TrimSpace(o.message) == "" {
		return "", fmt.Errorf("%s has changes to commit: %s; pass -m with a message for them",
			o.dir, strings.Join(changes, ", "))
	}
	var signer gogit.Signer
	if len(changes) > 0 {
		// Before any branch is made, so a signing setup that can't work
		// changes nothing.
		if signer, err = repo.Signer(o.sign); err != nil {
			return "", err
		}
	}
	branch := o.branch
	if current != plumbing.Main.Short() {
		if branch != "" && branch != current {
			return "", fmt.Errorf("--branch is %s, but %s is checked out; check %s out, or leave --branch out",
				branch, current, branch)
		}
		if len(changes) > 0 {
			return current, commitAll(out, repo, current, o.message, signer)
		}
		if o.message != "" {
			printf(out, "Nothing to commit; pushing %s as it is.\n", current)
		}
		return current, nil
	}

	if len(changes) == 0 {
		if branch == "" {
			return "", fmt.Errorf("nothing to commit on main, which the forge doesn't take pushes to; " +
				"make changes, or pass --branch to push a branch")
		}
		ok, err := repo.HasBranch(branch)
		if err != nil {
			return "", err
		}
		if !ok {
			return "", fmt.Errorf("nothing to commit, and there's no branch %s to push", branch)
		}
		return branch, nil
	}
	if branch == "" {
		if branch = branchName(o.message); branch == "" {
			return "", errors.New("-m makes no branch name; pass --branch")
		}
	}
	// The branch starts from main, so main must be what the forge merged.
	switch err := repo.OnMain(localRemote); {
	case errors.Is(err, git.ErrBehind):
		return "", fmt.Errorf("%w; pull it first: pivot pull --dir %s", err, o.dir)
	case err != nil:
		return "", err
	}
	if err := repo.NewBranch(branch); err != nil {
		return "", branchError(err)
	}
	if err := commitAll(out, repo, branch, o.message, signer); err != nil {
		// Back to main, with the changes as they were, and no branch.
		if cerr := repo.SwitchKeeping(plumbing.Main.Short()); cerr != nil {
			return "", fmt.Errorf("%w; checking main out again also failed, so %s is checked out: %v", err, branch, cerr)
		}
		if derr := repo.DeleteBranch(branch); derr != nil {
			return "", fmt.Errorf("%w; deleting branch %s also failed: %v", err, branch, derr)
		}
		return "", err
	}
	printf(out, "Branch %s is checked out; pivot commit adds to it, and to its pull request.\n", branch)
	return branch, nil
}

// commitAll commits the worktree's changes to branch, which is checked out.
// signer, if it isn't nil, signs the commit.
func commitAll(out io.Writer, repo *git.Spool, branch, msg string, signer gogit.Signer) error {
	files, err := repo.CommitAll(strings.TrimSpace(msg)+"\n", signer)
	if err != nil {
		return err
	}
	signed := ""
	if signer != nil {
		signed = ", signed"
	}
	printf(out, "Committed to %s%s: %s\n", branch, signed, strings.Join(files, ", "))
	return nil
}

var notBranchChars = regexp.MustCompile(`[^a-z0-9]+`)

// branchName makes a branch name from msg's first line: lowercase, with a
// dash for each run of other characters, at most 50 of them.
func branchName(msg string) string {
	subject, _, _ := strings.Cut(strings.TrimSpace(msg), "\n")
	name := strings.Trim(notBranchChars.ReplaceAllString(strings.ToLower(subject), "-"), "-")
	if len(name) > 50 {
		name = strings.TrimRight(name[:50], "-")
	}
	return name
}

// prTitle is title, or else the subject of the branch's first commit.
func prTitle(title string, commits []string) string {
	if t := strings.TrimSpace(title); t != "" {
		return t
	}
	return commits[0]
}

// prBody lists the branch's commits, when there's more than one.
func prBody(commits []string) string {
	if len(commits) < 2 {
		return ""
	}
	var b strings.Builder
	for _, c := range commits {
		fmt.Fprintf(&b, "- %s\n", c)
	}
	return b.String()
}

// pull is the part of the forge API's pull request pivot commit reads.
type pull struct {
	Number  int    `json:"number"`
	HTMLURL string `json:"html_url"`
	Head    struct {
		Ref string `json:"ref"`
	} `json:"head"`
	Base struct {
		Ref string `json:"ref"`
	} `json:"base"`
}

// pullRequest returns the open pull request from branch into main, opening
// one with title and body if there isn't one, and whether it opened it.
func pullRequest(f *forgeRemote, branch, title, body string) (*pull, bool, error) {
	if pr, err := openPull(f, branch); err != nil || pr != nil {
		return pr, false, err
	}
	req, err := json.Marshal(map[string]string{
		"head": branch, "base": plumbing.Main.Short(), "title": title, "body": body,
	})
	if err != nil {
		return nil, false, err
	}
	var pr pull
	if err := forgeAPI(f, http.MethodPost, "/repos/"+infraRepoPath+"/pulls", req, &pr); err != nil {
		return nil, false, err
	}
	return &pr, true, nil
}

// openPull returns the open pull request from branch into main, or nil if
// there's none.
func openPull(f *forgeRemote, branch string) (*pull, error) {
	const limit = 50
	for page := 1; ; page++ {
		var pulls []pull
		q := url.Values{"state": {"open"}, "limit": {fmt.Sprint(limit)}, "page": {fmt.Sprint(page)}}
		if err := forgeAPI(f, http.MethodGet, "/repos/"+infraRepoPath+"/pulls?"+q.Encode(), nil, &pulls); err != nil {
			return nil, err
		}
		for i := range pulls {
			if pulls[i].Head.Ref == branch && pulls[i].Base.Ref == plumbing.Main.Short() {
				return &pulls[i], nil
			}
		}
		if len(pulls) < limit {
			return nil, nil
		}
	}
}

// forgeAPI calls the forge's API as the admin, sending body, if it isn't
// nil, and decoding the response into v.
func forgeAPI(f *forgeRemote, method, path string, body []byte, v interface{}) error {
	req, err := http.NewRequest(method, f.apiURL+path, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.SetBasicAuth(f.user, f.pass)
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	res, err := f.client.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = res.Body.Close() }()
	data, err := io.ReadAll(io.LimitReader(res.Body, 4<<20))
	if err != nil {
		return err
	}
	if res.StatusCode/100 != 2 {
		var e struct {
			Message string `json:"message"`
		}
		if json.Unmarshal(data, &e) == nil && e.Message != "" {
			return fmt.Errorf("%s %s: %s: %s", method, path, res.Status, e.Message)
		}
		return fmt.Errorf("%s %s: %s", method, path, res.Status)
	}
	return json.Unmarshal(data, v)
}

// defaultSigningKey is -S's value when it names no key: user.signingkey's.
const defaultSigningKey = "default"

// signOptions are -S and --no-gpg-sign's SignOptions.
func signOptions(cmd *cobra.Command) (git.SignOptions, error) {
	var o git.SignOptions
	yes, no := cmd.Flags().Changed("gpg-sign"), cmd.Flags().Changed("no-gpg-sign")
	switch {
	case yes && no:
		return o, errors.New("-S and --no-gpg-sign can't both be set")
	case yes:
		o.Sign = &yes
		if key, _ := cmd.Flags().GetString("gpg-sign"); key != defaultSigningKey {
			o.Key = key
		}
	case no:
		sign := false
		o.Sign = &sign
	}
	return o, nil
}

func init() {
	rootCmd.AddCommand(commitCmd)
	commitCmd.Flags().String("dir", repoDir, "the infra repo pivot run made")
	commitCmd.Flags().StringP("message", "m", "", "message to commit the changes with")
	commitCmd.Flags().StringP("branch", "b", "",
		"branch to commit to from main (default from -m), or, with no changes, to push")
	commitCmd.Flags().String("title", "", "the pull request's title (default the branch's first commit's)")
	commitCmd.Flags().Bool("no-pr", false, "push the branch without opening a pull request")
	commitCmd.Flags().StringP("gpg-sign", "S", "",
		"sign the commit with this key, or user.signingkey's with no key, whatever commit.gpgsign says")
	commitCmd.Flags().Lookup("gpg-sign").NoOptDefVal = defaultSigningKey
	commitCmd.Flags().Bool("no-gpg-sign", false, "don't sign the commit, whatever commit.gpgsign says")
	commitCmd.Flags().StringP("namespace", "n", kubernetes.DefaultNamespace,
		"namespace passed to pivot run [env PIVOT_NAMESPACE]")
	commitCmd.Flags().StringP("user", "u", "pivot", "forge admin passed to pivot run [env PIVOT_USER]")
	commitCmd.Flags().String("password-file", "",
		"file holding the forge admin password, or - for stdin; read from the cluster if not set [env PIVOT_PASSWD]")
}
