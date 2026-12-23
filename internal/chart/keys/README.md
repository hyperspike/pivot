# Chart signing keys

The public keys upstream projects sign their Helm charts' provenance (`.prov`)
files with. pivot trusts only the fingerprints listed in `../sources.go`, not
every key in a file.

| File | Signs | Fingerprint | Expires | Fetched from |
|---|---|---|---|---|
| `argo-helm.asc` | `argo-cd` | `2B8F22F57260EFA67BE1C5824B11F800CD9D2252` | never | <https://argoproj.github.io/argo-helm/pgp_keys.asc>, linked from the [argo-helm README](https://github.com/argoproj/argo-helm#verifying-chart-provenance) and each chart's `artifacthub.io/signKey` annotation |
| `cert-manager.asc` | `cert-manager` | `1020CF3C033D4F35BAE1C19E1226061C665DF13E` | never | <https://cert-manager.io/public-keys/cert-manager-keyring-2021-09-20-1020CF3C033D4F35BAE1C19E1226061C665DF13E.gpg> ([code signing docs](https://cert-manager.io/docs/installation/code-signing/)), armored with `gpg --armor --export` |
| `cloudnative-pg.asc` | `cloudnative-pg` | `699875E68BBFC9800CBD86AEE3C68F93B50C5EC0` | 2034-02-20 | [`provenance.gpg`](https://github.com/cloudnative-pg/charts/blob/main/provenance.gpg) in cloudnative-pg/charts |
| `hyperspike.asc` | `valkey-operator`, `forge-operator`, `crucible` | `55BFF4B5AB35D4F36BE2AB6A5B950B7F0061721A` | never | `KEYS` in [valkey-operator](https://github.com/hyperspike/valkey-operator/blob/main/KEYS), [forge-operator](https://github.com/hyperspike/forge-operator/blob/main/KEYS) and [crucible](https://github.com/hyperspike/crucible/blob/main/KEYS) |

argocd-agent's charts have no `.prov`. They're signed with cosign, which pivot
doesn't check, so `pivot run` only compares the chart with the digest in
`DefaultPins`. Before pinning a new one, check its signature:

```sh
cosign verify ghcr.io/argoproj-labs/argocd-agent/argocd-agent-principal:<version> \
  --certificate-oidc-issuer https://token.actions.githubusercontent.com \
  --certificate-identity https://github.com/argoproj-labs/argocd-agent/.github/workflows/release-principal-chart.yaml@refs/heads/main
```

That covers the OCI manifest. Pin the digest of the manifest's chart layer.

external-dns's charts have no `.prov` either. Kubernetes' image promoter signs
them with cosign when it copies them to `registry.k8s.io`:

```sh
cosign verify registry.k8s.io/external-dns/charts/external-dns:<version> \
  --certificate-oidc-issuer https://accounts.google.com \
  --certificate-identity krel-trust@k8s-releng-prod.iam.gserviceaccount.com
```

Then pin the digest of the chart layer of the manifest it verified, as for
argocd-agent.

bank-vaults' vault-operator signs its charts with cosign in its release
workflow, at the release's tag:

```sh
cosign verify ghcr.io/bank-vaults/helm-charts/vault-operator:<version> \
  --certificate-oidc-issuer https://token.actions.githubusercontent.com \
  --certificate-identity https://github.com/bank-vaults/vault-operator/.github/workflows/artifacts.yaml@refs/tags/v<version>
```

External Secrets Operator publishes a `.prov` too, but not the key that signs
it (fingerprint `D2A9A3D3B857F1B0BC1054F4C44DE657075E384F`, on no keyserver or
Artifact Hub), so pivot checks its chart by cosign as well:

```sh
cosign verify ghcr.io/external-secrets/charts/external-secrets:<version> \
  --certificate-oidc-issuer https://token.actions.githubusercontent.com \
  --certificate-identity https://github.com/external-secrets/external-secrets/.github/workflows/helm.yml@refs/heads/main
```

renovate-operator's chart is signed by its release workflow, on the tag:

```sh
cosign verify ghcr.io/mogenius/helm-charts/renovate-operator:<version> \
  --certificate-oidc-issuer https://token.actions.githubusercontent.com \
  --certificate-identity-regexp '^https://github.com/mogenius/renovate-operator/'
```

Pin the digest of each one's chart layer, as for argocd-agent.

Gatekeeper's chart is signed neither way. It's published only in a classic
Helm repository, at
`https://open-policy-agent.github.io/gatekeeper/charts/gatekeeper-<version>.tgz`,
and pivot downloads that archive and checks it against the digest in
`DefaultPins`. Before pinning a new one, check the archive against the chart
in Gatekeeper's git tag, which is what its release workflow packages:

```sh
curl -sLO https://open-policy-agent.github.io/gatekeeper/charts/gatekeeper-<version>.tgz
sha256sum gatekeeper-<version>.tgz   # the digest to pin; the repo's index.yaml lists it too
tar xzf gatekeeper-<version>.tgz
git clone --depth 1 --branch v<version> https://github.com/open-policy-agent/gatekeeper
diff -r gatekeeper/charts/gatekeeper gatekeeper   # the clone, then the archive
```

Only `Chart.yaml` should differ, in the order of its keys, which `helm package`
rewrites.

Check a file against its fingerprint with:

```sh
gpg --show-keys internal/chart/keys/<file>.asc
```

A key that expires stops verifying every chart it signed, even old ones, so
CloudNativePG's will need replacing before 2034-02-20.

When an upstream rotates its key, add the new public key to the file (keep the
old one while pinned charts are still signed with it) and its fingerprint to
`Sources` in `../sources.go`.
