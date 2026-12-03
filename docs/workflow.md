# Pivot workflow

`pivot run` runs once. It sets up every component on the bootstrap cluster, pushes the generated `infra` repository to the Gitea it just installed, and hands the cluster over to ArgoCD. From then on, ArgoCD on the bootstrap cluster manages everything from git, including Gitea and ArgoCD themselves. pivot does not keep running.

![pivot workflow](workflow.png)

> The diagram's source is [`workflow.drawio`](workflow.drawio). Edit it in [draw.io](https://www.drawio.com/), then re-export the PNG and commit both files:
>
> ```bash
> drawio -x -f png -s 2 -b 20 -o docs/workflow.png docs/workflow.drawio
> ```
>
> On macOS the CLI is `/Applications/draw.io.app/Contents/MacOS/draw.io`.

## Steps

The numbers match the diagram.

1. **Build the local `infra` repo.** pivot runs `git init infra/`, downloads each component's manifests (the ArgoCD install manifest and the latest cert-manager, valkey-operator and gitea-operator releases, plus a postgres-operator tag), writes a `kustomization.yaml` per directory, and commits each step.
2. **Apply cert-manager** to the cluster.
3. **Create the pivot CA.** pivot creates a self-signed root, a `pivot-ca` CA Certificate in `cert-manager`, and a `pivot-ca` ClusterIssuer, then waits for the CA to be issued. It commits:
   - `cert-manager/pivot-ca.yaml`, the CA objects, so ArgoCD manages them later.
   - `argocd/tls-certs.yaml`, a patch to `argocd-tls-certs-cm` so ArgoCD trusts the CA for `gitea.<namespace>.svc`.

   The local `infra` repo is also set to trust the CA for `https://localhost:3000/`.
4. **Apply ArgoCD and the operators:** postgres-operator, valkey-operator and gitea-operator.
5. **Create Gitea and its users** in the pivot namespace (`--namespace`, default `pivot`):
   - Password Secrets for the admin user and the `argocd` reader. These are created through the API and never committed.
   - A `Gitea` with a certificate from `pivot-ca`.
   - `User`s, the `infra` `Org` (an `admin` team, and a read-only `readers` team that holds `argocd`), and the `infra` `Repo`.

   The custom resources are committed to `gitea/`.
6. **Push to Gitea.** pivot port-forwards `gitea-0:3000`, waits for `/api/healthz`, and pushes to the `local` remote (`https://localhost:3000/infra/infra.git`), checking TLS against the pivot CA. An `origin` remote is also added for `https://<--remote>/infra/infra.git`.
7. **Register the repo with ArgoCD.** pivot creates these directly:
   - The `infra-repo` repository Secret, with the read-only `argocd` user's credentials.
   - The `pivot` AppProject.
   - The `init` Application.

   It commits `init/init.yaml` (the AppProject, the `init` Application and the `init` ApplicationSet) and pushes again.
8. **pivot exits.** ArgoCD syncs `init/`, which creates the `init` ApplicationSet. That generates one Application per directory: `init`, `gitea`, `argocd`, `cert-manager`, `postgres-operator`, `valkey-operator` and `gitea-operator`. From here on, git is the source of truth.

### Access boundaries

- ArgoCD pulls `https://gitea.<namespace>.svc/infra/infra` as `argocd`, which can only read code.
- Every pivot Application is in the `pivot` AppProject. Its only source repo is `infra`, and it allows only the namespaces and cluster-scoped kinds that pivot applied in steps 2–5.
- Passwords come from `--password-file`, stdin, or `PIVOT_PASSWD`, never from a flag.

## Making changes after bootstrap

Changes go through git. ArgoCD applies them.

```bash
cd infra
# edit, then
git commit -am "Update configuration"
pivot proxy &          # tunnels localhost:3000 to gitea-0
pivot password         # the admin password, if it was generated
git push local main
```

See [Making Changes](../README.md#making-changes) for details.

## Planned: provisioning the hub ([#209](https://github.com/hyperspike/pivot/issues/209))

This part isn't built yet. A separate bootstrap tool will provision the hub cluster from outside, since no cluster exists yet to run anything in. Then:

1. It runs `pivot run` against the new cluster (steps 1–8 above).
2. It imports the hub's own cluster definition into the `infra` repo.
3. ArgoCD on the hub manages the hub from git, like every other component.

The bootstrap tool isn't needed again after that.

## Logo credits

The diagram embeds each project's own logo to identify it. The logos are trademarks of their respective projects and are used here only for identification. Sources:

- Kubernetes, Argo, cert-manager: [cncf/artwork](https://github.com/cncf/artwork)
- Gitea: [go-gitea/gitea](https://github.com/go-gitea/gitea/blob/main/assets/logo.svg)
- Valkey: [valkey-io/valkey-io.github.io](https://github.com/valkey-io/valkey-io.github.io/blob/main/static/img/Valkey-logo.svg)
- PostgreSQL: [Wikimedia Commons](https://commons.wikimedia.org/wiki/File:Postgresql_elephant.svg)
- Git: [git-scm.com](https://git-scm.com/downloads/logos)
- GitHub: [primer/octicons](https://github.com/primer/octicons) (`mark-github`)

The SVGs are embedded in `workflow.drawio`, so the diagram doesn't depend on any external files.
