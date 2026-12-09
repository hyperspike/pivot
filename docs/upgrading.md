# Upgrading an existing `infra` repo

`pivot run` is a one-shot, so a newer pivot only changes what a fresh bootstrap generates. An `infra` repo bootstrapped by an older pivot is changed through git, like everything else after bootstrap.

- [Upgrading a component](#upgrading-a-component): a newer Argo CD, cert-manager or operator ([#229](https://github.com/hyperspike/pivot/issues/229))
- [From gitea-operator to forge-operator](#from-gitea-operator-to-forge-operator) ([#214](https://github.com/hyperspike/pivot/issues/214))
- [Adding ArgoCD SSO through Gitea](#adding-argocd-sso-through-gitea) ([#213](https://github.com/hyperspike/pivot/issues/213))
- [From Zalando postgres-operator to CloudNativePG](#from-zalando-postgres-operator-to-cloudnativepg) ([#249](https://github.com/hyperspike/pivot/issues/249))
- [Syncing with server-side apply](#syncing-with-server-side-apply), needed before upgrading Argo CD or CloudNativePG through git

A `pivot upgrade` command that refreshes the vendored manifests and applies migrations like these for you is proposed in [#235](https://github.com/hyperspike/pivot/issues/235). Renovate pull requests are another option discussed in #229.

## Upgrading a component

Each component's release manifest is vendored into its own directory of `infra`, at the version pivot pinned ([#224](https://github.com/hyperspike/pivot/issues/224)). `infra/README.md` records which. To upgrade one, replace that file on a branch and merge it through a pull request. Argo CD then applies it like any other change.

Read the component's release notes first, and upgrade one component per pull request, so a failed sync points at one change.

On a repo bootstrapped before server-side apply was turned on, do [Syncing with server-side apply](#syncing-with-server-side-apply) first, or upgrades of Argo CD and CloudNativePG fail to sync.

```bash
cd infra
git switch main && git pull --ff-only local main
git switch -c upgrade-cert-manager
```

Then fetch the new manifest. Each line uses the same URL that `pivot run` does:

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

Update the version in `infra/README.md`, then commit, push the branch and merge it:

```bash
git commit -am "Upgrade cert-manager to $tag"
pivot proxy &
git push local upgrade-cert-manager
# open a pull request at https://localhost:3000/infra/infra and merge it
```

Things to watch:

- **Argo CD and forge-operator manage themselves and Gitea.** If an Argo CD upgrade breaks its sync, it can't fix itself through git. Fix it with `kubectl apply --server-side -k infra/argocd` from the merged `main`. Argo CD has to keep supporting the AppProject's `sourceIntegrity` policy, or it stops syncing anything.
- **forge-operator installs its CRDs when it starts**, not from its manifest. After an upgrade, wait for the new operator to be running before you merge changes that use new fields of `Forge`, `Repo` and the others.
- **New namespaces or cluster-scoped kinds.** If a release adds a cluster-scoped kind (a new CRD, or a new kind of webhook configuration) that the `pivot` AppProject doesn't allow, the sync fails with a permission error. Add the kind to `clusterResourceWhitelist` in `init/init.yaml` first. See [Adding an app](day-2.md#adding-an-app).
- **No prune.** Objects that a new release no longer ships aren't deleted ([#223](https://github.com/hyperspike/pivot/issues/223)). Find them in the Argo CD UI, where they're marked for pruning, and delete them if the release notes say to.

## From gitea-operator to forge-operator

gitea-operator was renamed to [forge-operator](https://github.com/hyperspike/forge-operator) in v0.5.0. pivot now installs it from `forge-operator/`, which the `init` ApplicationSet turns into a `forge-operator` Application in the `forge-operator` namespace. Older repos have `gitea-operator/`, deployed to the `gitea-operator` namespace.

The two operators must not run at the same time: they take their leader-election lease in their own namespaces, so both would reconcile the same Gitea resources. The steps below stop the old one before the new one starts.

1. **Stop the old operator.** ArgoCD's automated sync doesn't undo this, since pivot doesn't turn on self-heal.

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

New bootstraps sign people in to ArgoCD through Gitea (see the [workflow](workflow.md)). It needs forge-operator with the `OAuthApp` resource, so finish the migration above first. To add it to an older repo, generate the files with a dry run in an empty directory, using the same `--namespace` and `--remote` as the original bootstrap:

```bash
mkdir /tmp/pivot-sso && cd /tmp/pivot-sso
pivot run --dry-run --namespace pivot --remote git.example.com --argocd-host argocd.example.com
cp infra/argocd/oauthapps.yaml infra/argocd/oidc.yaml infra/argocd/rbac.yaml <your infra>/argocd/
```

In your repo, add `oauthapps.yaml` to `resources` and `oidc.yaml` and `rbac.yaml` to `patches` in `argocd/kustomization.yaml`. A dry run issues no CA, so add the pivot CA to `oidc.config` in `argocd/oidc.yaml` yourself, as `rootCA`:

```bash
kubectl -n cert-manager get secret pivot-ca -o jsonpath='{.data.ca\.crt}' | base64 -d
```

Then commit and push.

## From Zalando postgres-operator to CloudNativePG

New bootstraps run Gitea's database on [CloudNativePG](https://cloudnative-pg.io/) ([#249](https://github.com/hyperspike/pivot/issues/249)). An `infra` repo bootstrapped before that keeps working unchanged: its `Forge` has no `spec.postgres.provider`, which forge-operator reads as `zalando`, and its `postgres-operator/` directory still installs Zalando's operator. Nothing has to move.

Moving an existing Forge to CloudNativePG means moving its data, and forge-operator doesn't do that. Changing `provider` to `cnpg` on a live Forge would point Gitea at a new, empty database. A migration would have to:

1. Install CloudNativePG alongside postgres-operator: add a `cloudnative-pg/` directory as a new bootstrap generates it, list it in the `init` ApplicationSet, and allow `cnpg-system` and its cluster-scoped kinds in the `pivot` AppProject (see [Adding an app](day-2.md#adding-an-app)).
2. Stop Gitea, so nothing writes to the database.
3. Create a CloudNativePG `Cluster` that imports the Gitea database from the Zalando one ([`bootstrap.initdb.import`](https://cloudnative-pg.io/documentation/current/database_import/)), named as forge-operator expects: `<forge>-db`, with database and owner `<forge>`.
4. Set `spec.postgres.provider: cnpg` on the `Forge` in `gitea/gitea.yaml`, and start Gitea again.
5. Once Gitea works, remove the Zalando `postgresql` and then postgres-operator (see [Teardown](teardown.md) for the order).

**This path hasn't been tried yet.** Back up first: `gitea dump`, or a `pg_dump` of the Zalando database. Until it's documented and tested, staying on Zalando is the safe choice for an existing install.

## Syncing with server-side apply

New bootstraps sync every Application with `ServerSideApply=true`. Without it, Argo CD applies client-side, which stores a copy of each object in its `kubectl.kubernetes.io/last-applied-configuration` annotation. Annotations are capped at 256 KiB, and some CRDs are bigger than that: Argo CD's own `applicationsets.argoproj.io`, and CloudNativePG's `poolers` and `clusters`. A sync that changes them fails with `metadata.annotations: Too long`. `pivot run` applies everything server-side, so a bootstrap never hits this. The first upgrade through git does.

On an older repo, add the option on a branch, in both places in `init/init.yaml`: the `init` Application's `spec.syncPolicy`, and the `init` ApplicationSet's `spec.template.spec.syncPolicy`:

```yaml
syncPolicy:
  automated: {}
  syncOptions:
    - ServerSideApply=true
```

Merge it through a pull request. The `init` Application syncs `init/` itself, so it picks the change up and regenerates the other Applications with it. Check that each one has it:

```bash
kubectl -n argocd get applications -o custom-columns=NAME:.metadata.name,OPTIONS:.spec.syncPolicy.syncOptions
```

Argo CD applies server-side with `--force-conflicts`, so it takes over the fields that `pivot run` set, under its own field manager. Objects keep any `last-applied-configuration` annotation from earlier client-side syncs. It's harmless and is left in place.

