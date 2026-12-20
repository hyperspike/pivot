package main

import (
	"fmt"
	"io"

	"hyperspike.io/pivot/internal/git"
	"hyperspike.io/pivot/internal/kubernetes"
)

// webhookComponent is what pivot upgrade calls the move of the Forge's
// webhook allow list to spec.webhookHosts, as a component on its command
// line and in its report.
const webhookComponent = "webhook"

// webhookUpgrade is the move of the Forge in file from the [webhook]
// ALLOWED_HOST_LIST pivot used to set to spec.webhookHosts. Gitea 28 ignores
// the first, so its webhooks to Argo CD are refused until the Forge moves;
// forge-operator writes the second in the form each forge release reads.
type webhookUpgrade struct {
	file string
	move git.WebhookMove
}

// planWebhookUpgrade returns the move of the Forge's webhook allow list to
// spec.webhookHosts, if the Forge needs it, and reports why not if it
// doesn't. operatorCurrent says whether the repo pins this pivot's
// forge-operator chart: an older forge-operator's CRD drops
// spec.webhookHosts, so the move waits for it. named says whether webhook
// was named on the command line: then a Forge pivot can't edit is an error,
// not a note.
func planWebhookUpgrade(out io.Writer, repo *git.Spool, operatorCurrent, named bool) (*webhookUpgrade, error) {
	rf, err := findRepoForge(repo)
	if err == nil {
		var move git.WebhookMove
		if _, move, err = moveArgoHost(rf.data, rf.file); err == nil {
			w := &webhookUpgrade{file: rf.file, move: move}
			if !move.Changed {
				printf(out, "%s: up to date, spec.webhookHosts of the Forge in %s has %s%s\n",
					webhookComponent, rf.file, kubernetes.ArgoServerHost, w.kept())
				return nil, nil
			}
			if !operatorCurrent {
				printf(out, "%s: the Forge in %s waits for forge-operator: spec.webhookHosts needs forge-operator %s. "+
					"Upgrade forge-operator first (pivot upgrade forge-operator), merge it, wait for it to sync, "+
					"then run pivot upgrade again\n",
					webhookComponent, rf.file, git.DefaultVersions.ForgeOperator)
				return nil, nil
			}
			return w, nil
		}
	}
	if named {
		return nil, err
	}
	printf(out, "%s: %v; not upgraded\n", webhookComponent, err)
	return nil, nil
}

// kept is the note on a [webhook] ALLOWED_HOST_LIST that isn't pivot's,
// which pivot upgrade leaves, or "".
func (w *webhookUpgrade) kept() string {
	if w.move.Kept == "" {
		return ""
	}
	return fmt.Sprintf("; spec.config's [webhook] ALLOWED_HOST_LIST, %s, isn't the one pivot set, so it's left: "+
		"Gitea 28 ignores it, so move its other hosts to spec.webhookHosts yourself", w.move.Kept)
}

// describe is how pivot upgrade reports w.
func (w *webhookUpgrade) describe() string {
	from := ""
	if w.move.Removed {
		from = ", in place of spec.config's [webhook] ALLOWED_HOST_LIST, which Gitea 28 ignores"
	}
	return fmt.Sprintf("%s: %s to spec.webhookHosts of the Forge in %s%s%s", webhookComponent,
		kubernetes.ArgoServerHost, w.file, from, w.kept())
}

// commit commits w to the branch that's checked out. It edits the file as
// the branch has it, after the Forge's image moved, if it did.
func (w *webhookUpgrade) commit(repo *git.Spool) error {
	data, err := repo.ReadFile(w.file)
	if err != nil {
		return err
	}
	if data, _, err = moveArgoHost(data, w.file); err != nil {
		return err
	}
	msg := fmt.Sprintf("Let the forge's webhooks reach Argo CD on Gitea 28\n\n"+
		"%s goes in spec.webhookHosts of the Forge in %s, which forge-operator\n"+
		"%s writes to the allow list in the form each forge release reads.",
		kubernetes.ArgoServerHost, w.file, git.DefaultVersions.ForgeOperator)
	if w.move.Removed {
		msg += "\nIt replaces spec.config's [webhook] ALLOWED_HOST_LIST, which Gitea 28 ignores."
	}
	return repo.Commit(msg, map[string][]byte{w.file: data})
}

// moveArgoHost moves the Forge in data, file in the repo, from pivot's old
// [webhook] ALLOWED_HOST_LIST to argocd-server in spec.webhookHosts.
func moveArgoHost(data []byte, file string) ([]byte, git.WebhookMove, error) {
	return git.MoveWebhookHost(data, file, kubernetes.LegacyWebhookHosts, kubernetes.ArgoServerHost)
}
