# Teardown

For a disposable cluster, such as `kind`, delete the cluster. To remove pivot from a cluster you're keeping, run `pivot uninstall` ([#231](https://github.com/hyperspike/pivot/issues/231)) from the directory that holds `infra/`, with your kubectl context set to the cluster:

```bash
pivot uninstall --dry-run   # print what it would delete, and stop
pivot uninstall             # print it, ask you to type the context's name, then delete
```

> `pivot uninstall` has been run end to end on a test cluster, with Forgejo, `--image-updater` and `--renovate`, but not with the other options. Try it on a test cluster first. Before you start, read [Disaster recovery](disaster-recovery.md) if you want to keep anything.

## Why the order matters

- **Argo CD manages itself and the forge.** It has to stop reconciling first, or it may recreate what's deleted.
- **The operators' finalizers need their controllers.** A `Forge` can't finish deleting without forge-operator, and its database can't without CloudNativePG (or postgres-operator, on repos bootstrapped before [#249](https://github.com/hyperspike/pivot/issues/249)). A namespace hangs in `Terminating` if a controller goes before the objects it finalizes.
- **Deleting a CRD deletes every object of that kind.** CRDs go last.

## What `pivot uninstall` does

It lists every object on the cluster and keeps the ones that are pivot's:

- objects that one of pivot's Argo CD Applications tracks (its `argocd.argoproj.io/tracking-id` annotation), including what Argo CD added after `pivot run`;
- objects `pivot run` applied or created itself, which no Application tracks yet. The API server records no field manager for an object that has nothing but a name, such as a bare Namespace or ServiceAccount, so `pivot run` gives one the annotation `pivot.hyperspike.io/managed-by: pivot`. A run from an older pivot didn't. If it failed before Argo CD took over, its bare namespaces, `openbao` among them, are left behind: delete them with `kubectl delete namespace`;
- the CRDs forge-operator and valkey-operator install when they start (`*.hyperspike.io`), and Zalando's (`*.acid.zalan.do`) on older repos.

Then it deletes them in stages, waiting until each stage's objects, and what they own, are gone before starting the next:

1. **Stop Argo CD.** Its controllers are scaled to zero, the application controller first, so self-heal can't scale the others back up, then its Applications, ApplicationSets and AppProjects are deleted with Argo CD's finalizers removed, so Argo CD deletes nothing of what they deployed. While the ApplicationSet controller runs, it could put a finalizer back on an Application it generated.
2. **The forge.** Its Actions runner, if there is one, then the `Forge`, then its users, orgs, repos and OAuth apps, then the forge's namespace, while forge-operator, valkey-operator and CloudNativePG still run. The `Forge` goes before what's in it: while it's there, forge-operator deletes each org and user from the forge first, and the forge refuses to delete an org that owns packages, as `infra` owns the charts.
3. **The operators' remaining custom resources**, such as the forge's Valkey, Argo CD's (`argocd-redis`), and the database.
4. **Each component**, in the reverse of the order `pivot run` installed them: Gatekeeper, with its policies and the constraints' CRDs, renovate-operator, external-dns and External Secrets Operator if they're there, forge-operator, CloudNativePG, Argo CD (with argocd-agent's principal and Image Updater, and Image Updater's CRD), valkey-operator, then OpenBao if it's there. Each one's webhook configurations go first and its namespace last.
5. **cert-manager's custom resources**, the pivot CA among them, then cert-manager.
6. **Anything else `pivot run` created**, then **the components' CRDs**.

If a stage doesn't finish in time, `pivot uninstall` stops, names the object and the finalizers it's waiting on, and deletes nothing after it. Fix that, and run it again; it picks up what's left.

### Flags

| Flag | |
|---|---|
| `--dry-run`, `-d` | Print what would be deleted, and stop. `-f json` prints it as JSON. |
| `--yes`, `-y` | Don't ask. Without it, `pivot uninstall` needs a terminal to ask on. |
| `--force` | Uninstall even when Argo CD manages Applications that aren't pivot's, or the cluster is a crucible hub. Without it, `pivot uninstall` lists them and stops. With it, their Applications are removed without deleting what they deployed, which stays in the cluster, unmanaged. |
| `--remove-repo` | Remove `infra/` too, once the cluster is clean. It's refused, before anything is deleted, if `infra/` has commits the forge doesn't. |
| `--namespace`, `-n` | The `--namespace` you gave `pivot run`, if you changed it. |

### What it leaves

