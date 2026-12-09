# pivot docs

| Document | What it covers | Issues |
|---|---|---|
| [Prerequisites](prerequisites.md) | What the cluster and your workstation need, and what `--dry-run` does | [#225](https://github.com/hyperspike/pivot/issues/225), [#226](https://github.com/hyperspike/pivot/issues/226), [#234](https://github.com/hyperspike/pivot/issues/234) |
| [Workflow](workflow.md) | What `pivot run` does, step by step | [#209](https://github.com/hyperspike/pivot/issues/209), [#243](https://github.com/hyperspike/pivot/issues/243) |
| [Security model](security-model.md) | Who can change the cluster, and how Argo CD decides what to sync | [#227](https://github.com/hyperspike/pivot/issues/227), [#243](https://github.com/hyperspike/pivot/issues/243), [#240](https://github.com/hyperspike/pivot/issues/240) |
| [Day 2](day-2.md) | Making changes, the sync policy, adding apps, and secrets | [#223](https://github.com/hyperspike/pivot/issues/223), [#230](https://github.com/hyperspike/pivot/issues/230), [#233](https://github.com/hyperspike/pivot/issues/233), [#228](https://github.com/hyperspike/pivot/issues/228) |
| [Upgrading](upgrading.md) | Upgrading components, and migrating older `infra` repos | [#229](https://github.com/hyperspike/pivot/issues/229), [#235](https://github.com/hyperspike/pivot/issues/235) |
| [Disaster recovery](disaster-recovery.md) | What's lost with the cluster, and how to rebuild | [#222](https://github.com/hyperspike/pivot/issues/222), [#237](https://github.com/hyperspike/pivot/issues/237) |
| [Teardown](teardown.md) | Removing pivot from a cluster | [#231](https://github.com/hyperspike/pivot/issues/231) |
| [Roadmap](roadmap.md) | Open issues, grouped | [#209](https://github.com/hyperspike/pivot/issues/209) and the rest |

## Diagrams

Each diagram has a `.drawio` source next to its PNG. Edit it in [draw.io](https://www.drawio.com/), then re-export the PNG and commit both files:

```bash
drawio -x -f png -s 2 -b 20 -o docs/<name>.png docs/<name>.drawio
```

On macOS the CLI is `/Applications/draw.io.app/Contents/MacOS/draw.io`.

| Diagram | Used in |
|---|---|
| [`workflow.drawio`](workflow.drawio) | [Workflow](workflow.md) |
| [`multi-cluster.drawio`](multi-cluster.drawio) | [Workflow](workflow.md#planned-multi-cluster-209) |
| [`trust-boundaries.drawio`](trust-boundaries.drawio) | [Security model](security-model.md) |
| [`changes.drawio`](changes.drawio) | [Day 2](day-2.md) |
| [`roadmap.drawio`](roadmap.drawio) | [Roadmap](roadmap.md) |

The logos in the diagrams are credited in [Logo credits](workflow.md#logo-credits).
