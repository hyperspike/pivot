# Upgrading an existing `infra` repo

`pivot run` is a one-shot, so a newer pivot only changes what a fresh bootstrap generates. An `infra` repo bootstrapped by an older pivot is changed through git, like everything else after bootstrap.

- [Upgrading a component](#upgrading-a-component): a newer Argo CD, cert-manager or operator ([#229](https://github.com/hyperspike/pivot/issues/229))
- [Upgrading Forgejo](#upgrading-forgejo): the release the `Forge` runs
- [The forge's webhook allow list](#the-forges-webhook-allow-list): before Gitea 28 refuses the webhook to Argo CD
- [From gitea-operator to forge-operator](#from-gitea-operator-to-forge-operator) ([#214](https://github.com/hyperspike/pivot/issues/214))
- [Adding ArgoCD SSO through Gitea](#adding-argocd-sso-through-gitea) ([#213](https://github.com/hyperspike/pivot/issues/213))
- [From Zalando postgres-operator to CloudNativePG](#from-zalando-postgres-operator-to-cloudnativepg) ([#249](https://github.com/hyperspike/pivot/issues/249))
- [Syncing with server-side apply](#syncing-with-server-side-apply), needed before upgrading Argo CD or CloudNativePG through git
- [Fixing the SSO issuer](#fixing-the-sso-issuer), for repos whose `oidc.config` issuer ends in a slash
- [Giving the forge's Ingress a certificate](#giving-the-forges-ingress-a-certificate), for repos whose `Forge` has no `spec.ingress.certificate`
- [Adding AGENTS.md](#adding-agentsmd), for repos without the instructions for coding agents

`pivot upgrade` ([#235](https://github.com/hyperspike/pivot/issues/235)) moves the components to the releases a newer pivot pins. It doesn't do the migrations below. With `pivot run --renovate`, Renovate's Dependency Dashboard issue in `infra` says when there's a newer pivot to upgrade with; Renovate doesn't move pivot's components itself, since each is a chart `pivot upgrade` checks and pushes to the forge. See [Renovate](renovate.md#the-pivot-release).

## Upgrading a component

Since [#164](https://github.com/hyperspike/pivot/issues/164), each component is installed from its Helm chart. The chart is in the `infra` org's package registry in the forge, and the `charts` ApplicationSet in `init/init.yaml` pins it by the digest of its OCI manifest. The component's directory holds only `values.yaml` and a kustomization. To upgrade one, push the new chart to the registry, then change its digest, and its values if the new release needs that, in a pull request. Argo CD installs the new chart once the pull request is merged. Pushing a chart alone changes nothing, since Argo CD pulls by digest.

Repos bootstrapped before #164 vendor each release manifest instead; see [Repos with vendored manifests](#repos-with-vendored-manifests).

Read the component's release notes first, and upgrade one component per pull request, so a failed sync points at one change.

### With `pivot upgrade`

Install the newer pivot. Check out `main` in `infra/` and pull what the forge has merged (`pivot pull --main`). Then run `pivot upgrade` from the directory that holds `infra/`, with the same `--context`, `-n` and `-u` you bootstrapped with:

```text
$ pivot upgrade --dry-run
argo-cd: v3.6.4 → v3.7.0 (chart 10.21.0)
cert-manager: up to date, chart v1.21.3
...
forgejo: 11.0.1 → 17.0.4 (spec.image of the Forge in forgejo/forgejo.yaml)
$ pivot upgrade argo-cd
argo-cd: v3.6.4 → v3.7.0 (chart 10.21.0)

Committed to branch pivot-upgrade in infra/. Review it, then push it and open a pull request:
...
```

For each component named, or every component if none is, it:

1. pulls the chart this pivot pins and checks it against the pinned digest and the publisher's signature, as `pivot run` does
2. renders it with the repo's `<component>/values.yaml`, for the cluster's Kubernetes version and APIs, so a chart that needs different values fails now and not in Argo CD
3. pushes it to the `infra` org's registry through a port-forward on a free local port, so a running `pivot proxy` doesn't get in the way, as the admin user. The password comes from `--password-file` or `PIVOT_PASSWD`, or else from the cluster, as `pivot password` reads it.
4. on a new branch (`--branch`, default `pivot-upgrade`), commits a change per component: the new digest in the `charts` ApplicationSet, any cluster-scoped kinds or namespaces the new chart needs added to the `pivot` AppProject, and the version in `README.md`
5. then, on the same branch, commits the `Forge`'s new Forgejo image, if it moves it; see [Upgrading Forgejo](#upgrading-forgejo)
6. last, when you name no components and this pivot is a release newer than the one in `README.md`'s pivot row, or the README has none, sets that row to this release (`Record pivot v0.9.0`). [Renovate](renovate.md#the-pivot-release) reads the row to tell when there's a newer pivot. A pivot built from a commit, not a release, leaves it.

Nothing changes in the cluster until you merge, since Argo CD pulls each chart by the digest in git. Push the branch and merge it through a pull request as in step 4 of [By hand](#by-hand).

It refuses to start unless `infra/` has nothing uncommitted and is on a `main` that has every commit `local/main` has, as of the last fetch, so the branch starts from what the forge merged. When it's done, it checks `main` out again. If a commit fails, it checks `main` out and deletes the branch, so you can run it again once you've fixed the cause. It checks that it can edit each digest before it pushes anything.

It skips components that are already up to date. It also skips a component when the repo's `README.md` lists a newer release than this pivot pins, so an older pivot doesn't downgrade it. When the README lists the same release but the repo pins another chart, such as one you pushed by hand, or lists no release for the component, it can't tell which chart is newer, so it only replaces it when you name the component. `--dry-run` reports what would change, and doesn't push or commit. It needs no cluster, and renders for the Kubernetes version a dry `pivot run` uses.

What it leaves to you:

- **`values.yaml`.** It never changes them. If a component's values differ from what this pivot would generate, because you edited them or pivot's defaults changed, it says so. Compare the file with `internal/chart/values/<component>.yaml` in the new pivot's source.
- **The order.** Upgrade Argo CD and forge-operator one at a time (`pivot upgrade argo-cd`), and watch them sync before the next, since they manage themselves and the forge. See the list below.
- **Migrations** like the ones further down this page, and repos with vendored manifests.
- **A pull request.** It commits on a branch and doesn't push it. Its commits aren't signed. Argo CD checks only the commit at the head of `main`, so merge with a merge commit or a squash: the forge signs the commit it makes. A fast-forward or rebase merge leaves one of pivot's unsigned commits at the head, and Argo CD won't sync anything until a signed commit lands.

### By hand

1. **Pull the chart and check its signature.** Every chart pivot installs is signed with a `.prov` file, and pivot carries the keys, with where each comes from, in [`internal/chart/keys`](../internal/chart/keys/README.md). Import the publisher's key into a keyring, then:

   ```bash
   helm pull oci://ghcr.io/argoproj/argo-helm/argo-cd --version "$chart_version" --verify --keyring ~/.gnupg/pubring.gpg
   ```

   | Component | Chart |
   |---|---|
   | Argo CD | `oci://ghcr.io/argoproj/argo-helm/argo-cd` |
   | cert-manager | `oci://quay.io/jetstack/charts/cert-manager` |
   | CloudNativePG | `oci://ghcr.io/cloudnative-pg/charts/cloudnative-pg` |
   | valkey-operator | `oci://ghcr.io/hyperspike/charts/valkey-operator` |
   | forge-operator | `oci://ghcr.io/hyperspike/charts/forge-operator` |
   | Argo CD Image Updater, with `--image-updater` | `oci://ghcr.io/argoproj/argo-helm/argocd-image-updater`. Bump the init container's image in `argocd-image-updater/values.yaml` with it. |
   | renovate-operator, with `--renovate` | `oci://ghcr.io/mogenius/helm-charts/renovate-operator`. It has no `.prov`; check it with cosign, as [keys/README.md](../internal/chart/keys/README.md) shows. |
   | Gatekeeper, with `--gatekeeper` | `https://open-policy-agent.github.io/gatekeeper/charts/gatekeeper-<version>.tgz`, unsigned: download it and check it as [`internal/chart/keys`](../internal/chart/keys/README.md) does |

   A chart's version isn't its component's: check the chart's `appVersion`.
2. **Push it to the registry** as a member of the `infra` org's `admin` team. The forge sends clients to its public address (`--remote`) for a token, so push there, trusting the pivot CA:

   ```bash
   kubectl -n cert-manager get secret pivot-ca -o jsonpath='{.data.ca\.crt}' | base64 -d > pivot-ca.crt
   helm registry login git.local.net --ca-file pivot-ca.crt -u pivot
   helm push argo-cd-"$chart_version".tgz oci://git.local.net/infra --ca-file pivot-ca.crt
   ```

   `helm push` prints the manifest's digest. It differs from what `pivot run` would push for the same chart, since Helm adds a timestamp. That's fine: what matters is the digest you pin.
3. **Change the digest.** On a branch, set the component's `digest` in the `charts` ApplicationSet's list in `init/init.yaml` to the one `helm push` printed. Compare the new chart's default values with the old one's (`helm show values`), change `<component>/values.yaml` if you need to, and update the version in `infra/README.md`.
4. **Merge it.**

   ```bash
   git commit -am "Upgrade Argo CD to $chart_version"
   pivot proxy &
   git push local upgrade-argocd
   # open a pull request at https://localhost:3000/infra/infra and merge it with a merge commit or a squash
   ```

   Not a fast-forward or rebase, which would put your unsigned commit at the head of `main`: Argo CD only syncs a signed commit there, and the forge signs the commit a merge or squash makes. Argo CD syncs `init` first, which updates the ApplicationSet, and then the component's Application.

Things to watch:

- **Argo CD and forge-operator manage themselves and the forge.** If an Argo CD upgrade breaks its sync, it can't fix itself through git. Render the chart from the merged `main` and apply it yourself:

  ```bash
  helm template argocd oci://git.local.net/infra/argo-cd@"$digest" --ca-file pivot-ca.crt \
    --namespace argocd --include-crds -f infra/argocd/values.yaml | kubectl apply --server-side -f -
  kubectl apply --server-side -k infra/argocd
  ```

  Argo CD has to keep supporting the AppProject's `sourceIntegrity` policy, or it stops syncing anything.
- **The registry lives in the cluster it serves.** If the forge is down, Argo CD can't pull any chart, its own included. Pull them from upstream again, as above; see [Disaster recovery](disaster-recovery.md).
- **forge-operator installs its CRDs when it starts**, not from its chart. After an upgrade, wait for the new operator to be running before you merge changes that use new fields of `Forge`, `Repo` and the others.
- **New namespaces or cluster-scoped kinds.** If a release adds a cluster-scoped kind (a new CRD, or a new kind of webhook configuration) that the `pivot` AppProject doesn't allow, the sync fails with a permission error. Add the kind to `clusterResourceWhitelist` in `init/init.yaml` first. See [Adding an app](day-2.md#adding-an-app).
- **No prune.** Objects that a new release no longer ships aren't deleted (see [Sync policy](day-2.md#sync-policy)). Find them in the Argo CD UI, where they're marked for pruning, and delete them if the release notes say to.

### Upgrading Forgejo

A Forgejo `Forge` runs the image in its `spec.image`, which `pivot run` pins to the Forgejo release the pinned forge-operator is tested with. Upgrading forge-operator doesn't change it. `pivot upgrade` does: it moves the image to the release the newer pivot pins, as the component `forgejo`, so `pivot upgrade forgejo` moves only the image.

It moves the image only when all of these hold:

- it's the official image, `codeberg.org/forgejo/forgejo:<release>`, or its rootless variant, `<release>-rootless`. The variant stays as it is.
- `<release>` is a whole release, such as `11.0.1`, older than the one this pivot pins. A floating tag such as `11` or `latest` is left alone, since pivot can't tell which release it is.
- the repo already pins this pivot's forge-operator chart. The new release is the one that forge-operator is tested with. If forge-operator is upgraded in the same run, `pivot upgrade` says the image waits for it. Merge the forge-operator upgrade, wait for it to sync, and run `pivot upgrade` again.

It leaves everything else alone and says why: a Gitea `Forge`, which has no `spec.image` and is upgraded with forge-operator; an image from a mirror or another registry, or pinned by digest; a release that's already this pivot's, or newer. It never switches a `Forge` from Gitea to Forgejo or back.

The change is one line, `spec.image` of the `Forge` in `forgejo/forgejo.yaml`, or `gitea/gitea.yaml` for a cluster bootstrapped with `--forge gitea` or by pivot v0.6.0 and earlier. It's in a commit of its own, after the components'. It needs no cluster, since there's no chart to push. Once it's merged, forge-operator upgrades Forgejo. If the change is an upgrade path Forgejo doesn't support, or is waiting for its pre-upgrade backup, the pod keeps the old release, and the `Forge`'s `ImageApplied` condition says why. Check it after the sync.

To move an image `pivot upgrade` leaves alone, such as a mirror's, change `spec.image` yourself, through a pull request.

### The forge's webhook allow list

pivot used to let the forge's webhook reach Argo CD with `[webhook] ALLOWED_HOST_LIST: external,argocd-server.argocd.svc` in the `Forge`'s `spec.config`. Gitea 28 ignores `external`, and admits a private address, such as argocd-server's, only by its IP in `[security] ALLOWED_HOST_LIST`. So once a Gitea `Forge` runs Gitea 28, its webhook to Argo CD is refused, and Argo CD only applies a merge at its next poll, about 3 minutes later. A Gitea `Forge` has no `spec.image`, so it moves to Gitea 28 with forge-operator v0.10.0 and later, which default to 28.5.0. Forgejo isn't affected yet.

forge-operator v0.10.1 adds `spec.webhookHosts`, which it writes in the form each forge release reads, and `pivot run` sets it. `pivot upgrade` moves an older `Forge` to it, as the component `webhook`: it adds `argocd-server.argocd.svc` to `spec.webhookHosts`, and removes pivot's `[webhook] ALLOWED_HOST_LIST`, in a commit of its own, after the image's. As for the image, it waits until the repo pins this pivot's forge-operator, since an older one's CRD drops the field: merge the forge-operator upgrade, wait for it to sync, then run `pivot upgrade` again. Once the change syncs, forge-operator rewrites the forge's config, which rolls its pod.

```text
$ pivot upgrade webhook --dry-run
webhook: argocd-server.argocd.svc to spec.webhookHosts of the Forge in gitea/gitea.yaml, in place of spec.config's [webhook] ALLOWED_HOST_LIST, which Gitea 28 ignores
```

An `ALLOWED_HOST_LIST` that isn't the one pivot set, for example because you added hosts, is left as it is, and reported. Move those hosts to `spec.webhookHosts` yourself. Since forge-operator writes an `ALLOWED_HOST_LIST` of your own in `spec.config` over the one it makes, remove yours once its hosts are moved.

To check deliveries after the sync, open the `infra` repo's **Settings → Webhooks** in the forge.

### Repos with vendored manifests

Repos bootstrapped before #164 keep working as they are: each component's release manifest is vendored into its directory, and the `init` ApplicationSet syncs every directory. To upgrade a component there, replace that file on a branch and merge it through a pull request.

On a repo bootstrapped before server-side apply was turned on, do [Syncing with server-side apply](#syncing-with-server-side-apply) first, or upgrades of Argo CD and CloudNativePG fail to sync.

Fetch the new manifest. Each line uses the URL that `pivot run` used:

| Component | Command |
|---|---|
| Argo CD | `curl -fsSL -o argocd/argocd.yaml https://raw.githubusercontent.com/argoproj/argo-cd/$tag/manifests/install.yaml` |
| cert-manager | `curl -fsSL -o cert-manager/cert-manager.yaml https://github.com/cert-manager/cert-manager/releases/download/$tag/cert-manager.yaml` |
| valkey-operator | `curl -fsSL -o valkey-operator/valkey-operator.yaml https://github.com/hyperspike/valkey-operator/releases/download/$tag/install.yaml` |
| forge-operator | `curl -fsSL -o forge-operator/forge-operator.yaml https://github.com/hyperspike/forge-operator/releases/download/$tag/install.yaml` |
| CloudNativePG | `curl -fsSL -o cloudnative-pg/cloudnative-pg.yaml https://github.com/cloudnative-pg/cloudnative-pg/releases/download/$tag/cnpg-${tag#v}.yaml` |

Repos bootstrapped before [#249](https://github.com/hyperspike/pivot/issues/249) have `postgres-operator/` instead of `cloudnative-pg/`. pivot assembled its manifest from four files of the tagged source:

```bash
git clone --depth 1 --branch "$tag" https://github.com/zalando/postgres-operator /tmp/pgo
for f in configmap operator-service-account-rbac postgres-operator api-service; do
  cat /tmp/pgo/manifests/$f.yaml; echo ---
done > postgres-operator/postgres-operator.yaml
```

CloudNativePG keeps patch releases on more than one minor line, so read its [supported releases](https://cloudnative-pg.io/documentation/current/supported_releases/) before moving to a new minor version.

Update the version in `infra/README.md`, then commit, push the branch and merge it. If an Argo CD upgrade breaks its sync, fix it with `kubectl apply --server-side -k infra/argocd` from the merged `main`.

Moving such a repo to charts isn't automated. It means replacing each vendored manifest with a `values.yaml`, moving the Argo CD patches into `argocd/values.yaml`, pushing the charts, and replacing the components in the `init` ApplicationSet with a `charts` ApplicationSet like the one a new bootstrap generates. A fresh `pivot run --dry-run` shows the layout.

## From gitea-operator to forge-operator

gitea-operator was renamed to [forge-operator](https://github.com/hyperspike/forge-operator) in v0.5.0. pivot now installs it from `forge-operator/`, which the `init` ApplicationSet turns into a `forge-operator` Application in the `forge-operator` namespace. Older repos have `gitea-operator/`, deployed to the `gitea-operator` namespace.

The two operators must not run at the same time: they take their leader-election lease in their own namespaces, so both would reconcile the same Gitea resources. The steps below stop the old one before the new one starts.

1. **Stop the old operator.** Repos this old were bootstrapped without self-heal, so ArgoCD's automated sync doesn't undo this. If you've turned self-heal on since, turn it off for `gitea-operator` first (see [Sync policy](day-2.md#sync-policy)), or Argo CD scales it back up.

   ```bash
   kubectl -n gitea-operator scale deployment gitea-operator-controller-manager --replicas=0
   ```

2. **Move the directory and fetch the new release.**

   ```bash
   cd infra
   git mv gitea-operator forge-operator
   git mv forge-operator/gitea-operator.yaml forge-operator/forge-operator.yaml
   tag=$(curl -s https://api.github.com/repos/hyperspike/forge-operator/releases/latest | jq -r .tag_name)
   curl -sL -o forge-operator/forge-operator.yaml \
     "https://github.com/hyperspike/forge-operator/releases/download/$tag/install.yaml"
   ```

   Then edit `forge-operator/kustomization.yaml`: set `namespace: forge-operator` and list `forge-operator.yaml` under `resources`.

3. **Update `init/init.yaml`.**
   - In the `pivot` AppProject, add a destination for the new namespace:

     ```yaml
     - namespace: forge-operator
       server: https://kubernetes.default.svc
     ```

   - In the `init` ApplicationSet, change the `gitea-operator` list element to `path: forge-operator`.

4. **Commit and push.**

   ```bash
   git commit -am "Move to forge-operator"
   pivot proxy &
   git push local main
   ```

   ArgoCD replaces the `gitea-operator` Application with a `forge-operator` one, which installs the new operator and updates the CRDs. pivot's Applications have no deletion finalizer, so removing the old Application leaves its objects in the cluster.

5. **Delete the old operator's objects.** Delete the namespace and the cluster-scoped objects named `gitea-operator-*`. **Do not delete the CRDs** (`*.hyperspike.io`): that would delete Gitea and everything in it. Don't use `kubectl delete -f` with the old `install.yaml` either, because it includes the CRDs.

   ```bash
   kubectl delete namespace gitea-operator
   kubectl get clusterrole,clusterrolebinding,validatingwebhookconfiguration,mutatingwebhookconfiguration -o name \
     | grep '/gitea-operator-' | xargs -r kubectl delete
   ```

   Then remove the `gitea-operator` destination from the `pivot` AppProject in `init/init.yaml`.

6. **Change `kind: Gitea` to `kind: Forge`**, in a separate commit, once the new operator has migrated the instance:

   ```bash
   kubectl wait gitea --all -A --for=condition=Migrated --timeout=10m
   sed -i.bak 's/^kind: Gitea$/kind: Forge/' gitea/gitea.yaml && rm gitea/gitea.yaml.bak
   git commit -am "Use the Forge kind"
   git push local main
   ```

   ArgoCD applies the `Forge` before it prunes the `Gitea`. See forge-operator's [moving from `Gitea` to `Forge`](https://github.com/hyperspike/forge-operator/blob/main/docs/gitea/upgrading.md#moving-from-gitea-to-forge) for what the operator does in between.

## Adding ArgoCD SSO through Gitea

New bootstraps sign people in to ArgoCD through the forge (see the [workflow](workflow.md)). It needs forge-operator with the `OAuthApp` resource, so finish the migration above first. To add it to an older repo, which still vendors Argo CD's manifest, generate the settings with a dry run in an empty directory, using the same `--namespace` and `--remote` as the original bootstrap, and `--forge gitea`, since a repo this old runs Gitea:

```bash
mkdir /tmp/pivot-sso && cd /tmp/pivot-sso
pivot run --dry-run --forge gitea --namespace pivot --remote git.example.com --argocd-host argocd.example.com
cp infra/argocd/oauthapps.yaml <your infra>/argocd/
```

In your repo, add `oauthapps.yaml` to `resources` in `argocd/kustomization.yaml`. A dry run no longer writes the `argocd-cm` and `argocd-rbac-cm` patches older repos use: the same settings are at the end of `infra/argocd/values.yaml`, under `configs.cm` and `configs.rbac`. Write them as patches in your repo:

- `argocd/oidc.yaml`, a `ConfigMap` named `argocd-cm` whose `data` has `url: https://<--argocd-host>` and the `oidc.config` from `values.yaml`
- `argocd/rbac.yaml`, a `ConfigMap` named `argocd-rbac-cm` whose `data` has the `policy.csv` and `scopes` from `values.yaml`

and list both under `patches`. A dry run issues no CA, so add the pivot CA to `oidc.config` yourself, as `rootCA`:

```bash
kubectl -n cert-manager get secret pivot-ca -o jsonpath='{.data.ca\.crt}' | base64 -d
```

Then commit and push.

## From Zalando postgres-operator to CloudNativePG

New bootstraps run the forge's database on [CloudNativePG](https://cloudnative-pg.io/) ([#249](https://github.com/hyperspike/pivot/issues/249)). An `infra` repo bootstrapped before that keeps working unchanged: its `Forge` has no `spec.postgres.provider`, which forge-operator reads as `zalando`, and its `postgres-operator/` directory still installs Zalando's operator. Nothing has to move.

Moving an existing Forge to CloudNativePG means moving its data, and forge-operator doesn't do that. Changing `provider` to `cnpg` on a live Forge would point the forge at a new, empty database. A migration would have to:

1. Install CloudNativePG alongside postgres-operator: add a `cloudnative-pg/` directory as a new bootstrap generates it, list it in the `init` ApplicationSet, and allow `cnpg-system` and its cluster-scoped kinds in the `pivot` AppProject (see [Adding an app](day-2.md#adding-an-app)).
2. Stop the forge, so nothing writes to the database.
3. Create a CloudNativePG `Cluster` that imports the forge's database from the Zalando one ([`bootstrap.initdb.import`](https://cloudnative-pg.io/documentation/current/database_import/)), named as forge-operator expects: `<forge>-db`, with database and owner `<forge>`.
4. Set `spec.postgres.provider: cnpg` on the `Forge` in `gitea/gitea.yaml`, and start the forge again.
5. Once the forge works, remove the Zalando `postgresql` and then postgres-operator (see [Teardown](teardown.md) for the order).

**This path hasn't been tried yet.** Back up first: `gitea dump`, or a `pg_dump` of the Zalando database. Until it's documented and tested, staying on Zalando is the safe choice for an existing install.

## From the chart's Redis to Argo CD's Valkey

New bootstraps run Argo CD's cache as a standalone Valkey from valkey-operator, `argocd-redis` in the `argocd` namespace, instead of the Argo CD chart's Redis (see [Valkey](../README.md#valkey)). They also take `--profile` ([Profiles](../README.md#profiles)). An `infra` repo bootstrapped before that keeps working unchanged. Its `argocd/values.yaml` still runs the chart's Redis, with the password the chart's `redis-secret-init` Job generated, in the `auth` key of the Secret `argocd-redis`. `pivot upgrade` leaves those values alone, and reports that they differ from this pivot's defaults.

Moving it means replacing a Deployment and Service named `argocd-redis` with a Valkey whose Service has the same name, so it can't be done in a single sync. Argo CD only loses its cache, which it rebuilds. A migration would have to:

1. Add a `redis-password` key to the Secret `argocd-redis`, with the same value as its `auth` key.
2. On a crucible hub, set `redisPasswordKey: redis-password` in `argocd-agent-principal/values.yaml`.
3. In `argocd/values.yaml`, replace `redisSecretInit` with the `redis`, `redisSecretInit` and `externalRedis` settings in `internal/chart/values/argocd.yaml` of this pivot's source. Merge that, and wait for Argo CD to prune the chart's `argocd-redis` Deployment and Service.
4. Add `argocd/argocd-redis.yaml` as a new bootstrap generates it (`ArgoRedisValkey` in `internal/kubernetes/argo_redis.go`), list it in `argocd/kustomization.yaml`, and merge that.
5. On a hub, delete the `argocd-agent-principal-redis` NetworkPolicy from `argocd-agent-principal/principal.yaml`: it selects the chart's Redis pods, which are gone. The Valkey's own policy lets the principal in.

Between steps 3 and 4, Argo CD has no cache, and its components log connection errors.

**This path hasn't been tried yet.** Until it's documented and tested, staying on the chart's Redis is the safe choice for an existing install.

## Syncing with server-side apply

New bootstraps sync every Application with `ServerSideApply=true`. Without it, Argo CD applies client-side, which stores a copy of each object in its `kubectl.kubernetes.io/last-applied-configuration` annotation. Annotations are capped at 256 KiB, and some CRDs are bigger than that: Argo CD's own `applicationsets.argoproj.io`, and CloudNativePG's `poolers` and `clusters`. A sync that changes them fails with `metadata.annotations: Too long`. `pivot run` applies everything server-side, so a bootstrap never hits this. The first upgrade through git does.

On an older repo, add the option on a branch, in both places in `init/init.yaml`: the `init` Application's `spec.syncPolicy`, and the `init` ApplicationSet's `spec.template.spec.syncPolicy`:

```yaml
syncPolicy:
  automated: {}   # new bootstraps also set selfHeal: true; see Sync policy in day-2.md
  syncOptions:
    - ServerSideApply=true
```

Merge it through a pull request. The `init` Application syncs `init/` itself, so it picks the change up and regenerates the other Applications with it. Check that each one has it:

```bash
kubectl -n argocd get applications -o custom-columns=NAME:.metadata.name,OPTIONS:.spec.syncPolicy.syncOptions
```

Argo CD applies server-side with `--force-conflicts`, so it takes over the fields that `pivot run` set, under its own field manager. Objects keep any `last-applied-configuration` annotation from earlier client-side syncs. It's harmless and is left in place.

## Fixing the SSO issuer

pivot used to write the issuer in Argo CD's `oidc.config` as `https://<--remote>/`, with a trailing slash. Gitea 1.27.3 and Forgejo 17.0.3 advertise their issuer without it. Argo CD refuses a provider whose discovery document names a different issuer than it was given, so nobody can sign in to Argo CD through the forge. argocd-server's log says `issuer did not match the issuer returned by provider`. The local `admin` account still works.

`pivot upgrade` doesn't change it. Don't remove the slash without checking: an older Gitea may still advertise the issuer with it, and there removing it would break a working sign-in. First check what the forge advertises:

```bash
curl -s https://<--remote>/.well-known/openid-configuration | jq -r .issuer
```

If that differs from `issuer:` in `oidc.config`, under `configs.cm` in `argocd/values.yaml`, change `issuer:` to match it exactly. For a forge that advertises `https://git.example.com`:

```yaml
configs:
  cm:
    oidc.config: |
      name: Gitea
      issuer: https://git.example.com
```

Merge it through a pull request.

## Giving the forge's Ingress a certificate

pivot used to create the `Forge` without `spec.ingress.certificate`. forge-operator then issues no certificate for the Ingress at `--remote`, and the ingress controller serves its own default one. Argo CD refuses it, so it can't pull the charts from the forge's registry, whose token endpoint is at `--remote`, and SSO fails too. The Applications from the `charts` ApplicationSet show `x509: certificate is valid for ingress.local, not git.example.com`.

If you made the `gitea-ingress-tls` Secret in the pivot namespace yourself, leave this alone: cert-manager would overwrite it. Otherwise, in `gitea/gitea.yaml`, add `certificate` to the `Forge`'s `ingress`:

```yaml
kind: Forge
spec:
  ingress:
    host: git.example.com
    certificate:
      issuer: pivot-ca
      issuerKind: ClusterIssuer
```

Merge it through a pull request. The `gitea` Application comes from git, not the registry, so Argo CD syncs it even while the charts fail.

## Taking the `init` Application out of `init/init.yaml`

pivot used to commit the `init` Application to `init/init.yaml`, next to the `init` ApplicationSet that also generates it. With two writers, the Application never stays Synced: `pivot check` warns `Application init: OutOfSync, Healthy` indefinitely, and Argo CD syncs it again every few seconds. Argo CD adds its tracking annotation when it applies the committed copy, and the ApplicationSet controller, which sets all the annotations of the Applications it generates, takes it off again.

To fix it, delete the `kind: Application` document named `init` from `init/init.yaml`, including its `---` separator, and merge it through a pull request. Leave the `init` ApplicationSet's `path: init` element alone: it's what keeps the Application. Deleting the document deletes nothing in the cluster, since prune is off and the ApplicationSet owns the live `init` Application. After the sync, `init` is Synced. The settings that [Syncing with server-side apply](#syncing-with-server-side-apply) adds in both places then live only in the ApplicationSet's template.

## Pulling the infra repo from `--remote`

pivot used to have Argo CD pull the infra repo in-cluster, from `https://gitea.<namespace>.svc/infra/infra`. The forge's webhook names the repo by its public URL, `https://<--remote>/infra/infra`, and Argo CD only refreshes Applications whose `repoURL` matches it, so no push refreshed anything: argocd-server logs `Received push event` and nothing else, and each merge waits up to three minutes for Argo CD's poll ([#230](https://github.com/hyperspike/pivot/issues/230)). pivot now uses the public URL. Charts are still pulled in-cluster.

The forge's Ingress needs a certificate from the pivot CA first; see [Giving the forge's Ingress a certificate](#giving-the-forges-ingress-a-certificate). Then move the repo in this order, so Argo CD can pull and verify each commit at every step. The examples use the `pivot` namespace and `--remote git.example.com`.

1. Give Argo CD the reader's credentials for the new URL. The `infra-repo` Secret isn't in git; copy it:

   ```bash
   kubectl -n argocd get secret infra-repo -o json |
     jq '.metadata = {name: "infra-repo-public", namespace: "argocd", labels: .metadata.labels} |
       .data.url = ("https://git.example.com/infra/infra" | @base64)' |
     kubectl apply -f -
   ```

2. Through a pull request, allow the new URL in the `pivot` AppProject in `init/init.yaml`, next to the old one: add it to `spec.sourceRepos`, and add a `- url: https://git.example.com/infra/infra` entry under `repos` in `spec.sourceIntegrity`. Merge it and wait for `init` to sync.
3. Through another pull request, replace `https://gitea.pivot.svc/infra/infra` with `https://git.example.com/infra/infra` in every `repoURL` in `init/init.yaml`: both ApplicationSets' templates, and the `init` Application if the file still has it (see [Taking the `init` Application out of `init/init.yaml`](#taking-the-init-application-out-of-initinityaml)). Merge it. Check that every Application moved:

   ```bash
   kubectl -n argocd get applications -o custom-columns='NAME:.metadata.name,REPO:.spec.source.repoURL,SOURCES:.spec.sources[*].repoURL'
   ```

4. Once they all have, you can take the old URL out of the AppProject through a third pull request, and delete the old `infra-repo` Secret.

## Adding AGENTS.md

`pivot run` commits `AGENTS.md`, the rules for changing the repo that coding agents read, and `CLAUDE.md` and `GEMINI.md`, which import it for Claude Code and Gemini CLI. A repo bootstrapped before that has none, and `pivot upgrade` doesn't add them. Copy the three files from a dry run's repo, made in an empty directory, into a branch of `infra`, and merge it through a pull request:

```bash
mkdir /tmp/pivot-dry && cd /tmp/pivot-dry
pivot run --dry-run
cp infra/AGENTS.md infra/CLAUDE.md infra/GEMINI.md ~/infra/
```

Argo CD doesn't sync them: it applies only the repo's directories.
