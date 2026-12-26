# AGENTS.md

This is the `infra` repo [pivot](https://github.com/hyperspike/pivot) bootstrapped. It is the source of truth for the cluster: Argo CD, in the cluster, applies `main`. These are the rules for changing it, for people and agents alike.

## How a change reaches the cluster

- **Every change is a pull request in the in-cluster forge.** `main` is protected and takes no pushes. Push a branch and open a pull request at `https://<forge>/infra/infra`, or let `pivot commit -m "<message>"` commit, push and open it in one step.
- **Merge with a merge commit or a squash, in the forge.** The forge signs the commit it makes, and Argo CD syncs only signed commits. A commit made anywhere else that reaches `main` unsigned stops the sync.
- **Argo CD applies a merge within seconds**, through the forge's webhook, and polls about every 3 minutes besides.
- **Self-heal is on.** A change made with `kubectl` to an object Argo CD manages is reverted. Change it here instead.
- **Prune is off.** Deleting a file or an object here leaves it in the cluster. Delete it with `kubectl` too, and say so in the pull request.

## Layout

| Path | What it is |
|---|---|
| `init/` | The `pivot` AppProject, the `init` ApplicationSet (an Application for each directory of plain manifests), and the `charts` ApplicationSet (one for each component installed from its chart). Apps that `pivot app add` made get an `apps` AppProject and ApplicationSet here too. |
| `forgejo/` or `gitea/` | The forge: the `Forge`, its users, the `infra` org, this repo's `Repo`, and how the forge is reached from outside the cluster. |
| `argocd/`, `cert-manager/`, `cloudnative-pg/`, `forge-operator/`, `valkey-operator/`, and the other components' directories | One directory per component installed from its Helm chart: `values.yaml`, the values it's installed with, and a `kustomization.yaml` of what pivot adds beside the chart. |
| Any other directory | An app, or a component added by hand: plain manifests and a `kustomization.yaml`, each with an element in an ApplicationSet in `init/init.yaml`. |
| `README.md` | The releases this repo installs. `pivot upgrade` reads and updates it. |

## Rules

- **Never commit a plaintext Secret**, or a password, token or private key in any file. Anyone who can read this repo can read them, and they stay in its history. pivot keeps its own credentials out of git; use OpenBao with External Secrets, if this cluster has them, or create Secrets by hand.
- **Don't edit the settings below `# Set by pivot run for this cluster.`** in a `values.yaml`. pivot generated them for this cluster (hosts, certificates, SSO, signing keys), and `pivot upgrade` compares them with what it would write. Put your own values above that comment, under keys pivot doesn't set.
- **Don't change a component's version by hand.** `pivot upgrade` moves a component to the chart this pivot pins, by digest, and checks it first: the chart's digest in `init/init.yaml` and the version in `README.md` change together.
- **Add apps with `pivot app add <name>`**, which scaffolds the directory and its ApplicationSet element on a branch. Add them one at a time: each edits `init/init.yaml`.
- **Keep namespaces in the kustomization.** The `init` ApplicationSet deploys to `argocd`, so a directory whose `kustomization.yaml` sets no `namespace:` puts its objects there.
- **Don't remove or loosen** the AppProjects' `sourceIntegrity`, the `Repo`'s branch protection, or anything else that lets an unsigned or unreviewed commit reach the cluster.
- **Check before and after.** `kubectl kustomize <dir>` renders a directory as Argo CD will. `pivot check` reports whether everything pivot set up is healthy, and every Application synced.

See pivot's documentation at [docs.hyperspike.io/pivot](https://docs.hyperspike.io/pivot/) for more.
