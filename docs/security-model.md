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

**kubectl with cluster-admin bypasses git entirely.** Argo CD's sync policy has no self-heal ([#223](https://github.com/hyperspike/pivot/issues/223)), so it doesn't revert manual changes. See [Sync policy](day-2.md#sync-policy).

## How Argo CD decides what to sync

1. argocd-repo-server pulls `https://gitea.<namespace>.svc/infra/infra` as the `argocd` user. That user is only in the `readers` team, which can read code and packages and nothing else. TLS is verified against the pivot CA (`argocd/tls-certs.yaml`).
2. The `pivot` AppProject's `sourceIntegrity` policy (`init/init.yaml`) uses `mode: head`. The commit at the target revision must be signed by a key in `argocd-gpg-keys-cm` (`argocd/gpg-keys.yaml`) whose ID the policy lists. Only the head commit is checked, not its ancestors, because a pull request's own commits are unsigned and only the merge commit is signed.
3. If the check passes, Argo CD applies the commit, but only to the namespaces and cluster-scoped kinds that `pivot run` applied, since those are all the `pivot` AppProject allows. A change that needs a new namespace or kind has to widen the AppProject first. See [Adding an app](day-2.md#adding-an-app).
4. If the check fails, the Application shows a `ComparisonError` and nothing is synced. See [Troubleshooting](../TUTORIAL.md#troubleshooting).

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
| `infra-repo` | argocd | Argo CD's reader credentials |
| `argocd-gitea-oauth`, `argocd-cli-gitea-oauth` | argocd | The OAuth clients for Argo CD SSO ([#213](https://github.com/hyperspike/pivot/issues/213)) |

None of them are committed to `infra`. For your own Secrets, see [Secrets](day-2.md#secrets).

## Planned

- [#240](https://github.com/hyperspike/pivot/issues/240): optional OPA Gatekeeper policies and Argo CD notifications, as guardrails on what a merge can do and to report failed syncs.
- [#241](https://github.com/hyperspike/pivot/issues/241): argocd-image-updater. It would add a second identity that writes to `infra`, so its credential has to be scoped to pull requests or protected file patterns.
- [#236](https://github.com/hyperspike/pivot/issues/236): publicly trusted certificates (ACME) for the Gitea and Argo CD ingresses, keeping `pivot-ca` for traffic inside the cluster.
- [#209](https://github.com/hyperspike/pivot/issues/209): the pivot CA will also issue mTLS certificates for argocd-agent in the multi-cluster design.
