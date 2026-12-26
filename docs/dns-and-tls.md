# DNS and TLS

pivot serves two hosts, through a Gateway by default or through Ingresses: the forge at `--remote` (default `git.local.net`) and Argo CD at `--argocd-host` (default `argocd.local.net`). This page covers how they're served, the names they need, and where their certificates come from ([#236](https://github.com/hyperspike/pivot/issues/236)).

## Gateway or Ingress

`--expose gateway`, the default, serves the hosts through the [Gateway API](https://gateway-api.sigs.k8s.io/). pivot commits one Gateway, `pivot`, to the forge's directory (`forgejo/forgejo.yaml`, in the forge's namespace), of `--gateway-class` (default `cilium`). It has an HTTPS listener for each host, and each listener takes routes from that host's namespace alone:

| Listener | Host | Certificate | Route |
|---|---|---|---|
| `forge` | `--remote` | `<forge>-gateway-tls`, which forge-operator issues for the `Forge`'s `spec.gateway` | forge-operator's HTTPRoute, with a BackendTLSPolicy that checks the forge's own certificate |
| `argocd` | `--argocd-host` | `argocd-server-ingress-tls`, in `argocd`, which a ReferenceGrant there lets the Gateway read (`argocd/argocd-server-tls.yaml`) | the Argo CD chart's HTTPRoute, and its BackendTLSPolicy, which checks argocd-server's certificate against the pivot CA in the `argocd-server-ca` ConfigMap |
| `renovate`, with `--renovate` | `--renovate-host` | `renovate-ui-tls`, in Renovate's namespace, with a ReferenceGrant there | the renovate-operator chart's HTTPRoute |
| `workloads`, on a hub | `--workload-git-host` | `gitea-workloads-tls` | pivot's HTTPRoute `gitea-workloads`, for `/workloads` alone |
| `http`, with `--acme-solver http01` | any, on port 80 | none | cert-manager's challenge routes |

With Cilium, the Gateway's address is the `LoadBalancer` Service `cilium-gateway-pivot` in the forge's namespace. Point the hosts' DNS at it, as `make minikube` does in CoreDNS. The cluster needs the Gateway API's standard CRDs, v1.4 or later, for BackendTLSPolicy: the forge and argocd-server serve TLS themselves, and the Gateway verifies them. `pivot check --pre` checks for the CRDs and the GatewayClass, and `pivot check` for the Gateway's listeners.

`--expose ingress` serves the hosts through Ingresses of class `nginx` instead, as pivot did before: the `Forge`'s `spec.ingress`, argocd-server's and Renovate's Ingresses from their charts, and an Ingress for `--workload-git-host`. `--workload-allow-from` needs it: the Gateway API has no standard way to limit a route to some addresses.

`pivot upgrade` doesn't move an existing infra repo from Ingresses to the Gateway.

## What has to resolve, and from where

| Name | From | Why |
|---|---|---|
| `--remote` | your workstation | the forge's UI, and the `origin` remote of `infra/` |
| `--remote` | **inside the cluster** | argocd-server checks SSO tokens against the forge's OIDC issuer, `https://<--remote>`, and argocd-repo-server gets registry tokens from it, because the forge's registry sends it there |
| `--argocd-host` | your workstation | Argo CD's UI and CLI |
| `--argocd-host` | the forge's users' browsers | SSO redirects back to `https://<--argocd-host>/auth/callback` |
| `--renovate-host`, with `--renovate` | your workstation, and the forge's users' browsers | [Renovate](renovate.md)'s UI, and its SSO redirect |
| `--workload-git-host`, on a hub | workload clusters, and inside the hub | see [Prerequisites](prerequisites.md) |

Both names must resolve to the Gateway's address, or with `--expose ingress` the ingress controller's. Pods resolve names through the cluster's DNS, CoreDNS on most clusters, not through your workstation's `/etc/hosts`. So a name that resolves only on your workstation lets you open the UIs, but SSO fails. For a cluster without public DNS, rewrite the names in CoreDNS, as `make minikube` and the end-to-end test do (see [`hack/minikube.sh`](../hack/minikube.sh)).

`pivot check --pre` resolves both names from your workstation. It can't check that they resolve inside the cluster.

Everything else pivot sets up talks over in-cluster names, which the cluster's DNS already serves. Argo CD pulls the infra repo and the charts from `<forge>.<namespace>.svc`, and the forge sends its webhook to `argocd-server.argocd.svc`.

## Certificates from the pivot CA (the default)

`pivot run` creates the pivot CA with cert-manager (the `pivot-ca` ClusterIssuer, in `cert-manager/pivot-ca.yaml`), and issues every certificate from it:

- the forge's own certificate, for its in-cluster names;
- the forge's Gateway (or Ingress) certificate, for `--remote`;
- argocd-server's certificate, `argocd/argocd-server-tls.yaml`, for its in-cluster names. With an Ingress it names `--argocd-host` too, which the Ingress serves it at; the Gateway serves a certificate of its own there, `argocd-server-ingress-tls`, in the same file.

Argo CD, the forge and pivot trust the pivot CA. Browsers and `git` on your workstation don't, so they warn until you trust `pivot-ca.crt`; [TUTORIAL.md](../TUTORIAL.md) shows how to export it.

## Publicly trusted certificates with ACME

```bash
pivot run --remote git.example.com --argocd-host argocd.example.com \
  --acme-email ops@example.com
```

`--acme-email` turns ACME on. pivot then commits a second ClusterIssuer, `pivot-acme`, in `cert-manager/pivot-acme.yaml`, and the two public certificates come from it:

| Certificate | Issuer |
|---|---|
| The forge's Ingress certificate, for `--remote` | `pivot-acme` |
| argocd-server's Ingress certificate, `argocd-server-ingress-tls`, for `--argocd-host` | `pivot-acme` |
| The Renovate UI's certificate, `renovate-ui-tls`, for `--renovate-host`, with `--renovate` | `pivot-acme` |
| The forge's own certificate | `pivot-ca`, as before |
| argocd-server's own certificate, `argocd-server-tls`, for its in-cluster names | `pivot-ca`, as before |

The forge's webhook checks argocd-server's own certificate against the pivot CA, so argocd-server keeps it, and its Ingress gets a certificate of its own. Both are in `argocd/argocd-server-tls.yaml`.

pivot doesn't wait for the ACME certificates: the bootstrap doesn't need them. `pivot check` reports the `pivot-acme` issuer and Argo CD's Ingress certificate. If a certificate isn't ready, its challenge is usually what's failing:

```bash
kubectl get certificate,order,challenge -A
kubectl describe challenge -A
```

### Let's Encrypt staging

Let's Encrypt's production limits are strict: five failed validations an hour for each account and host, and five certificates a week for the same set of names. Try pivot against staging first. Its certificates aren't trusted by browsers, but Argo CD trusts them, since pivot gives it staging's roots:

```bash
pivot run ... --acme-email ops@example.com \
  --acme-server https://acme-staging-v02.api.letsencrypt.org/directory
```

To move to production later, change `server` in `cert-manager/pivot-acme.yaml`, and the roots Argo CD trusts in `argocd/values.yaml` (below), in one pull request. Then delete the two certificates' Secrets so they're issued again.

### HTTP-01 (the default)

`--acme-solver http01` proves the names through the Gateway, or the Ingress. With the Gateway, cert-manager adds an HTTPRoute for `/.well-known/acme-challenge/` beside each certificate, on the Gateway's `http` listener on port 80; pivot turns on cert-manager's Gateway API support for it (`config.enableGatewayAPI` in `cert-manager/values.yaml`). With an Ingress, it adds the path to an Ingress of class `nginx`. Either way the ACME server fetches it, so:

- both names must resolve, in public DNS, to the Gateway or the ingress controller;
- that must take HTTP on port 80 from the internet. ingress-nginx serves the challenge path over plain HTTP, even for hosts it redirects to HTTPS.

A cluster that isn't reachable from the internet needs DNS-01.

### DNS-01

`--acme-solver dns01` proves the names with a TXT record that cert-manager creates through your DNS provider's API. The hosts needn't be reachable at all, so it also works for private clusters, as long as the zone is public.

```bash
pivot run --remote git.example.com --argocd-host argocd.example.com \
  --acme-email ops@example.com --acme-solver dns01 \
  --dns-provider cloudflare --dns-zone example.com \
  --dns-credentials-file cloudflare.env
```

`--dns-zone` limits the solver to that zone. pivot refuses a `--remote`, `--argocd-host` or, with `--renovate`, `--renovate-host` outside it.

### Other ACME servers

pivot ships Let's Encrypt's roots (see [`internal/kubernetes/roots`](../internal/kubernetes/roots/README.md)). For any other ACME server, such as ZeroSSL, step-ca or your own, give its roots with `--acme-ca-file`, a file of PEM certificates. External account binding (EAB), which some servers need, isn't supported yet. You can add `externalAccountBinding` to `cert-manager/pivot-acme.yaml` by hand; see [cert-manager's docs](https://cert-manager.io/docs/configuration/acme/#external-account-bindings).

### Why Argo CD is given the ACME server's roots

Argo CD checks a host's certificate only against the CAs `argocd-tls-certs-cm` gives it for that host, not the system's. So with ACME, `configs.tls` in `argocd/values.yaml` trusts:

- for `--remote`, the ACME server's roots. `configs.cm.oidc.config`'s `rootCA`, which argocd-server checks SSO with, holds them too;
- for the forge's in-cluster host, the pivot CA **and** the ACME server's roots. Argo CD pulls charts from the in-cluster registry, and the registry sends it to `https://<--remote>/v2/token` for a token. Argo CD checks that request against the in-cluster host's CAs, so without the ACME roots there, chart pulls fail.

If your ACME server changes its roots, update both, and `rootCA`.

## DNS providers

`--dns-provider` is used by DNS-01 and by external-dns, with the same credentials. pivot reads them from `--dns-credentials-file`, never from a flag, and stores them in a Secret named `pivot-dns`: in `cert-manager` for DNS-01, and in `external-dns` for external-dns. The Secret isn't committed. The file holds `KEY=value` lines, named after each provider's usual environment variables. Blank lines and lines starting with `#` are skipped.

| `--dns-provider` | File | The credential needs |
|---|---|---|
| `cloudflare` | `CF_API_TOKEN=<token>` | an [API token](https://developers.cloudflare.com/fundamentals/api/get-started/create-token/) with Zone:Read and DNS:Edit on the zone. Not the global API key. |
| `digitalocean` | `DO_TOKEN=<token>` | a [personal access token](https://docs.digitalocean.com/reference/api/create-personal-access-token/) with read and write on domains |
| `route53` | `AWS_ACCESS_KEY_ID=…`, `AWS_SECRET_ACCESS_KEY=…`, and optionally `AWS_REGION=…` | an IAM user allowed `route53:ChangeResourceRecordSets` and `route53:ListResourceRecordSets` on the zone, and `route53:ListHostedZones`, `route53:ListHostedZonesByName` and `route53:GetChange` |

For Route53, the file is optional. Without access keys, cert-manager and external-dns use the IAM role their pods get from the node, IRSA or EKS Pod Identity. Binding that role to their ServiceAccounts (`cert-manager/cert-manager` and `external-dns/external-dns`) is up to you: annotate them through `serviceAccount.annotations` in each component's `values.yaml`, in a pull request.

To rotate a credential, replace the `pivot-dns` Secret in both namespaces, then restart the external-dns Deployment. cert-manager reads the Secret for each challenge.

## external-dns

```bash
pivot run ... --external-dns --dns-provider cloudflare --dns-zone example.com \
  --dns-credentials-file cloudflare.env
```

`--external-dns` installs [external-dns](https://github.com/kubernetes-sigs/external-dns) from its chart, like the other components, in the `external-dns` namespace (`external-dns/values.yaml`). It watches the HTTPRoutes on pivot's Gateway (`sources: [gateway-httproute]`), or with `--expose ingress` the Ingresses, and publishes their hosts, `--remote` and `--argocd-host` included, as records for the address in the Gateway's or the Ingress's status. It works with or without ACME, and with either solver, so HTTP-01 and external-dns together need no DNS set up by hand.

pivot's values:

- **`policy: upsert-only`.** external-dns creates and updates records but never deletes them. A record stays when its Ingress is removed, or when external-dns is uninstalled. Delete it by hand.
- **`txtOwnerId: <--remote>`.** Each record gets a TXT record, prefixed `pivot-`, marking it as this cluster's. external-dns changes only records it owns, so clusters can share a zone.
- **`domainFilters`** is `--dns-zone`, if given. Give it: without it, external-dns changes every zone the credentials reach.

The chart is checked against the digest pivot pins, like argocd-agent's. external-dns signs its charts with cosign and publishes no `.prov`; see [`internal/chart/keys`](../internal/chart/keys/README.md).

## Repos bootstrapped before this

`pivot upgrade` doesn't turn on ACME or external-dns in an existing `infra` repo. To move one to ACME by hand, in one pull request:

1. Add a `pivot-acme` ClusterIssuer to `cert-manager/` and its `kustomization.yaml`. `pivot run --dry-run --acme-email ...` writes one you can copy. For DNS-01, create the `pivot-dns` Secret in `cert-manager` first.
2. In `forgejo/forgejo.yaml` (or `gitea/gitea.yaml`), set `spec.ingress.certificate.issuer` to `pivot-acme`.
3. In `argocd/argocd-server-tls.yaml`, drop `--argocd-host` from `argocd-server-tls`'s `dnsNames`, and add the `argocd-server-ingress-tls` Certificate.
4. In `argocd/values.yaml`, replace `server.ingress.tls: true` with `extraTls` for `argocd-server-ingress-tls`, and change the trusted CAs as [above](#why-argo-cd-is-given-the-acme-servers-roots).

Do steps 1 and 4 before or with step 2. Otherwise Argo CD rejects the forge's new certificate.
