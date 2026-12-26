# Prerequisites

`pivot run` needs more than a cluster and `kubectl`. If something below is missing, the run usually fails partway, or finishes but leaves Applications that never sync. Run `pivot check --pre` first ([#234](https://github.com/hyperspike/pivot/issues/234)): it tests most of this before anything changes, as described in [Checking first](#checking-first). This page is the list for [#225](https://github.com/hyperspike/pivot/issues/225).

## The cluster

- **cluster-admin rights** for the context pivot uses (`--context`, or the current one). pivot installs CRDs, ClusterIssuers, ClusterRoles and webhook configurations, and creates namespaces.
- **A default StorageClass.** The forge and its Postgres database use PersistentVolumeClaims and don't name a class.
- **A Gateway API implementation**, by default. pivot doesn't install one. It makes a Gateway, `pivot`, of `--gateway-class` (default `cilium`), with an HTTPS listener for `--remote` (default `git.local.net`), `--argocd-host` (default `argocd.local.net`) and, with `--renovate`, `--renovate-host`, each serving a certificate from the pivot CA, which SSO needs. The cluster needs the Gateway API's standard CRDs, v1.4 or later, since the Gateway checks the forge's and argocd-server's own certificates with BackendTLSPolicies. For Cilium, install the CRDs before Cilium and set `gatewayAPI.enabled=true`, as [`hack/minikube.sh`](../hack/minikube.sh) does. With `--acme-email`, the hosts get publicly trusted certificates instead; see [DNS and TLS](dns-and-tls.md).
- **Or an ingress controller**, with `--expose ingress`. The `Forge` and Argo CD then get Ingresses for the same hosts, on the `nginx` IngressClass, with ingress-nginx's `backend-protocol` annotation; see [Gateway or Ingress](dns-and-tls.md#gateway-or-ingress).
- **DNS that resolves from inside the cluster.** argocd-server checks SSO tokens against the forge's public address, `https://<--remote>/`, and argocd-repo-server pulls the infra repo from `https://<--remote>/infra/infra`, so that name must resolve and be reachable from pods. An `/etc/hosts` entry on your workstation isn't enough. See [DNS and TLS](dns-and-tls.md#what-has-to-resolve-and-from-where); `--external-dns` publishes both names with your DNS provider.
- **Outbound internet access** while `pivot run` runs and while the components start:
  - the registries the components' Helm charts come from: `ghcr.io` (Argo CD, CloudNativePG, valkey-operator, forge-operator) and `quay.io` (cert-manager)
  - the container registries the component images come from

  Once pivot has pushed the charts to the forge's package registry, Argo CD pulls them from there, not from the internet.

  Air-gapped installs aren't supported. See [#238](https://github.com/hyperspike/pivot/issues/238).
- **A Kubernetes version that every pinned component supports.** pivot stops if a chart's `kubeVersion` excludes the cluster's, but doesn't test or enforce a minimum of its own yet. Check the release notes of the versions in [Component versions](../README.md#component-versions).

## Your workstation

- `pivot`. It uses its own git and Kubernetes clients, so `pivot run` doesn't need `git` or `kubectl`.
- `git` and `kubectl`, for the day-2 workflow and for troubleshooting.
- No `infra/` directory in the working directory. `pivot run` won't start if one exists ([#220](https://github.com/hyperspike/pivot/issues/220)). See [Re-running pivot](../TUTORIAL.md#re-running-pivot).

## Checking first

`pivot check --pre` reads the cluster and changes nothing. It takes the same `--context`, `--namespace`, `--remote`, `--argocd-host`, `--forge`, `--expose`, `--gateway-class`, `--crucible`, `--external-dns`, `--gatekeeper`, `--image-updater`, `--renovate` and `--renovate-host` as `pivot run`, and the same `PIVOT_*` environment variables. It exits 1 if any check fails.

On a hub (`--crucible`), workload clusters connect to argocd-agent's principal on port 443 of a `LoadBalancer` Service, so the cluster needs a load balancer implementation, and the name in `--agent-host` a DNS record for it.

They pull their git repos from `--workload-git-host`, which the same Gateway, or ingress controller, serves as `--remote`, so it needs a DNS record that resolves from the workload clusters and from inside the hub. `--workload-allow-from` limits who can connect, and needs `--expose ingress`: the Gateway API has no way to limit a route to some addresses. It's an ingress-nginx annotation, so another controller ignores it, and the controller has to see the clients' own addresses: with a cloud load balancer that usually means `externalTrafficPolicy: Local` or the PROXY protocol.

| Check | Fails or warns when |
|---|---|
| Kubernetes | the API server can't be reached |
| cluster-admin | a SelfSubjectAccessReview for every verb on every resource is denied |
| default StorageClass | there's none (fail), or more than one (warn) |
| Gateway API | the Gateway, HTTPRoute, ReferenceGrant or BackendTLSPolicy CRD isn't installed |
| GatewayClass `--gateway-class` | it isn't there, or its controller hasn't accepted it |
| IngressClass, with `--expose ingress` | there's none, so no ingress controller is installed |
| namespaces `pivot` and `argocd` | either exists already (warn): `pivot run` doesn't reconcile an earlier run |
| `infra/` | it exists, so `pivot run` won't start |
| `--remote`, `--argocd-host`, and `--renovate-host` with `--renovate` | the name doesn't resolve from your workstation (warn) |
| each chart | it can't be pulled from its registry, fails its digest or signature check, or doesn't render for the cluster's Kubernetes version. It checks the releases `pivot run` would install, so it reads the same `PIVOT_*_VERSION` variables, and renders Argo CD with values shaped like the ones `pivot run` generates |

Two checks can only warn. pivot resolves `--remote` and `--argocd-host` from your workstation, but Argo CD needs them to resolve from inside the cluster, and checking that would mean running a pod there. Egress to the container registries the images come from isn't checked at all.

```text
$ pivot check --pre
ok   Kubernetes                      API server v1.38.0
ok   cluster-admin                   allowed
ok   default StorageClass            standard
ok   Gateway API                     Gateway, HTTPRoute, ReferenceGrant and BackendTLSPolicy
FAIL GatewayClass cilium             not there: install a Gateway API implementation (Cilium's with gatewayAPI.enabled), or pass --gateway-class
...
ok   chart argo-cd                   10.20.6 pulled, checked and renders for v1.38.0
```

`-f json` prints the checks as JSON. After a bootstrap, `pivot check` without `--pre` checks that what pivot set up is healthy; see [Checking a bootstrap](day-2.md#checking-a-bootstrap).

## What `--dry-run` does

`--dry-run` generates the `infra` repo without touching the cluster ([#226](https://github.com/hyperspike/pivot/issues/226)). It's useful for previewing what pivot would commit, or for generating files to copy into an older repo (see [Adding ArgoCD SSO through Gitea](upgrading.md#adding-argocd-sso-through-gitea)).

It still:

- runs `git init infra/` and makes signed commits to it
- pulls and checks every component's chart, so it needs the same internet access as a real run, though it gives up after 30 seconds and only warns
- renders every chart, for Kubernetes `v1.38.0` since it has no cluster to ask, and writes all the generated files, including `forgejo/forgejo.yaml` and `init/init.yaml`

It skips everything that needs the cluster: applying, creating objects, issuing the pivot CA, the port-forward, fetching the forge's signing key, and both pushes. So the repo it leaves differs from a real run's:

- `argocd/values.yaml` has no `configs.tls`, and its `oidc.config` no `rootCA`, since no CA was issued.
- The `pivot` AppProject trusts only pivot's bootstrap key, since there is no forge to fetch a key from.
- The AppProject's namespaces and cluster-scoped kinds still come from the charts pivot would have applied, with each kind's scope guessed from a list rather than asked of the cluster.
- A chart it couldn't pull isn't rendered, and is left out of the `charts` ApplicationSet.

It needs no kubeconfig. **Delete `infra/` before a real run**, or the real run won't start.
