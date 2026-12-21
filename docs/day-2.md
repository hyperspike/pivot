# Day 2: changing the cluster after bootstrap

After `pivot run`, git is the source of truth. Every change goes through a pull request in the in-cluster forge, and Argo CD applies it once it's merged.

![changing the cluster after bootstrap](changes.png)

> Source: [`changes.drawio`](changes.drawio). See [Diagrams](README.md#diagrams) to re-export it.

## Making a change

```bash
cd infra
git switch -c my-change
# edit, then
git commit -am "My change"
pivot proxy &          # tunnels localhost:3000 to forgejo-0
pivot password         # the admin password, if it was generated
git push local my-change
# open a pull request at https://localhost:3000/infra/infra and merge it
```

Merge with **Create merge commit** or **Squash**. The forge signs the commit it makes, and Argo CD only syncs signed commits ([#243](https://github.com/hyperspike/pivot/issues/243)). The [tutorial](../TUTORIAL.md#3-post-installation-making-changes) has the same steps in more detail.

After merging, keep your clone current, so it stays a usable copy (see [Disaster recovery](disaster-recovery.md)):

```bash
git switch main && git pull --ff-only local main
```

## Checking a bootstrap

`pivot check` checks what `pivot run` set up ([#234](https://github.com/hyperspike/pivot/issues/234)). It only reads, and exits 1 if any check fails:

- the pivot CA: the `pivot-ca` Certificate and ClusterIssuer are ready
- with `--acme-email`, the `pivot-acme` ClusterIssuer and Argo CD's Ingress certificate, `argocd-server-ingress-tls`, are ready. A certificate that isn't is usually a challenge the ACME server can't complete; see [DNS and TLS](dns-and-tls.md#publicly-trusted-certificates-with-acme).
- the `Forge` is ready, and its `SigningReady` condition is true. If it isn't, the forge doesn't sign merge commits and Argo CD won't sync them.
- Argo CD's two `OAuthApp`s are ready
- the `pivot` AppProject and the `init` and `charts` ApplicationSets exist. A repo bootstrapped before [#164](https://github.com/hyperspike/pivot/issues/164) has no `charts` ApplicationSet, so that's only a warning.
- every Application in the `pivot` AppProject is `Synced` and `Healthy`. Otherwise the check gives Argo CD's reason: a `ComparisonError` such as an untrusted signature, a failed sync, or the health message. `Progressing`, or `OutOfSync` but `Healthy`, with no error is only a warning, since it's normal right after a merge.
- `infra/` in the working directory has no commits on its branch that the forge lacks, in either `local/main` or the branch's own copy on `local`. This uses what the last push or fetch knows. Commits that exist only on your workstation are lost with it.

Run it right after `pivot run`, and again after a merge if an Application doesn't change. Pass `-n` if you bootstrapped with a different `--namespace`.

## When changes are applied

The forge tells Argo CD about each push to `infra`, so a merge is applied within seconds. The `infra` Repo in `forgejo/forgejo.yaml` has a webhook to `https://argocd-server.argocd.svc/api/webhook`, of type `gogs`, which is the format Argo CD reads from Gitea and Forgejo. The forge signs it with the secret in the `argocd-webhook` Secret in the pivot namespace. Argo CD checks the signature against `webhook.gogs.secret` in `argocd-secret`. pivot puts the same random value in both, and commits neither. Argo CD refreshes the Applications whose `repoURL` is the repo the push names, by its public URL, `https://<--remote>/infra/infra`, which is why Argo CD pulls the repo from there. On a repo bootstrapped before that, see [Pulling the infra repo from --remote](upgrading.md#pulling-the-infra-repo-from---remote).

For the forge to reach argocd-server and verify it:

- argocd-server serves a certificate from the pivot CA (`argocd/argocd-server-tls.yaml`). It uses the `argocd-server-tls` Secret in place of its self-signed certificate, and so does its Ingress at `<--argocd-host>`.
- The Forge sets `trustCertIssuer: true`, so the forge trusts the pivot CA for its own requests. This needs forge-operator v0.9.0 or later.
- The Forge's `spec.webhookHosts` lists `argocd-server.argocd.svc`, since the forge refuses in-cluster addresses by default. forge-operator writes it to the forge's allow list in the form each release reads, with argocd-server's ClusterIP for Gitea 28 and later, which only admit a private address by its IP. A repo whose Forge still has the `[webhook] ALLOWED_HOST_LIST` pivot used to set in `spec.config` loses its webhook on Gitea 28; see [The forge's webhook allow list](upgrading.md#the-forges-webhook-allow-list).

Argo CD still polls about every 3 minutes, which catches anything a missed webhook leaves behind. To check deliveries, open the `infra` repo's **Settings → Webhooks** in the forge. Each delivery shows Argo CD's response.

Repos bootstrapped before this have no webhook. To add one, create the secret in both places, then add `trustCertIssuer`, `webhookHosts` and the Repo's `webhooks` entry through a pull request, as a new `pivot run --dry-run` writes them:

```bash
secret=$(openssl rand -hex 32)
kubectl -n pivot create secret generic argocd-webhook --from-literal=secret="$secret"
kubectl -n argocd patch secret argocd-secret --type merge -p "{\"stringData\":{\"webhook.gogs.secret\":\"$secret\"}}"
```

To apply a merge before the webhook or the poll does:

- In the Argo CD UI, open the Application and click **Refresh**.
- With the CLI: `argocd app get <app> --refresh`
- With kubectl: `kubectl -n argocd annotate application <app> argocd.argoproj.io/refresh=normal --overwrite`

## Sync policy

Every Application pivot creates, `init` and the ones the `init` and `charts` ApplicationSets generate, uses the same sync policy ([#223](https://github.com/hyperspike/pivot/issues/223)):

```yaml
syncPolicy:
  automated:
    selfHeal: true
  syncOptions:
    - ServerSideApply=true
```

That means:

- **Automated sync.** A new signed commit on `main` is applied without a manual sync.
- **No prune.** If you delete a file or object from `infra`, its object stays in the cluster. Delete it with `kubectl` too, or from the Argo CD UI, where it shows as needing pruning.
- **Self-heal.** A change made with `kubectl` to an object Argo CD manages is reverted within seconds. To change it, change it in git. Objects Argo CD doesn't manage, and fields the manifests don't set (such as a webhook's `caBundle` injected by cert-manager), are left alone. To make a temporary change by hand, turn off self-heal on that Application first: patching the Application doesn't last, since its ApplicationSet regenerates it, so change the ApplicationSet's template in `init/init.yaml` through a pull request.
- **Server-side apply.** Argo CD applies with server-side apply, like `pivot run` does, so objects carry no `last-applied-configuration` annotation and CRDs over its 256 KiB limit still sync. Repos bootstrapped before this was turned on need it added by hand: see [Syncing with server-side apply](upgrading.md#syncing-with-server-side-apply).
- **Removing an ApplicationSet element deletes its Application, but not its objects.** pivot's ApplicationSets set `preserveResourcesOnDeletion`, so the Applications they generate have no `resources-finalizer`, and the objects stay in the cluster. On a repo bootstrapped before that, they have it, and removing an element deletes its objects too: add `syncPolicy: {preserveResourcesOnDeletion: true}` to the `spec` of both ApplicationSets in `init/init.yaml` through a pull request first.

Prune stays off by default because Argo CD manages itself and the forge: a commit that dropped their manifests would delete the repo and the controller that could put it back. To turn it on for your own apps, set `prune: true` in their Application's `syncPolicy.automated`. To protect a single object from pruning, annotate it with `argocd.argoproj.io/sync-options: Prune=false`.

Repos bootstrapped before self-heal was turned on don't have it. To add it, set `selfHeal: true` under `automated` in both places in `init/init.yaml` that [Syncing with server-side apply](upgrading.md#syncing-with-server-side-apply) lists, and merge it through a pull request. Check first that every Application is `Synced`: self-heal reverts any drift that's already there.

## Adding an app

The `init` ApplicationSet, which syncs directories of plain manifests, uses a **list** of directories, not a scan of the repo ([#233](https://github.com/hyperspike/pivot/issues/233)). A new top-level directory does nothing until you add it to that list. The `pivot` AppProject also only allows the namespaces and cluster-scoped kinds that `pivot run` applied. To add an app called `myapp`, in one pull request:

1. **Add the directory**, with a `kustomization.yaml` that sets the namespace:

   ```text
   infra/myapp/
   ├── kustomization.yaml
   ├── namespace.yaml
   └── deployment.yaml
   ```

   ```yaml
   # infra/myapp/kustomization.yaml
   namespace: myapp
   resources:
   - namespace.yaml
   - deployment.yaml
   ```

   Every Application's destination namespace is `argocd`, so set `namespace:` in the kustomization. Otherwise objects without a namespace end up in `argocd`.

2. **Add it to the ApplicationSet** in `init/init.yaml`:

   ```yaml
   kind: ApplicationSet
   spec:
     generators:
     - list:
         elements:
         # ...the existing elements
         - path: myapp
   ```

3. **Allow its namespace in the `pivot` AppProject**, in the same file:

   ```yaml
   kind: AppProject
   spec:
     destinations:
     # ...the existing destinations
     - namespace: myapp
       server: https://kubernetes.default.svc
   ```

   If the app has cluster-scoped objects other than its Namespace, such as CRDs or ClusterRoles of kinds pivot didn't install, add each kind to `clusterResourceWhitelist` as well.

Once Argo CD has synced `init/`, the ApplicationSet creates a `myapp` Application.

pivot's own components are in the other ApplicationSet, `charts`, which installs each from its Helm chart in the forge's package registry, pinned by digest ([#164](https://github.com/hyperspike/pivot/issues/164)). To install an app from a chart the same way, push the chart to the registry, add an element to `charts` with its `path`, `namespace`, `chartURL` and `digest`, add `<path>/values.yaml` and a `<path>/kustomization.yaml` holding its namespace, and add the chart's `oci://` URL to the AppProject's `sourceRepos`. Argo CD pulls it as the `argocd` user, which can read the `infra` org's packages, and needs a repository Secret for the URL, like the `chart-*` ones pivot created in `argocd`. See [Upgrading a component](upgrading.md#upgrading-a-component) for pushing a chart.

Everything in `pivot` shares one AppProject, so an app gets the same rights as the platform. Options under discussion in #233 include a separate, narrower AppProject for workloads, and a `pivot app add` scaffold. If you add your own AppProject, copy the `sourceIntegrity` block from the `pivot` one. Without it, Argo CD syncs that project's apps from unsigned commits.

For building and deploying your own images from the in-cluster forge, see [#239](https://github.com/hyperspike/pivot/issues/239) (the forge's Actions, and a sample app) and [#241](https://github.com/hyperspike/pivot/issues/241) (argocd-image-updater).

## Secrets

With `pivot run --secrets openbao`, apps' secrets go in OpenBao and External Secrets Operator syncs them into Secrets: see [Secrets with OpenBao](secrets.md). Without it, pivot installs no secrets solution ([#228](https://github.com/hyperspike/pivot/issues/228)). **Don't commit plaintext Secrets to `infra`.** Anyone who can read the repo can read them, including the `argocd` reader, and they stay in git history.

Until there is one, the options are:

| Approach | How | Trade-offs |
|---|---|---|
| Create Secrets by hand | `kubectl create secret ...` outside git | Simple. Argo CD doesn't manage them, so self-heal leaves them alone, but they aren't in git, so a rebuild has to recreate them. |
| [Sealed Secrets](https://github.com/bitnami-labs/sealed-secrets) | Add the controller as a component directory (see [Adding an app](#adding-an-app)), and commit `SealedSecret`s | Fits pivot's model best: the encrypted objects live in git. The controller's key is a new secret to back up. |
| [SOPS](https://github.com/getsops/sops) with KSOPS | Commit encrypted files that a kustomize plugin decrypts | Needs a plugin in Argo CD's repo-server, which changes `argocd/`. |
| [External Secrets Operator](https://external-secrets.io/) | Commit `ExternalSecret`s that point at an outside store | Needs an outside secret store (Vault, a cloud KMS, and so on). |

An optional component that pivot installs and commits like the operators is proposed in #228.

## Other day-2 tasks

- [Upgrading components](upgrading.md#upgrading-a-component) ([#229](https://github.com/hyperspike/pivot/issues/229))
- [Disaster recovery](disaster-recovery.md) ([#222](https://github.com/hyperspike/pivot/issues/222))
- [Teardown](teardown.md) ([#231](https://github.com/hyperspike/pivot/issues/231))
- Trusting a new forge signing key: [If the forge's signing key changes](../TUTORIAL.md#if-the-forges-signing-key-changes)
