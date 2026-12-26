# Renovate

`pivot run --renovate` installs [renovate-operator](https://github.com/mogenius/renovate-operator), which runs [Renovate](https://docs.renovatebot.com/) in the cluster ([#229](https://github.com/hyperspike/pivot/issues/229)). Every six hours it reads `infra` and opens a pull request for each app dependency with a newer release, such as an image in a Deployment, a kustomization's `images:`, or a Helm chart. You review and merge these like any other pull request. Its Dependency Dashboard issue in `infra` lists what it found. It also lists a newer pivot release, as a reminder to run [`pivot upgrade`](upgrading.md#with-pivot-upgrade).

The operator has a UI at `--renovate-host` (default `renovate.local.net`) that shows each run, its pull requests and its log, and starts one. You sign in with your forge account, and the forge asks you once to authorize it.

Renovate leaves pivot's own directories alone (`init/`, `argocd/`, the forge's and each component's). Those components are pinned charts, which `pivot upgrade` checks and pushes to the forge's registry, so a pull request that only edited a digest couldn't upgrade them. It also leaves the forge registry's images alone: [Image Updater](image-updater.md) follows those.

It's off by default, because it gives another identity write access to `infra`. See [Security](#security) before turning it on. It doesn't need `--actions`.

## Before you run it

`--renovate-host` needs a DNS record for the Gateway (or the ingress controller), like `--argocd-host`. It must be a host of its own. `--remote` has to resolve in the cluster to the Gateway, as Argo CD's SSO already needs. `pivot check --pre --renovate` checks the name and the chart.

## What pivot sets up

| What | Where | Notes |
|---|---|---|
| renovate-operator | `renovate-operator/values.yaml` | From its chart, pinned by digest like the other components. It has access to its own namespace, `renovate-operator`, and no cluster-wide role. |
| The `renovate` bot | `renovate-operator/renovate.yaml` | A forge bot that nobody can sign in as. Its one token has `write:repository`, `write:issue`, `read:user` and `read:organization`, the scopes [Renovate asks for](https://docs.renovatebot.com/modules/platform/forgejo/). forge-operator writes it to the Secret `renovate-token` in the operator's namespace, and replaces it every 30 days. Each run reads the current one. |
| The `RenovateJob` `infra` | `renovate-operator/renovate.yaml` | What to run, and when: Renovate's image, pinned by digest, against `infra/infra`. |
| The UI's sign-in and certificate | `renovate-operator/renovate.yaml` | An `OAuthApp` in the forge, and a certificate from the same issuer as the forge's. |
| A Valkey, `renovate-valkey` | `renovate-operator/renovate.yaml` | See [What runs share](#what-runs-share). |
| Write access to `infra` | the `infra` Repo, in the forge's directory | The bot is a collaborator with `write`, so it can push its `renovate/*` branches and open pull requests. It isn't on `main`'s push allowlist, so it can't push to `main`. |
| A webhook from `infra` | the `infra` Repo, in the forge's directory | Ticking a box in the Dependency Dashboard, or in one of Renovate's pull requests, starts a run. It's signed, and stays in the cluster. |
| No Actions in `infra` | the `infra` Repo's `settings.hasActions: false` | `infra` runs no workflows, so a workflow on a branch a bot pushes never runs. |
| Renovate's config | `infra/renovate.json` | `config:recommended`, pivot's directories in `ignorePaths`, the forge registry's images turned off, and the pivot release in `README.md` held for approval. Change it through a pull request. |

## Running it

The first run is at the next schedule, `23 */6 * * *` (UTC). To run it sooner, use the UI, or:

```sh
kubectl annotate renovatejob -n renovate-operator infra renovate-operator.mogenius.com/discovery=true
# once `kubectl get renovateprojects -n renovate-operator` lists infra/infra:
kubectl annotate renovatejob -n renovate-operator infra renovate-operator.mogenius.com/schedule-all=true
```

The first finds the repos, and the second runs Renovate against them. The operator removes each annotation once it has acted on it.

To change the schedule, edit `spec.schedule` in `renovate-operator/renovate.yaml` through a pull request.

Renovate's first run opens the Dependency Dashboard issue in `infra`, then opens up to two pull requests an hour (Renovate's default `prHourlyLimit`). Each pull request comes from a `renovate/*` branch. Merge it with a merge commit or a squash, as pivot's [branch protection](security-model.md) asks: the forge signs the commit it makes, and Argo CD only syncs a signed commit at the head of `main`.

What it updates depends on the files in your apps' directories:

- Plain manifests: every `.yaml` and `.yml` file outside pivot's directories, through Renovate's `kubernetes` manager.
- `kustomization.yaml` files: their `images:`, remote resources and `helmCharts`.
- Helm values, Dockerfiles and the other files that `config:recommended`'s managers match.

Renovate doesn't create labels on the forge, so `renovate.json` sets none. To label its pull requests, add the labels to the `infra` Repo (`spec.labels`) and then to `renovate.json`.

## Who can use the UI

The UI has the same access as Argo CD's: the `infra` org's `admin` team can see and start runs, and its `readers` team can see them. Anyone else who signs in sees nothing. Change this in `authorization` in `renovate-operator/values.yaml`. Readers can read Renovate's logs, which the operator doesn't redact.

## What runs share

Each run is a new pod with an empty disk. The Valkey keeps what's worth sharing between them:

- the versions and changelogs Renovate looked up, so a run doesn't ask every registry again until an entry expires
- the last run's log, which the UI shows
- the UI's sessions

It's in memory only, and nothing in it needs backing up. If it restarts, the next run is slower, and people sign in again.

Clones, and the tools and packages Renovate downloads to update a lock file, aren't kept. For `infra` that costs little, since manifests need no tools. If you add repos with a `go.mod` or a `package.json`, mount a cache volume with the `RenovateJob`'s `extraVolumes` and `extraVolumeMounts`, and set `RENOVATE_CACHE_DIR` to it.

## Adding a repo

1. Give the bot access: add `renovate` to the Repo's `collaborators` with `write`, as the `infra` Repo has it.
2. Add the repo to `spec.discoveryFilters` in `renovate-operator/renovate.yaml`, such as `infra/hello`.
3. Put a `renovate.json` in the repo. Renovate skips a repo without one (`RENOVATE_REQUIRE_CONFIG`).

## The pivot release

`pivot run`, from a release, lists its own version in the version table of `infra/README.md`:

```markdown
| [pivot](https://github.com/hyperspike/pivot) | [v0.8.0](https://github.com/hyperspike/pivot/releases/tag/v0.8.0) |
```

Renovate reads pivot's newer release tags from GitHub with git, so it needs no GitHub token. It doesn't open a pull request for one. It lists it in the Dependency Dashboard under Pending Approval, which means: install that pivot, then run `pivot upgrade`. When `pivot upgrade` upgrades every component, from a release newer than the one in the README, it also sets that row, in its own commit (`Record pivot v0.9.0`). Once that is merged, the reminder goes away.

Don't approve the reminder in the dashboard. Approving it would only open a pull request that edits the row, without moving any component.

A repo bootstrapped by an earlier pivot, or by a build that isn't a release, has no pivot row, and Renovate has nothing to compare. The first `pivot upgrade` from a release adds the row.

## Security

The `renovate` bot is a third identity that writes to `infra`, after the admin and, with `--image-updater`, the `image-updater` bot.

- **It can't change the cluster on its own.** It isn't on `main`'s push allowlist, so every change it proposes goes through a pull request that someone with merge rights merges. That is the same review as anyone else's change. Renovate's pull requests come from a forge account, so read them as you would any pull request. A pull request can change any file on its branch.
- **With `--image-updater`, it can push write-back files.** The push rule that lets Image Updater's bot push `**/.argocd-source-*.yaml` to `main` applies to everyone with write access, and that includes this bot. Its commits are unsigned, so Argo CD won't sync them. Instead, `main` stops syncing until a signed commit lands on top. See [Image Updater](image-updater.md#security).
- **The operator reads Secrets in its own namespace only.** The chart's default is a ClusterRole that can read and change every Secret in the cluster by name. pivot sets `rbac.ownNamespaceOnly`. Don't put other things' Secrets in `renovate-operator`: anyone who can create a `RenovateJob` or a pod there can read the bot's token.
- **The operator's policy is on.** It refuses a `RenovateJob` that sends the token to a host other than the forge, or runs an image other than Renovate's.
- **The token's reach:** it can write `infra` (branches, pull requests, issues), and read the bot's own user and the `infra` org's teams and labels. It isn't limited to `infra` the way Image Updater's `git` token is on Forgejo: forge-operator can only limit a token with issue and repository scopes, and Renovate also needs `read:user` and `read:organization`. It reaches no other repo, because the bot is a collaborator only on `infra` and is in none of the org's teams.
- **Renovate's image and the registries it reads are public.** The `RenovateJob` pins Renovate's image by digest. The pods look up your apps' dependencies on Docker Hub, GHCR and the other public registries they name.

forge-operator replaces the token every 30 days (`rotateAfterHours: 720`) and keeps the old one valid for an hour, which is longer than a run may take. To replace it sooner, delete its Secret. That revokes the old token at once, and forge-operator mints a new one:

```sh
kubectl delete secret -n renovate-operator renovate-token
```

## Upgrading

`pivot upgrade` upgrades renovate-operator, like the other components.

Renovate itself is the `image` in `renovate-operator/renovate.yaml`. Change it, by tag and digest, through a pull request. Neither `pivot upgrade` nor Renovate does that.

## If sign-in breaks

The forge generates the UI's client ID, and pivot writes it to `auth.oidc.clientId` in `renovate-operator/values.yaml`, since the chart takes it only as a value. If the `OAuthApp` is deleted and made again, the ID changes. Copy the new one there, through a pull request:

```sh
kubectl get secret -n renovate-operator renovate-oauth -o jsonpath='{.data.clientID}' | base64 -d
```

The operator reads the forge's OIDC settings as it starts, and exits if it can't, so it restarts until the forge is up.

## A GitHub token

Renovate's GitHub datasources skip every lookup without a GitHub token. These are `github-releases` and `github-tags`, which some Helm charts and custom managers use. To give it one, make a GitHub token with no scopes. Then:

1. Create a Secret with it: `kubectl create secret generic -n renovate-operator renovate-github --from-literal=token=<token>`.
2. Add it to the `RenovateJob`'s `spec.extraEnv` in `renovate-operator/renovate.yaml`, through a pull request, as `RENOVATE_GITHUB_COM_TOKEN` from `renovate-github`'s `token`.

## Turning it off

To pause it, set `spec.suspend: true` on the `RenovateJob`, through a pull request.

To remove it, take these out through a pull request: the `renovate` collaborator and the renovate-operator webhook from the `infra` Repo, `renovate.json`, and renovate-operator's entry in the `charts` ApplicationSet in `init/init.yaml`.

**Before you delete the `renovate-operator` namespace, check its Users:**

```sh
kubectl get users.hyperspike.io -n renovate-operator
```

forge-operator makes a `User` for each forge account that has none. Since v0.10.5 it puts them in the `Forge`'s namespace, `pivot`. Up to v0.10.4 it put them beside the `User` being synced, so on a cluster that ran v0.10.4 or earlier, the forge's own admin (`gitea`) and people who signed up can be listed in `renovate-operator` too, and upgrading doesn't move them. Deleting one of those deletes its forge account, and so does deleting the namespace. If any but `renovate` are listed, keep the namespace, and delete only `renovate`'s `User`. `pivot uninstall` isn't affected, since it removes the forge first.
