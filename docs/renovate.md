# Renovate

`pivot run --renovate --actions` runs [Renovate](https://docs.renovatebot.com/) on the forge's [Actions](actions.md) runners ([#229](https://github.com/hyperspike/pivot/issues/229)). Every six hours it reads `infra` and opens a pull request for each app dependency with a newer release, such as an image in a Deployment, a kustomization's `images:`, or a Helm chart. You review and merge these like any other pull request. Its Dependency Dashboard issue in `infra` lists what it found. It also lists a newer pivot release, as a reminder to run [`pivot upgrade`](upgrading.md#with-pivot-upgrade).

Renovate leaves pivot's own directories alone (`init/`, `argocd/`, the forge's and each component's). Those components are pinned charts, which `pivot upgrade` checks and pushes to the forge's registry, so a pull request that only edited a digest couldn't upgrade them. It also leaves the forge registry's images alone: [Image Updater](image-updater.md) follows those.

It's off by default, because it gives another identity write access to `infra`. See [Security](#security) before turning it on.

## What pivot sets up

| What | Where | Notes |
|---|---|---|
| The `renovate` bot | the forge's directory, such as `forgejo/forgejo.yaml` | A forge bot that nobody can sign in as. Its one token has `write:repository`, `write:issue`, `read:user` and `read:organization`, the scopes [Renovate asks for](https://docs.renovatebot.com/modules/platform/forgejo/). forge-operator writes it to the Secret `renovate-token` in the pivot namespace, and replaces it every 30 days. |
| Write access to `infra` | the `infra` Repo, in the forge's directory | The bot is a collaborator with `write`, so it can push its `renovate/*` branches and open pull requests. It isn't on `main`'s push allowlist, so it can't push to `main`. |
| No Actions in `infra` | the `infra` Repo's `settings.hasActions: false` | `infra` runs no workflows, so a workflow on a branch a bot pushes never runs. |
| `infra/renovate` | the `renovate` Repo, in the forge's directory | A private repo, with the bot's token as the Actions secret `RENOVATE_TOKEN` and the forge's API as the variable `RENOVATE_ENDPOINT`. pivot pushes its workflow, `.forgejo/workflows/renovate.yaml` (`.gitea/workflows/` on Gitea), once at bootstrap. |
| Renovate's config | `infra/renovate.json` | `config:recommended`, pivot's directories in `ignorePaths`, the forge registry's images turned off, and the pivot release in `README.md` held for approval. Change it through a pull request. |

The workflow runs the Renovate image pinned by digest (`ghcr.io/renovatebot/renovate:45.49.2`) as the job's container. The runners give job containers the forge's CA when it has a private one, so Renovate trusts the forge at `--remote`: Node through `NODE_EXTRA_CA_CERTS`, and git through `GIT_SSL_CAINFO`.

## Running it

The first run is at the next schedule, `23 */6 * * *` (UTC). To run it sooner, open `infra/renovate` in the forge, go to Actions, pick `renovate`, and run the workflow. The job's log is Renovate's.

Renovate's first run opens the Dependency Dashboard issue in `infra`, then opens up to two pull requests an hour (Renovate's default `prHourlyLimit`). Each pull request comes from a `renovate/*` branch. Merge it with a merge commit or a squash, as pivot's [branch protection](security-model.md) asks: the forge signs the commit it makes, and Argo CD only syncs a signed commit at the head of `main`.

What it updates depends on the files in your apps' directories:

- Plain manifests: every `.yaml` and `.yml` file outside pivot's directories, through Renovate's `kubernetes` manager.
- `kustomization.yaml` files: their `images:`, remote resources and `helmCharts`.
- Helm values, Dockerfiles and the other files that `config:recommended`'s managers match.

Renovate doesn't create labels on the forge, so `renovate.json` sets none. To label its pull requests, add the labels to the `infra` Repo (`spec.labels`) and then to `renovate.json`.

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
- **Its token is an Actions secret of `infra/renovate`.** Every workflow in that repo can read it. Only the `admin` team can push there, and they can merge to `infra` anyway. The token isn't an Actions secret of `infra`, where the bots push branches.
- **The token's reach:** it can write `infra` (branches, pull requests, issues), and read the bot's own user and the `infra` org's teams and labels. It isn't limited to `infra` the way Image Updater's `git` token is on Forgejo: forge-operator can only limit a token with issue and repository scopes, and Renovate also needs `read:user` and `read:organization`. It reaches no other repo, because the bot is a collaborator only on `infra` and is in none of the org's teams.
- **Renovate's image and the registries it reads are public.** The workflow pins Renovate's image by digest. The image looks up your apps' dependencies on Docker Hub, GHCR and the other public registries they name, from the runners.

forge-operator replaces the token every 30 days (`rotateAfterHours: 720`) and keeps the old one valid for an hour, which is longer than a Renovate run. It puts the new token in the Actions secret itself. To replace it sooner, delete its Secret. That revokes the old token at once, and forge-operator mints a new one:

```sh
kubectl delete secret -n pivot renovate-token
```

## Upgrading Renovate

Change the image, by tag and digest, in `infra/renovate`'s workflow, and push to its `main`. Argo CD doesn't sync that repo, and `infra`'s Renovate doesn't read it.

## A GitHub token

Renovate's GitHub datasources skip every lookup without a GitHub token. These are `github-releases` and `github-tags`, which some Helm charts and custom managers use. To give it one, make a GitHub token with no scopes. Then:

1. Create a Secret with it in the pivot namespace: `kubectl create secret generic -n pivot renovate-github --from-literal=token=<token>`.
2. Add it to the `renovate` Repo's `spec.actions.secrets` in the forge's directory, through a pull request, as `RENOVATE_GITHUB_COM_TOKEN` from `renovate-github`'s `token`. Forgejo refuses Actions secret names that start with `GITHUB_`.
3. Add `RENOVATE_GITHUB_COM_TOKEN: ${{ secrets.RENOVATE_GITHUB_COM_TOKEN }}` to the step's `env` in `infra/renovate`'s workflow.

## Turning it off

Disable the `renovate` workflow from `infra/renovate`'s Actions tab. To remove it entirely, delete `renovate.json`, and the `renovate` User and Repo in the forge's directory, through a pull request. Also remove the bot from the `infra` Repo's `collaborators`.
