# Secrets with OpenBao

`pivot run --secrets openbao` runs [OpenBao](https://openbao.org/), with bank-vaults' [vault-operator](https://github.com/bank-vaults/vault-operator), and [External Secrets Operator](https://external-secrets.io/) (ESO) ([#228](https://github.com/hyperspike/pivot/issues/228)). It does two things:

- **OpenBao is the pivot CA.** Its PKI engine generates the root inside OpenBao, and never returns its key. Without `--secrets`, the pivot CA's key is in the `pivot-ca` Secret in `cert-manager`, where anyone who can read that Secret can copy it.
- **OpenBao holds apps' secrets.** ESO syncs them into Secrets in each app's namespace, from `ExternalSecret`s committed to `infra`, so the values are never in git.

It's off by default. It can't be used with `--crucible` yet: argocd-agent's CA is an intermediate of the pivot CA, which OpenBao's PKI role doesn't issue.

## What pivot sets up

| Where | What |
|---|---|
| `openbao/` | vault-operator's chart, watching only the `openbao` namespace, and `openbao.yaml`: the `Vault` resource OpenBao runs from, its ServiceAccount, and what it may do |
| `cert-manager/pivot-ca.yaml` | The `pivot-ca` ClusterIssuer, which signs with OpenBao's `pki/sign/pivot` role, the `pivot-ca-issuer` ServiceAccount it signs in as, and the `pivot-ca` Certificate |
| `external-secrets/` | ESO's chart, with ClusterSecretStores and ClusterExternalSecrets turned off |

OpenBao is a single replica, on integrated (Raft) storage with a 1Gi volume, at `https://openbao.openbao:8200` in the cluster. vault-operator gives it a certificate from its own CA, `openbao-tls`, and copies that CA's certificate to `cert-manager` for the issuer to check it with, and to each app namespace `pivot app add --secrets` adds.

bank-vaults, beside OpenBao, initializes it on its first start, keeps the five unseal keys and the root token in the `openbao-unseal-keys` Secret in `openbao`, and unseals OpenBao whenever it restarts. It then configures OpenBao from the `Vault` resource's `externalConfig`: the engines, policies and roles below. Change them there, through a pull request, like anything else in `infra`. bank-vaults applies a change without restarting OpenBao.

### The pivot CA

The `pivot-ca` ClusterIssuer keeps its name, so everything issued from it is as it was: the forge's certificate, argocd-server's, and the Ingresses' without ACME. It signs in to OpenBao with a token cert-manager mints for `pivot-ca-issuer`, for the audience `vault://pivot-ca`, which OpenBao's `cert-manager` role checks. That role's policy can only sign with `pki/sign/pivot`.

The `pivot-ca` Certificate isn't a CA any more. OpenBao issues it like any other, and cert-manager puts OpenBao's root in its Secret's `ca.crt`. That's where pivot reads the pivot CA from, to trust it in Argo CD and in the infra repo's `local` remote, and where `pivot upgrade` reads it. Issuing it is also how `pivot run` knows OpenBao is up, unsealed and configured, before anything depends on it.

The root is an ECDSA P-256 key, valid for ten years, like the CA it replaces. Certificates from the `pivot` role last at most a year.

## Adding an app's secret

Each namespace's secrets are under its name, in OpenBao's KV engine at `secret/`. A namespace's `eso-reader` ServiceAccount can read `secret/<namespace>/*` and nothing else. One OpenBao role, `eso`, accepts the `eso-reader` of any namespace, and its policy keeps each to its own path.

1. Scaffold the app with `--secrets` (see [Adding an app](day-2.md#adding-an-app)):

   ```bash
   pivot app add my-app --secrets
   ```

   Besides the app's directory, this commits `my-app/secrets.yaml`, with the namespace's `eso-reader` ServiceAccount and a SecretStore, `openbao`, that signs in to OpenBao as it. It also adds `my-app` to the `caNamespaces` of the `Vault` resource in `openbao/openbao.yaml`. vault-operator then copies `openbao-tls`'s `ca.crt`, and only that, to the namespace, and the store checks OpenBao's certificate with it:

   ```yaml
   apiVersion: external-secrets.io/v1
   kind: SecretStore
   metadata:
     name: openbao
     namespace: my-app
   spec:
     provider:
       vault:
         server: https://openbao.openbao:8200
         path: secret
         version: v2
         caProvider:
           type: Secret
           name: openbao-tls
           key: ca.crt
         auth:
           kubernetes:
             mountPath: kubernetes
             role: eso
             serviceAccountRef:
               name: eso-reader
   ```

   For an app you added by hand, commit the same: the ServiceAccount, the SecretStore, and the namespace in `caNamespaces`.

2. Write the secret to OpenBao, as an admin (see [Signing in to OpenBao](#signing-in-to-openbao)):

   ```bash
   bao kv put secret/my-app/db password="$(openssl rand -hex 24)"
   ```

3. Commit an ExternalSecret to the app's directory, and list it in its `kustomization.yaml`:

   ```yaml
   apiVersion: external-secrets.io/v1
   kind: ExternalSecret
   metadata:
     name: db
     namespace: my-app
   spec:
     refreshInterval: 1h
     secretStoreRef:
       name: openbao
       kind: SecretStore
     target:
       name: db
     data:
       - secretKey: password
         remoteRef:
           key: my-app/db
           property: password
   ```

ESO creates the `db` Secret, and updates it at each `refreshInterval` after the value in OpenBao changes. An `ExternalSecret` that was made while its store was failing may not try again on its own once the store works; annotate it to sync now:

```bash
kubectl -n my-app annotate externalsecret db force-sync=$(date +%s) --overwrite
```

`pivot app add` allows the app's namespace in the `apps` AppProject. An app added by hand needs its namespace allowed in an AppProject first; see [Adding an app](day-2.md#adding-an-app).

## Signing in to OpenBao

The root token is in `openbao-unseal-keys`. Use it to set up a way to sign in for people, such as an OIDC auth method through the forge, then keep it for emergencies:

```bash
export BAO_TOKEN=$(kubectl -n openbao get secret openbao-unseal-keys -o jsonpath='{.data.vault-root}' | base64 -d)
kubectl -n openbao port-forward openbao-0 8200 &
export BAO_ADDR=https://127.0.0.1:8200
export BAO_CACERT=$(mktemp)
kubectl -n openbao get secret openbao-tls -o jsonpath='{.data.ca\.crt}' | base64 -d > "$BAO_CACERT"
bao status
```

## What it protects, and what it doesn't

| Secret | Namespace | What it protects |
|---|---|---|
| `openbao-unseal-keys` | openbao | The unseal keys and the root token. Anyone who can read it can unseal OpenBao, sign in as root, issue any certificate from the pivot CA, and read every app's secrets. |
| `openbao-tls` | openbao | OpenBao's own certificate and its CA's key. Anyone with the key can pose as OpenBao to cert-manager and ESO. vault-operator's copies, in `cert-manager` and each of the `Vault`'s `caNamespaces`, hold only the CA's certificate. |
| The Raft volume | openbao | OpenBao's data, encrypted. It's useless without the unseal keys. |

So the pivot CA's key can't be copied out of a Secret any more, but whoever can read Secrets in `openbao` can still use it, through OpenBao. Keep `openbao` to cluster admins. Unseal keys kept off the cluster, with cloud KMS or transit auto-unseal, would close that gap; pivot doesn't set that up yet.

## Limits

- **One replica.** vault-operator's Service picks the active pod by the `vault-active` label, and OpenBao sets `openbao-active` instead ([bank-vaults/vault-operator#746](https://github.com/bank-vaults/vault-operator/issues/746)), so an HA OpenBao would need a Service of its own.
- **No intermediate CA.** Certificates are signed by the root.
- **OpenBao is on the critical path.** While it's sealed or down, cert-manager can't renew anything from the pivot CA. Certificates already issued keep working until they expire.
- **Backups.** The pivot CA's key and apps' secrets exist only in OpenBao. Losing the cluster loses them, unless you've taken a [Raft snapshot](https://openbao.org/docs/commands/operator/raft/#snapshot) and kept the unseal keys; see [Disaster recovery](disaster-recovery.md).
- **`pivot uninstall` deletes them for good**, with the `openbao` namespace.