- **`infra/`**, unless you give `--remove-repo`. Once the forge is gone, it's the only copy of the repo. `pivot uninstall` warns if it has commits the forge doesn't, or if there's no `infra/` at all.
- **PersistentVolumes whose reclaim policy is `Retain`.** Deleting a namespace deletes its PersistentVolumeClaims, but these volumes stay. `pivot uninstall` lists them; delete them with `kubectl delete pv` when you're sure you don't need the forge's data.
- **crucible, on a hub.** Its Clusters, NodePools and Networks are live clusters, and deleting one whose `deletionPolicy` is `Delete` deletes the cluster, so `pivot uninstall` never touches crucible-operator, its CRDs or anything of its kinds, whichever Application syncs them. Without `--force` it stops on a hub; with it, crucible-operator keeps running without the Argo CD and cert-manager it relies on. To remove crucible, decide what happens to each cluster first, then delete its objects and its `crucible` Application yourself.
- **The `workloads` namespace, on a hub.** The crucible Seeds for your workload clusters are in it. Their git tokens stop working when the forge goes, so move the clusters to another git server first: without one they keep running but get no more changes.
- **DNS records**, with `--external-dns`. external-dns never deletes the records it made, nor their `pivot-` TXT records, so delete them with your DNS provider. Revoke the `pivot-dns` credentials there too.
- **Nothing of OpenBao**, with `--secrets openbao`. Deleting the `openbao` namespace deletes its volume, so the pivot CA's key and every secret in OpenBao are gone for good. Take a [Raft snapshot](https://openbao.org/docs/commands/operator/raft/#snapshot) first if you need them. The Secrets External Secrets Operator synced into apps' namespaces stay.
- **ACME certificates.** They aren't revoked, and expire on their own within 90 days.
- **Your own apps' objects**, with `--force`. Instances of pivot's CRDs, such as your own `Certificate`s, are deleted with cert-manager, whichever app made them.

## By hand

These are the same steps, run with `kubectl`. Run them from the directory that holds `infra/`. Replace `pivot` with your `--namespace` if you changed it.

`infra/<component>/` holds only the component's namespace and values; Argo CD renders the chart. So `kubectl delete -k infra/<component>` deletes the namespace, and with it the namespaced objects, but not the chart's cluster-scoped objects: its ClusterRoles, ClusterRoleBindings, webhook configurations and CRDs. Step 4 finds those by Argo CD's tracking annotation. It needs [`jq`](https://jqlang.org/).

1. **Stop Argo CD reconciling.** Scale its controllers to zero first, and its application controller before the others, or its self-heal scales them back up. pivot's Applications have no deletion finalizer, so deleting them leaves their objects in place. If you added `resources-finalizer.argocd.argoproj.io` to any, remove it before deleting them.

   ```bash
   kubectl -n argocd scale statefulset argocd-application-controller --replicas=0
   kubectl -n argocd wait pod -l app.kubernetes.io/name=argocd-application-controller --for=delete --timeout=2m
   kubectl -n argocd scale statefulset,deployment --all --replicas=0
   kubectl -n argocd delete applicationsets --all
   kubectl -n argocd delete applications --all
   ```

2. **Delete the forge and its resources** while forge-operator, CloudNativePG and valkey-operator are still running, and wait for them to go. The `Forge` goes first: while it's there, the forge refuses to delete `infra`, which owns the charts' packages:

   ```bash
   kubectl -n pivot delete forges --all --wait
   kubectl delete repoes.hyperspike.io,orgs.hyperspike.io,users.hyperspike.io,oauthapps.hyperspike.io --all-namespaces --all --wait
   kubectl delete namespace pivot
   ```

3. **Delete the operators' remaining custom resources**, while the operators still run:

   ```bash
   kubectl delete valkeys,clusters.postgresql.cnpg.io --all-namespaces --all --wait
   ```

4. **Delete each component**: its cluster-scoped objects other than CRDs, then its namespace. cert-manager goes last, after the pivot CA:

   ```bash
   cluster_objects() { # the cluster-scoped objects Argo CD tracks for Application $1
     kubectl get clusterroles,clusterrolebindings,validatingwebhookconfigurations,mutatingwebhookconfigurations -o json |
       jq -r --arg app "$1" '.items[]
         | select((.metadata.annotations["argocd.argoproj.io/tracking-id"] // "") | startswith($app + ":"))
         | "\(.kind)/\(.metadata.name)"'
   }
   for app in forge-operator valkey-operator cloudnative-pg argocd; do
     cluster_objects "$app" | xargs -r kubectl delete
   done
   kubectl delete namespace forge-operator valkey-operator cnpg-system argocd --ignore-not-found

   kubectl delete -f infra/cert-manager/pivot-ca.yaml --ignore-not-found
   cluster_objects cert-manager | xargs -r kubectl delete
   kubectl delete namespace cert-manager --ignore-not-found
   ```

   On a repo bootstrapped before [#249](https://github.com/hyperspike/pivot/issues/249), delete `postgresql`s (`*.acid.zalan.do`) in step 3, and `postgres-operator` (its tracked objects and its namespace) in place of `cloudnative-pg` here.

5. **Delete the CRDs**, last: the ones Argo CD tracks, and the ones forge-operator and valkey-operator installed at startup, which it doesn't:

   ```bash
   kubectl get crd -o json | jq -r '.items[]
     | select((.metadata.annotations["argocd.argoproj.io/tracking-id"] // "")
         | test("^(forge-operator|valkey-operator|cloudnative-pg|argocd|cert-manager):"))
     | .metadata.name' | xargs -r kubectl delete crd
   kubectl get crd -o name | grep -E '\.(hyperspike\.io|acid\.zalan\.do)$' | xargs -r kubectl delete
   ```

6. **Remove the local repo**, once you're sure you don't need it as a copy:

   ```bash
   rm -rf infra
   ```

If a namespace is stuck in `Terminating`, list what's left in it with `kubectl api-resources --verbs=list --namespaced -o name | xargs -n1 kubectl get -n <namespace> --ignore-not-found --show-kind`. Usually an object is waiting on a finalizer whose controller is already gone. Reinstall that controller, or remove the finalizer by hand as a last resort.
