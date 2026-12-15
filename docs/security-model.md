# Security model

The [README](../README.md#security-model) lists what pivot sets up. This page covers the trust boundary: who and what can change the cluster, and how Argo CD decides what to sync.

![pivot trust boundaries](trust-boundaries.png)

> Source: [`trust-boundaries.drawio`](trust-boundaries.drawio). See [Diagrams](README.md#diagrams) to re-export it.

## Who can change the cluster

**Anyone who can get a commit onto `main` of `infra` can change the cluster.** That makes them effectively cluster-admin ([#227](https://github.com/hyperspike/pivot/issues/227)). Argo CD applies whatever `main` holds, including the cluster-scoped kinds the `pivot` AppProject allows: CRDs, ClusterRoles, ClusterRoleBindings and webhook configurations, among others.

Since signed commits ([#243](https://github.com/hyperspike/pivot/issues/243)), these people and keys can do that:

| Who or what | How | Notes |
|---|---|---|
| The `infra` org's `admin` team | Merges a pull request, or edits in Gitea's web UI. Gitea signs the commit. | No approval is required by default. See [Requiring reviews](#requiring-reviews). |
| Anyone whose key you trusted | Pushes a commit signed with that key, if branch protection lets them push to `main`. | See [Trusting your own signing key](../TUTORIAL.md#trusting-your-own-signing-key). |
| pivot's bootstrap key | Nobody. Its private half is discarded when `pivot run` exits. | Its signatures keep verifying, so the bootstrap commits stay valid. |
| Gitea's signing key | Gitea. forge-operator keeps the private key in a Secret for the Forge. | Anyone who can read that Secret can sign as Gitea. |

The same applies to anything that can act as one of those:

- **Gitea admin credentials.** The `pivot` user's password is in the `<user>-password` Secret in the pivot namespace. `pivot password` reads it.
- **`pivot proxy`.** It port-forwards to `gitea-0`. Anyone who can port-forward in the pivot namespace can reach Gitea directly.
- **Gitea itself, and its database.** Both run in the cluster they manage.

**kubectl with cluster-admin bypasses git entirely.** Self-heal reverts changes to objects Argo CD manages, but cluster-admin can still create objects outside git, read Secrets, or change the Applications and Argo CD itself. See [Sync policy](day-2.md#sync-policy).

## How Argo CD decides what to sync

1. argocd-repo-server pulls `https://gitea.<namespace>.svc/infra/infra` as the `argocd` user. That user is only in the `readers` team, which can read code and packages and nothing else. TLS is verified against the pivot CA (`configs.tls` in `argocd/values.yaml`).
2. The `pivot` AppProject's `sourceIntegrity` policy (`init/init.yaml`) uses `mode: head`. The commit at the target revision must be signed by a key in `argocd-gpg-keys-cm` (`configs.gpg` in `argocd/values.yaml`) whose ID the policy lists. Only the head commit is checked, not its ancestors, because a pull request's own commits are unsigned and only the merge commit is signed.
3. If the check passes, Argo CD applies the commit, but only to the namespaces and cluster-scoped kinds that `pivot run` applied, since those are all the `pivot` AppProject allows. A change that needs a new namespace or kind has to widen the AppProject first. See [Adding an app](day-2.md#adding-an-app).
4. If the check fails, the Application shows a `ComparisonError` and nothing is synced. See [Troubleshooting](../TUTORIAL.md#troubleshooting).

### Charts

Every component is installed from its Helm chart, which Argo CD pulls from the `infra` org's package registry in Gitea ([#164](https://github.com/hyperspike/pivot/issues/164)). Argo CD 3.6 checks signatures on git only, not on a chart, so the chart is covered another way:

1. **Checked where it comes in.** `pivot run` pulls each chart from upstream and checks it against the digest this pivot release pins and its publisher's `.prov` signature, with the publisher's key that pivot carries ([`internal/chart/keys`](../internal/chart/keys/README.md)). A chart that fails either check stops the run before the cluster changes.
2. **Pinned by digest in signed git.** The `charts` ApplicationSet in `init/init.yaml` pins each chart by the digest of the OCI manifest pivot pushed, and Argo CD pulls it by that digest. A digest always names the same content, so whoever can push to the registry, or overwrite a tag, still can't change what Argo CD installs. Changing a chart takes a commit that changes its digest, which has to reach `main` like any other change.
3. **Read-only for Argo CD.** Argo CD pulls the charts as the `argocd` user, whose `readers` team can read packages and nothing more. Writing packages is the `admin` team's, the same people who may merge.

So checking a new chart is part of reviewing the pull request that changes its digest; [Upgrading a component](upgrading.md#upgrading-a-component) shows how. Argo CD can check `.prov` signatures itself once [argoproj/argo-cd#30964](https://github.com/argoproj/argo-cd/pull/30964) and [#30965](https://github.com/argoproj/argo-cd/pull/30965) ship; pivot will then add `sourceIntegrity.helm` policies as a second check. Until then, a required check on pull requests that change a digest is planned with Gitea Actions ([#239](https://github.com/hyperspike/pivot/issues/239)).

The registry runs in Gitea, in the cluster it serves: if Gitea is lost, so are the charts. See [Disaster recovery](disaster-recovery.md).

### Why only merge commits and squashes

A rebase or fast-forward merge would leave a pull request's own commit, which is unsigned, at the head of `main`. The `infra` `Repo` allows only merge commits and squashes, because Gitea makes and signs both.

## Requiring reviews

A signature shows that a change reached `main` through Gitea. It doesn't show that anyone reviewed it. pivot doesn't require approvals: Gitea doesn't count an author's approval of their own pull request, so on a forge with a single admin nothing could ever merge.

Once there's more than one admin, require reviews. Do it through a pull request, by setting these on the `main` rule under `branchProtections` of the `infra` `Repo` in `gitea/gitea.yaml`:

```yaml
branchProtections:
- rule: main
  enablePush: false
  blockOnRejectedReviews: true
  requiredApprovals: 1
  # optional
  approvalsAllowlistTeams: [admin]
  dismissStaleApprovals: true
```

## Secrets that matter

| Secret | Namespace | What it protects |
|---|---|---|
| `<user>-password`, `argocd-password` | pivot | Gitea logins: the admin user and Argo CD's reader |
| Gitea's signing key (created by forge-operator for the Forge) | pivot | Signing as Gitea, which lets a commit sync |
| `pivot-ca` | cert-manager | The CA private key. Anyone with it can impersonate Gitea to Argo CD. |
| `argocd-agent-ca`, with `--crucible` | argocd | An intermediate of the pivot CA, read by crucible-operator. Anyone with it can pose as a workload cluster's argocd-agent or as the principal, but not as Gitea or argocd-server: those trust the pivot CA, and this is a different key. |
| `infra-repo` | argocd | Argo CD's reader credentials |
| `argocd-gitea-oauth`, `argocd-cli-gitea-oauth` | argocd | The OAuth clients for Argo CD SSO ([#213](https://github.com/hyperspike/pivot/issues/213)) |
| `argocd-webhook`, and `webhook.gogs.secret` in `argocd-secret` | pivot, argocd | The webhook from Gitea. Anyone with it can make Argo CD refresh early. That's only a refresh: Argo CD still syncs only signed commits. |

None of them are committed to `infra`. For your own Secrets, see [Secrets](day-2.md#secrets).

## Planned

- [#240](https://github.com/hyperspike/pivot/issues/240): optional OPA Gatekeeper policies and Argo CD notifications, as guardrails on what a merge can do and to report failed syncs.
- [#241](https://github.com/hyperspike/pivot/issues/241): argocd-image-updater. It would add a second identity that writes to `infra`, so its credential has to be scoped to pull requests or protected file patterns.
- [#236](https://github.com/hyperspike/pivot/issues/236): publicly trusted certificates (ACME) for the Gitea and Argo CD ingresses, keeping `pivot-ca` for traffic inside the cluster.
- [#209](https://github.com/hyperspike/pivot/issues/209): argocd-agent's principal, with a server certificate from `argocd-agent-ca`, the CA crucible-operator issues the agents' certificates from.
