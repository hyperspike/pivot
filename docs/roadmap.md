# Roadmap

The open issues, grouped. The order of the next phase is set in [#209](https://github.com/hyperspike/pivot/issues/209). The rest isn't scheduled yet.

![pivot roadmap](roadmap.png)

> Source: [`roadmap.drawio`](roadmap.drawio). See [Diagrams](README.md#diagrams) to re-export it. When an issue closes, update the diagram and this page together.

## Next phase ([#209](https://github.com/hyperspike/pivot/issues/209))

The order is security → bootstrap (managed clusters first) → multi-cluster.

1. **Security model.** Done: the pivot CA, a read-only Argo CD user, the `pivot` namespace and AppProject, and `--password-file` ([#210](https://github.com/hyperspike/pivot/pull/210)); Argo CD SSO through Gitea ([#213](https://github.com/hyperspike/pivot/issues/213)); signed commits that Argo CD verifies ([#243](https://github.com/hyperspike/pivot/issues/243)). See [Security model](security-model.md).
2. **Remove single-cluster assumptions.** Make the org and repo names configurable, and add per-provider overlays for the StorageClass and for how Gitea is exposed.
3. **Bootstrap**, in a separate repo. Provision the hub on EKS, GKE, AKS, LKE or DOKS, run `pivot run` on it once, then import the hub's cluster definition into `infra`. See [Planned: provisioning the hub](workflow.md#planned-provisioning-the-hub-209).
4. **Multi-cluster** with argocd-agent: pull-based hub and spokes, with mTLS certificates from the pivot CA. See [Planned: multi-cluster](workflow.md#planned-multi-cluster-209).
5. **kine** as the datastore for self-managed workload clusters. Where that datastore lives is still open.

## Documentation

These issues ask for documentation. Each now has a page, and the issue stays open for its remaining tasks, such as a decision or a command.

| Issue | Page | Still open |
|---|---|---|
| [#225](https://github.com/hyperspike/pivot/issues/225) Real prerequisites | [Prerequisites](prerequisites.md) | A summary in the README; a minimum Kubernetes version |
| [#226](https://github.com/hyperspike/pivot/issues/226) What `--dry-run` does | [Prerequisites](prerequisites.md#what---dry-run-does) | A clearer help string |
| [#227](https://github.com/hyperspike/pivot/issues/227) Push access is cluster-admin | [Security model](security-model.md#who-can-change-the-cluster) | — |
| [#223](https://github.com/hyperspike/pivot/issues/223) Sync policy | [Day 2](day-2.md#sync-policy) | Whether to turn on self-heal or prune |
| [#230](https://github.com/hyperspike/pivot/issues/230) Poll delay | [Day 2](day-2.md#when-changes-are-applied) | A Gitea webhook to Argo CD |
| [#233](https://github.com/hyperspike/pivot/issues/233) Adding apps | [Day 2](day-2.md#adding-an-app) | `pivot app add`; a separate AppProject for workloads |
| [#228](https://github.com/hyperspike/pivot/issues/228) Secrets | [Day 2](day-2.md#secrets) | An optional secrets component |
| [#229](https://github.com/hyperspike/pivot/issues/229) Upgrading components | [Upgrading](upgrading.md#upgrading-a-component) | Renovate, or `pivot upgrade` (#235) |
| [#222](https://github.com/hyperspike/pivot/issues/222) Disaster recovery | [Disaster recovery](disaster-recovery.md) | `pivot run --recover`; database backups |
| [#231](https://github.com/hyperspike/pivot/issues/231) Teardown | [Teardown](teardown.md) | `pivot uninstall`; testing the order end to end |

## pivot commands

- [#234](https://github.com/hyperspike/pivot/issues/234) `pivot check`: a preflight (`--pre`) and a post-bootstrap health check
- [#235](https://github.com/hyperspike/pivot/issues/235) `pivot upgrade`: refresh the vendored manifests in `infra/` and commit, without touching the cluster
- [#231](https://github.com/hyperspike/pivot/issues/231) `pivot uninstall`
- [#222](https://github.com/hyperspike/pivot/issues/222) `pivot run --recover` from an existing `infra` repo
- [#233](https://github.com/hyperspike/pivot/issues/233) `pivot app add`
- [#4](https://github.com/hyperspike/pivot/issues/4) Faster create, with concurrency and context

## Optional components

- [#228](https://github.com/hyperspike/pivot/issues/228) Secrets management: sealed-secrets, SOPS or External Secrets Operator
- [#236](https://github.com/hyperspike/pivot/issues/236) Public TLS (ACME) and external-dns for Gitea and Argo CD
- [#237](https://github.com/hyperspike/pivot/issues/237) Push-mirror `infra` outside the cluster
- [#240](https://github.com/hyperspike/pivot/issues/240) OPA Gatekeeper policies and Argo CD notifications
- [#239](https://github.com/hyperspike/pivot/issues/239) A Gitea Actions runner and a sample app
- [#241](https://github.com/hyperspike/pivot/issues/241) argocd-image-updater, pulling from the Gitea registry
- [#230](https://github.com/hyperspike/pivot/issues/230) A Gitea → Argo CD webhook
- [#238](https://github.com/hyperspike/pivot/issues/238) An air-gapped bundle (scope undecided)
- [#164](https://github.com/hyperspike/pivot/issues/164) Install components with Helm

## CI

- [#165](https://github.com/hyperspike/pivot/issues/165) Build and scan containers in pull requests
