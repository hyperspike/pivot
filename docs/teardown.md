# Teardown

There's no `pivot uninstall` yet ([#231](https://github.com/hyperspike/pivot/issues/231)). For a disposable cluster, such as `kind`, delete the cluster. To remove pivot from a cluster you're keeping, the order matters:

- **Argo CD manages itself and Gitea.** Stop it reconciling first, or it may recreate what you delete.
- **The operators' finalizers need their controllers.** A `Forge` can't finish deleting without forge-operator, and its database can't without CloudNativePG (or postgres-operator, on repos bootstrapped before [#249](https://github.com/hyperspike/pivot/issues/249)). Namespace deletion hangs if a controller is removed before the objects it finalizes.
- **Deleting a CRD deletes every object of that kind.** Delete CRDs last.

> This order hasn't been tested end to end yet. Run it against a test cluster first, and check each step finishes before starting the next. Before you start, read [Disaster recovery](disaster-recovery.md) if you want to keep anything.

Run these from the directory that holds `infra/`, with your kubectl context set to the cluster. Replace `pivot` with your `--namespace` if you changed it.

1. **Stop Argo CD reconciling.** pivot's Applications have no deletion finalizer, so deleting them leaves their objects in place:

   ```bash
   kubectl -n argocd delete applicationset init
   kubectl -n argocd delete applications --all
   ```

2. **Delete Gitea and its resources** while forge-operator, CloudNativePG and valkey-operator are still running, and wait for them to go:

   ```bash
   kubectl -n pivot delete repoes,orgs,users --all --wait
   kubectl -n argocd delete oauthapps --all --wait
   kubectl -n pivot delete forges --all --wait
   kubectl delete namespace pivot
   ```

   Deleting the namespace deletes its PersistentVolumeClaims. Volumes whose StorageClass uses the `Retain` reclaim policy stay. Check `kubectl get pv` afterwards.

3. **Delete Argo CD:**

   ```bash
   kubectl delete -k infra/argocd --ignore-not-found
   ```

4. **Delete the operators**, then the CRDs they installed at startup, which aren't in their manifests:

   ```bash
   for c in forge-operator valkey-operator cloudnative-pg; do
     kubectl delete -k infra/$c --ignore-not-found
   done
   kubectl get crd -o name | grep -E '\.hyperspike\.io$' | xargs -r kubectl delete
   ```

   On a repo bootstrapped before [#249](https://github.com/hyperspike/pivot/issues/249), delete `postgres-operator` in place of `cloudnative-pg`, then its namespace and its runtime CRDs:

   ```bash
   kubectl delete -k infra/postgres-operator --ignore-not-found
   kubectl delete namespace postgres-operator --ignore-not-found
   kubectl get crd -o name | grep -E '\.acid\.zalan\.do$' | xargs -r kubectl delete
   ```

5. **Delete the pivot CA, then cert-manager:**

   ```bash
   kubectl delete -f infra/cert-manager/pivot-ca.yaml --ignore-not-found
   kubectl delete -k infra/cert-manager --ignore-not-found
   ```

6. **Remove the local repo**, once you're sure you don't need it as a copy:

   ```bash
   rm -rf infra
   ```

If a namespace is stuck in `Terminating`, list what's left in it with `kubectl api-resources --verbs=list --namespaced -o name | xargs -n1 kubectl get -n <namespace> --ignore-not-found --show-kind`. Usually an object is waiting on a finalizer whose controller is already gone. Reinstall that controller, or remove the finalizer by hand as a last resort.
