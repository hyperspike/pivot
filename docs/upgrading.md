# Upgrading an existing `infra` repo

`pivot run` is a one-shot, so a newer pivot only changes what a fresh bootstrap generates. An `infra` repo bootstrapped by an older pivot is changed through git, like everything else after bootstrap.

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
