# Security model

The [README](../README.md#security-model) lists what pivot sets up. This page covers the trust boundary: who and what can change the cluster, and how Argo CD decides what to sync.

![pivot trust boundaries](trust-boundaries.png)

> Source: [`trust-boundaries.drawio`](trust-boundaries.drawio). See [Diagrams](README.md#diagrams) to re-export it.

## Who can change the cluster

**Anyone who can get a commit onto `main` of `infra` can change the cluster.** That makes them effectively cluster-admin ([#227](https://github.com/hyperspike/pivot/issues/227)). Argo CD applies whatever `main` holds, including the cluster-scoped kinds the `pivot` AppProject allows: CRDs, ClusterRoles, ClusterRoleBindings and webhook configurations, among others.

Since signed commits ([#243](https://github.com/hyperspike/pivot/issues/243)), these people and keys can do that:

| Who or what | How | Notes |
|---|---|---|
| The `infra` org's `admin` team | Merges a pull request, or edits in the forge's web UI. The forge signs the commit. | No approval is required by default. See [Requiring reviews](#requiring-reviews). |
| Anyone whose key you trusted | Pushes a commit signed with that key, if branch protection lets them push to `main`. | See [Trusting your own signing key](../TUTORIAL.md#trusting-your-own-signing-key). |
| pivot's bootstrap key | Nobody. Its private half is discarded when `pivot run` exits. | Its signatures keep verifying, so the bootstrap commits stay valid. |
| The forge's signing key | The forge. forge-operator keeps the private key in a Secret for the Forge. | Anyone who can read that Secret can sign as the forge. |
| The `image-updater` bot's key, with `--image-updater` | Argo CD Image Updater, which pushes to `main` as the bot. The private key is in the Secret `argocd/argocd-image-updater-signing-key`. | The forge lets the bot push to `main` only commits that change nothing but apps' `.argocd-source-*.yaml` files. Anyone who can read the Secret can sign as the bot. See [Image Updater](image-updater.md#security). |

The same applies to anything that can act as one of those:

- **The forge's admin credentials.** The `pivot` user's password is in the `<user>-password` Secret in the pivot namespace. `pivot password` reads it.
- **`pivot proxy`.** It port-forwards to the forge's pod, `forgejo-0`. Anyone who can port-forward in the pivot namespace can reach the forge directly.
- **The forge itself, and its database.** Both run in the cluster they manage.

**kubectl with cluster-admin bypasses git entirely.** Self-heal reverts changes to objects Argo CD manages, but cluster-admin can still create objects outside git, read Secrets, or change the Applications and Argo CD itself. See [Sync policy](day-2.md#sync-policy).

## How Argo CD decides what to sync

1. argocd-repo-server pulls `https://<--remote>/infra/infra` as the `argocd` user. That user is only in the `readers` team, which can read code and packages and nothing else. TLS is verified against the pivot CA (`configs.tls` in `argocd/values.yaml`).
2. The `pivot` AppProject's `sourceIntegrity` policy (`init/init.yaml`) uses `mode: head`. The commit at the target revision must be signed by a key in `argocd-gpg-keys-cm` (`configs.gpg` in `argocd/values.yaml`) whose ID the policy lists. Only the head commit is checked, not its ancestors, because a pull request's own commits are unsigned and only the merge commit is signed.
3. If the check passes, Argo CD applies the commit, but only to the namespaces and cluster-scoped kinds that `pivot run` applied, since those are all the `pivot` AppProject allows. A change that needs a new namespace or kind has to widen the AppProject first. Apps added with `pivot app add` are in a narrower AppProject, `apps`, with the same `sourceIntegrity`: it syncs only from the infra repo, only to the apps' namespaces, and allows no cluster-scoped kind but `Namespace`. See [Adding an app](day-2.md#adding-an-app).
4. If the check fails, the Application shows a `ComparisonError` and nothing is synced. See [Troubleshooting](../TUTORIAL.md#troubleshooting).

### Charts

Every component is installed from its Helm chart, which Argo CD pulls from the `infra` org's package registry in the forge ([#164](https://github.com/hyperspike/pivot/issues/164)). Argo CD 3.6 checks signatures on git only, not on a chart, so the chart is covered another way:

1. **Checked where it comes in.** `pivot run` pulls each chart from upstream and checks it against the digest this pivot release pins and its publisher's `.prov` signature, with the publisher's key that pivot carries ([`internal/chart/keys`](../internal/chart/keys/README.md)). A chart that fails either check stops the run before the cluster changes.
2. **Pinned by digest in signed git.** The `charts` ApplicationSet in `init/init.yaml` pins each chart by the digest of the OCI manifest pivot pushed, and Argo CD pulls it by that digest. A digest always names the same content, so whoever can push to the registry, or overwrite a tag, still can't change what Argo CD installs. Changing a chart takes a commit that changes its digest, which has to reach `main` like any other change.
3. **Read-only for Argo CD.** Argo CD pulls the charts as the `argocd` user, whose `readers` team can read packages and nothing more. Writing packages is the `admin` team's, the same people who may merge.

So checking a new chart is part of reviewing the pull request that changes its digest; [Upgrading a component](upgrading.md#upgrading-a-component) shows how. Argo CD can check `.prov` signatures itself once [argoproj/argo-cd#30964](https://github.com/argoproj/argo-cd/pull/30964) and [#30965](https://github.com/argoproj/argo-cd/pull/30965) ship; pivot will then add `sourceIntegrity.helm` policies as a second check. Until then, a required check on pull requests that change a digest is planned with the forge's Actions ([#239](https://github.com/hyperspike/pivot/issues/239)).

The registry runs in the forge, in the cluster it serves: if the forge is lost, so are the charts. See [Disaster recovery](disaster-recovery.md).

### Why only merge commits and squashes

A rebase or fast-forward merge would leave a pull request's own commit, which is unsigned, at the head of `main`. The `infra` `Repo` allows only merge commits and squashes, because the forge makes and signs both.

## Requiring reviews

A signature shows that a change reached `main` through the forge. It doesn't show that anyone reviewed it. pivot doesn't require approvals: the forge doesn't count an author's approval of their own pull request, so on a forge with a single admin nothing could ever merge.

Once there's more than one admin, require reviews. Do it through a pull request, by setting these on the `main` rule under `branchProtections` of the `infra` `Repo` in `forgejo/forgejo.yaml`:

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
| `<user>-password`, `argocd-password` | pivot | Forge logins: the admin user and Argo CD's reader |
| The forge's signing key (created by forge-operator for the Forge) | pivot | Signing as the forge, which lets a commit sync |
| `pivot-ca` | cert-manager | The CA private key. Anyone with it can impersonate the forge to Argo CD. With `--secrets openbao`, the key is in OpenBao instead, and this Secret holds a certificate OpenBao issued, whose `ca.crt` is the pivot CA. |
| `openbao-unseal-keys`, with `--secrets openbao` | openbao | OpenBao's unseal keys and root token. Anyone with them can issue any certificate from the pivot CA, and read every app's secrets in OpenBao. See [Secrets with OpenBao](secrets.md#what-it-protects-and-what-it-doesnt). |
| `argocd-agent-ca`, with `--crucible` | argocd | An intermediate of the pivot CA, read by crucible-operator. Anyone with it can pose as a workload cluster's argocd-agent or as the principal, but not as the forge or argocd-server: those trust the pivot CA, and this is a different key. |
| `argocd-agent-principal-tls`, on a hub | argocd | The principal's certificate from `argocd-agent-ca`. Anyone with its key can pose as the principal to workload clusters' agents. Its `ca.crt` is also what the principal checks agents with. |
| `<cluster>-git`, on a hub | workloads | A workload cluster's forge token, which can read that cluster's repo |
| `workload-repos`, on a hub | argocd | Argo CD's reader credentials, for the workloads' repos |
| `argocd-agent-jwt`, on a hub | argocd | The key the principal signs agents' tokens with, the resource proxy's included. Anyone with it can forge one for any agent. |
| `argocd-agent-proxy-ca`, `argocd-agent-proxy-client` and each `cluster-<name>`, on a hub | argocd | Access to the resource proxy, which passes argocd-server's requests on to a workload's agent. |
| `pivot-dns`, with `--acme-solver dns01` or `--external-dns` | cert-manager, external-dns | The DNS provider's credentials. Anyone with them can change the zone's records, and get publicly trusted certificates for its names. Scope them to the one zone. |
| `pivot-acme-account`, with `--acme-email` | cert-manager | The ACME account's key, generated by cert-manager. Anyone with it can revoke the account's certificates, or issue more for names they can also prove. |
| `argocd-notifications-secret`, with `--notify` | argocd | The webhook's URL and `Authorization` header, the Slack bot token, or the email login. Anyone with them can send as Argo CD to that service. See [Notifications](guardrails.md#notifications). |
| `argocd-image-updater-signing-key`, with `--image-updater` | argocd | The bot's private signing key. With it, and a way onto `main`, a commit syncs. |
| `argocd-image-updater-git`, and `image-updater-git-token` in the pivot namespace, with `--image-updater` | argocd, pivot | The bot's `write:repository` token for `infra`. Anyone with it can push apps' write-back files to `main`, which set an app's images and Kustomize patches, and push other branches. |
| `argocd-image-updater-registry`, and `image-updater-registry-token`, with `--image-updater` | argocd, pivot | The bot's `read:package` token: it reads the `infra` org's registry. |
| `renovate-token`, with `--renovate` | renovate-operator | The `renovate` bot's token. Anyone with it can push branches to `infra` and open pull requests and issues there, but not push to `main`. forge-operator replaces it every 30 days. |
| `renovate-oauth`, with `--renovate` | renovate-operator | The OAuth client the Renovate UI signs users in with |
| `renovate-valkey`, with `--renovate` | renovate-operator | The password of its Valkey, and the key the UI's sessions are encrypted with. With both, someone in the cluster could make a session. |
| `renovate-webhook`, with `--renovate` | pivot, renovate-operator | The secret of the webhook from the forge. Anyone with it can start a Renovate run early. |
| `infra-repo` | argocd | Argo CD's reader credentials |
| `argocd-gitea-oauth`, `argocd-cli-gitea-oauth` | argocd | The OAuth clients for Argo CD SSO ([#213](https://github.com/hyperspike/pivot/issues/213)) |
| `argocd-webhook`, and `webhook.gogs.secret` in `argocd-secret` | pivot, argocd | The webhook from the forge. Anyone with it can make Argo CD refresh early. That's only a refresh: Argo CD still syncs only signed commits. |

None of them are committed to `infra`. For your own Secrets, see [Secrets](day-2.md#secrets).

## Workload clusters on a hub

`pivot run --crucible` installs argocd-agent's principal on the hub. Agents connect to it from other clusters, so it's the one part of pivot that's meant to face the internet.

- **Who can connect.** Only an agent with a client certificate from `argocd-agent-ca`. The principal doesn't trust the pivot CA: it would also trust the `ca.crt` of `argocd-agent-ca`'s own Secret, which is the pivot CA, so pivot points it at its own certificate's Secret instead. Don't change `rootCaSecretName` in `argocd-agent-principal/values.yaml` back to the chart's default.
- **What an agent can do.** It writes Applications to the hub namespace named after it, and AppProjects, prefixed with its name, to `argocd`. The hub's application controller reconciles Applications only in `argocd`, so nothing an agent sends is deployed on the hub.
- **The name `argocd` is taken.** The principal refuses an agent named after Argo CD's own namespace, which would otherwise own the hub's Applications.
- **What the hub can do to a workload.** In autonomous mode, crucible's default, the workload's git is its own and the principal reverts edits made on the hub. But an Argo CD admin on the hub can still start a sync. argocd-server looks up the commit in git first, so this works only for repos the hub has a credential for, which the ones in the `workloads` org are. And the principal's resource proxy passes argocd-server's requests for live resources, changes included, to the agent. What the agent then allows is up to its settings and RBAC on the workload cluster.
- **Cutting off a cluster.** Add its certificate's fingerprint to argocd-agent's [blocklist](https://github.com/argoproj-labs/argocd-agent/blob/v0.11.1/docs/operations/blocklist.md), since crucible's agent certificates last a year.

### Workload clusters' git

Each workload cluster's Argo CD pulls from the hub's forge over HTTPS, so part of the forge is reachable from outside the hub. pivot keeps that part small:

- **One path.** `--workload-git-host` has an HTTPRoute (or with `--expose ingress` an Ingress) of its own, `gitea-workloads`, that serves only `/workloads`, the org with the workloads' repos. The forge's API, its sign-in page, its package registry and `infra` aren't served there. git itself takes a password, though, so someone who has an admin's could still use it there: `main` takes no pushes, but other branches do.
- **Limited addresses.** `--workload-allow-from` sets which addresses may connect. Without it, any may. It needs `--expose ingress`, since the Gateway API can't limit a route to some addresses; with the Gateway, limit them at its load balancer or with a network policy. To change it later, edit the `nginx.ingress.kubernetes.io/whitelist-source-range` annotation in `infra/forgejo/forgejo.yaml`, and keep the hub's own outbound address in it, since argocd-server uses the same host to look up commits.
- **A credential each.** `pivot workload add` gives a cluster a forge bot that can read its own repo and nothing else, so a stolen token exposes one cluster's repo. A token is valid from any allowed address until it's replaced: delete the Secret `workloads/<cluster>-git` and forge-operator revokes it and makes another.
- **Apart from the forge's own Secrets.** The tokens are in the namespace `workloads`, because a crucible Seed can hand a Secret in its namespace to a cloud account. Put Seeds there, not in `pivot`, which has the admin password.

Commits reach a workload's `main` only through a pull request, which the forge signs, as in `infra`. The workload's Argo CD doesn't check that signature yet.

[#269](https://github.com/hyperspike/pivot/issues/269) is a design for replacing the tokens with the agents' certificates.

## Guardrails

`pivot run --gatekeeper` installs OPA Gatekeeper with baseline Pod policies, and `--notify` reports failed syncs and degraded Applications ([#240](https://github.com/hyperspike/pivot/issues/240)). They're a second look at what a merge deploys, not a limit on who can merge: push access to `infra` can change or remove them too. See [Guardrails](guardrails.md).

## Image Updater

`pivot run --image-updater` adds a second identity that writes to `infra`: the `image-updater` bot, which commits new image tags to `main` ([#241](https://github.com/hyperspike/pivot/issues/241)). It isn't in the `admin` team, nor the `argocd` reader. It's a collaborator on `infra` with `write`, but branch protection still refuses its pushes to `main` unless they change only `**/.argocd-source-*.yaml`, Image Updater's write-back files, and those of pivot's own directories (`init/`, `argocd/`, the forge's and each component's) are protected from every push and merge. So its token can deploy any image or Kustomize patch to the apps of the `apps` AppProject, within their namespaces, but can't reach the `pivot` AppProject's Applications. It signs its commits with a key of its own, which is a second trusted signer next to the forge's. See [Image Updater](image-updater.md#security).

## Renovate

`pivot run --renovate` adds a third identity that writes to `infra`: the `renovate` bot, which pushes `renovate/*` branches and opens pull requests and the Dependency Dashboard issue ([#229](https://github.com/hyperspike/pivot/issues/229)). It's a collaborator on `infra` with `write`, but it isn't on `main`'s push allowlist and can't sign, so nothing it does reaches the cluster until someone merges it. `infra` has Actions turned off, so its branches run no workflows. renovate-operator runs Renovate, in a namespace of its own, and can read and change Secrets only there; its policy lets it send the token only to the forge. Its UI, at `--renovate-host`, gives the `infra` org's teams the access they have in Argo CD. With `--image-updater`, the bot can also push write-back files to `main`, like anyone with write access; they're unsigned, so Argo CD won't sync them. See [Renovate](renovate.md#security).
