# pivot docs

| Document | What it covers | Issues |
|---|---|---|
| [Prerequisites](prerequisites.md) | What the cluster and your workstation need, and what `--dry-run` does | [#225](https://github.com/hyperspike/pivot/issues/225), [#234](https://github.com/hyperspike/pivot/issues/234) |
| [Workflow](workflow.md) | What `pivot run` does, step by step | [#209](https://github.com/hyperspike/pivot/issues/209), [#243](https://github.com/hyperspike/pivot/issues/243) |
| [Security model](security-model.md) | Who can change the cluster, and how Argo CD decides what to sync | [#227](https://github.com/hyperspike/pivot/issues/227), [#243](https://github.com/hyperspike/pivot/issues/243), [#240](https://github.com/hyperspike/pivot/issues/240), [#241](https://github.com/hyperspike/pivot/issues/241) |
| [DNS and TLS](dns-and-tls.md) | What has to resolve and from where, publicly trusted certificates with ACME, and external-dns | [#236](https://github.com/hyperspike/pivot/issues/236), [#225](https://github.com/hyperspike/pivot/issues/225) |
| [Secrets with OpenBao](secrets.md) | `--secrets openbao`: OpenBao as the pivot CA, and apps' secrets through External Secrets Operator | [#228](https://github.com/hyperspike/pivot/issues/228) |
| [Guardrails](guardrails.md) | `--gatekeeper`: OPA Gatekeeper with baseline Pod policies; `--notify`: Argo CD Notifications for failed syncs and degraded apps | [#240](https://github.com/hyperspike/pivot/issues/240) |
| [Actions](actions.md) | `--actions`: Actions runners for the `infra` org, in user namespaces, and what nodes need to pull the images they push | [#239](https://github.com/hyperspike/pivot/issues/239) |
| [Image Updater](image-updater.md) | `--image-updater`: Argo CD Image Updater, committing new image tags from the forge's registry as a bot with a narrow push rule and a signing key of its own | [#241](https://github.com/hyperspike/pivot/issues/241) |
| [Renovate](renovate.md) | `--renovate`: renovate-operator, running Renovate in the cluster as a bot that opens pull requests for apps' dependencies and can't push to `main`, with a UI behind the forge's sign-in, and a reminder of new pivot releases | [#229](https://github.com/hyperspike/pivot/issues/229) |
| [Day 2](day-2.md) | Making changes, the sync policy, adding apps, and secrets | [#233](https://github.com/hyperspike/pivot/issues/233), [#228](https://github.com/hyperspike/pivot/issues/228) |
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
| [`multi-cluster.drawio`](multi-cluster.drawio) | [Workflow](workflow.md#multi-cluster-209) |
| [`trust-boundaries.drawio`](trust-boundaries.drawio) | [Security model](security-model.md) |
| [`changes.drawio`](changes.drawio) | [Day 2](day-2.md) |
| [`roadmap.drawio`](roadmap.drawio) | [Roadmap](roadmap.md) |

The logos in the diagrams are credited in [Logo credits](workflow.md#logo-credits).

## End-to-end test

`make e2e` builds pivot and runs [`hack/e2e/e2e.sh`](../hack/e2e/e2e.sh) against a new kind cluster. It needs Docker, [kind](https://kind.sigs.k8s.io/), `kubectl`, `curl` and `jq`, and internet access. A run takes about 15 minutes. It:

1. creates the kind cluster `pivot-e2e`, installs ingress-nginx, and rewrites `git.pivot.test` and `argocd.pivot.test` to the ingress controller in CoreDNS, so they resolve from inside the cluster;
2. runs `pivot check --pre`, then `pivot run`;
3. waits for every `pivot check` check to pass;
4. checks SSO: `https://argocd.pivot.test/auth/login` must redirect to the forge's `/login/oauth/authorize`. argocd-server only gets there if it can discover the forge's OIDC provider;
5. checks the GitOps loop: through the forge's API, it adds a ConfigMap to `gitea/gitea.yaml` on a branch, opens a pull request and, once Argo CD's repo server has imported every key in `argocd-gpg-keys-cm`, merges it. The kubelet refreshes the ConfigMap's volume only every minute or two, so a merge before that is checked against a keyring without the forge's key. Argo CD must sync the merge commit, and create the ConfigMap, within 90 seconds, and argocd-server must log that the forge's webhook asked it to refresh the `gitea` Application. Argo CD only syncs a merge the forge signed, so this also shows the forge's signing key works.

If anything fails, it prints pods, events, logs and the Applications' conditions, and saves more in `$ARTIFACTS`. Then it deletes the cluster.

| Variable | Default | |
|---|---|---|
| `FORGE` | `forgejo` | `gitea` tests `--forge gitea` |
| `KEEP` | `0` | `1` keeps the cluster; the script prints its `KUBECONFIG` |
| `CLUSTER` | `pivot-e2e` | the kind cluster's name |
| `KIND_IMAGE` | kind's default | the node image, for another Kubernetes version |
| `GATEKEEPER` | `0` | `1` runs `pivot run --gatekeeper`, and checks Gatekeeper generated its policies, a privileged Pod gets a warning, and the audit ran |
| `IMAGE_UPDATER` | `0` | `1` runs `pivot run --image-updater`, and checks the forge refuses the bot's pushes to `main` except of apps' write-back files, and that Argo CD syncs a commit signed with the bot's key. Needs git and gpg. |
| `RENOVATE` | `0` | `1` runs `pivot run --renovate`, and checks the UI's sign-in, that Renovate opens its Dependency Dashboard and a pull request for an old image, that ticking a box in the dashboard starts a run, and that the bot can't push to `main` |
| `UNINSTALL` | `0` | `1` runs `pivot uninstall` last, and checks it finishes and leaves none of pivot's namespaces, CRDs or other objects |
| `HEALTH_TIMEOUT` | `1500` | seconds to wait for `pivot check` to pass |
| `SYNC_TIMEOUT` | `90` | seconds to wait for Argo CD to sync the merge |
| `KEYRING_TIMEOUT` | `300` | seconds to wait for the repo server to import the trusted keys before merging |
| `ARTIFACTS` | a temporary directory | where diagnostics go |

CI runs it on every pull request that changes code, once for each forge, with `UNINSTALL=1` (`.github/workflows/e2e.yaml`). A failed job uploads the diagnostics as an artifact.

## Local development cluster

`make minikube` starts the same development cluster as forge-operator's: a 3-node minikube cluster, profile `north`, on kvm2 with Cilium and cri-o on Linux (minikube's Cilium CNI on macOS), serving the Gateway API: its standard CRDs (`GATEWAY_API_VERSION`, v1.6.3) and Cilium's `cilium` GatewayClass, which `pivot run`'s Gateway is of. It has minikube's registry addon (and on macOS, whose Cilium has no Gateway API, the ingress-nginx addon, for `pivot run --expose ingress`), and a DaemonSet that lets rootless pods write to PVCs on the workers ([`hack/minikube.sh`](../hack/minikube.sh)). It installs nothing that `pivot run` installs. `K8S_VERSION` and `CILIUM_VERSION` pick the versions.

pivot needs `--remote` and `--argocd-host` to resolve from inside the cluster ([Prerequisites](prerequisites.md#the-cluster)), so it also rewrites them in CoreDNS to the Gateway's Service, `cilium-gateway-pivot` in the forge's namespace (`NAMESPACE=`, default `pivot`), much as the e2e test does for its ingress controller. The names resolve once `pivot run` has made the Gateway: `git.local.net`, `argocd.local.net` and `renovate.local.net`, pivot's defaults, or `REMOTE=`, `ARGOCD_HOST=` and `RENOVATE_HOST=` (empty skips one). `make minikube-registry` lets the nodes pull from the forge's registry once `pivot run` is done ([Actions](actions.md#the-nodes)), `make tunnel` exposes the Gateway on your workstation, `make registry-proxy` puts the in-cluster registry on `localhost:5000`, and `make minikube-destroy` deletes the cluster.

## Demoing pivot

`pivot run --progress` shows each step as it runs, one line each, with how long it took; the log goes to `pivot-run.log`. Most of a first run on a new cluster is pulling images: on `north`, Forgejo's image alone took about two minutes from codeberg.org, and the whole run 4m17s. With the images on the nodes, the same run took 1m3s, and every Application was Synced and Healthy about a minute and a half later.

So warm the nodes up before you record: run pivot once, uninstall it, and run it again. `pivot uninstall` leaves the images on the nodes.

```bash
make minikube
pivot run && pivot uninstall --yes && rm -rf infra pivot-run.log
pivot run --progress    # this is the one to record
pivot check             # once Argo CD has synced
```
