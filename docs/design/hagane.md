# Hagane as pivot's forge

Status: in progress, 2026-12-31. This is the plan for `pivot run --forge hagane`.

pivot runs Forgejo or Gitea today, as one forge-operator `Forge`. Hagane is a different forge, with its own kind (`Hagane`, forge-operator v0.12, hyperspike/forge-operator#1013). It works differently in the ways pivot relies on most: who the admin is, how the forge signs merges, and how Argo CD signs in. This document lists every place pivot assumes a Gitea-style forge and what Hagane mode does there.

## Decisions

Made 2026-12-31:

- **No SSO in the first release.** Hagane had no OAuth2 or OIDC provider, and an `OAuthApp` on a Hagane reported `NotSupported`, so Argo CD kept its local `admin` in Hagane mode. Done since: OAuth apps in Hagane 0.2.0 (hyperspike/hagane#22), `OAuthApp` on a Hagane in forge-operator v0.13.0 (hyperspike/forge-operator#1020), and pivot creates the same `argocd` and `argocd-cli` OAuthApps it creates for Forgejo, with `spec.instance.kind: Hagane`. Hagane is the OIDC issuer at `https://<--remote>`, and its `groups` claim has `<org>:<team>`, so Argo CD's RBAC is the same. The apps are trusted (`skipSecondaryAuthorization`), so no one is asked to consent.
- **The owner joins `infra/admin` by hand.** Argo CD's admins are the `infra` org's `admin` team. An invited owner has no account until they enrol, and forge-operator's `Org` fails on a member who doesn't exist, so pivot can't add them during the run. It prints the step after the enrolment link: add the owner to the team's `members` in `hagane/hagane.yaml`, and push.
- **Merges are signed, as on Forgejo.** forge-operator gives gitdb an OpenPGP key (`Hagane.spec.signing`, with a `SigningReady` condition). Hagane serves its public key at `GET /api/v1/signing-key.gpg`, the path Gitea and Forgejo use, so pivot fetches it the same way. Argo CD's `sourceIntegrity` stays on.
- **pivot acts as a bot, and invites the owner.** Hagane's owners sign in only with a passkey. They are made only with `hagane local-account invite --owner`, and Hagane refuses a password over Basic auth. pivot does its work as the bot User `pivot`, with tokens: it pushes git and charts and opens pull requests. Then it runs `hagane local-account invite <enterprise> <--user> --owner` in a Job and prints the enrolment link, which lasts 7 days.

## What changes

| Need | Forgejo / Gitea | Hagane |
|---|---|---|
| The forge object | `Forge` `forgejo`, `forgejo/forgejo.yaml` | `Hagane` `hagane`, `hagane/hagane.yaml`: `version`, `gitdb{version, replicas: 1}`, `ingress` (the same `IngressSpec`), `registry: {}`, `signing{format: openpgp}`, and `valkey` per the profile |
| Topology | One StatefulSet, pod `<name>-0` | With `--profile cutdown`, one pod, `<name>-0`: serve, gitdb's node, router and reconciler, and distribution for the charts (forge-operator v0.14.0 and later; before, a cell). With `standard` and `ha`, `gitdb.routers: 2` makes it a cell: serve, the registry door and distribution run as Deployments, with gitdb under its own gitdb-operator. One pod can't yet grow into a cell |
| pivot's own account | User `pivot`, admin with a password | Bot User `pivot`. Its token `pivot-bootstrap` (`write:repository`, `write:package`) is read from its Secret |
| The human admin | The same `pivot` User | An owner, invited by a Job; the link is printed |
| Argo CD's reader | User `argocd` with a password | Bot User `argocd`, created in the `argocd` namespace, with a `read:repository` and `read:package` token |
| Reaching the forge from pivot | Port-forward to `<name>-0:3000`, HTTPS | Port-forward to a running hagane serve pod (label `hyperspike.io/hagane-serve`), port 8080, HTTP |
| Exposure | Ingress, or an HTTPRoute on pivot's Gateway (listener certificate `<name>-gateway-tls`) | The same, with the listener certificate `<name>-tls` |
| Argo CD's URLs | git at `https://<--remote>/infra/infra`; charts in-cluster, `oci://<name>.<ns>.svc/infra/<chart>` | Both public: `https://<--remote>/infra/infra`, and `oci://<--remote>/infra/charts/<chart>`, so nothing crosses the pod network in plain HTTP |
| Trusting argocd-server's certificate | `trustCertIssuer` | `trustCA`: the Secret `pivot-ca`, holding the pivot CA's certificate |
| Health | `GET /api/healthz` | The `Hagane`'s `Ready` condition, read from the API server, then the signing key answering through the forward |
| Signing key | `GET /api/v1/signing-key.gpg` | The same path |
| Push | Basic auth, admin password | Basic auth, with the bot's token as the password |
| Opening pull requests (`pivot commit`) | Gitea API `/api/v1` | Later: the Gitea compatibility API, `/compat/gitea/api/v1`, with `Authorization: token` |
| Charts | Gitea packages, `oci://<forge>/infra/<chart>` | Hagane's registry is per repo: the repo `infra/charts`, so `oci://<forge>/infra/charts/<chart>`. The token is fetched at `/api/registry/token` |
| Branch protection on `main` | Gitea branch protection | A ruleset: the forge-operator `Repo` maps `branchProtections`. Push allowlists are dropped, so pivot's bootstrap pushes use a ruleset bypass for the bot |
| Webhook to Argo CD | `gogs` type, `spec.webhookHosts` | `gitea` type: Hagane sends X-Gogs-* headers too. In-cluster targets need Hagane's private-address allowance, which forge-operator sets |
| Argo CD SSO | OAuthApps `argocd`, `argocd-cli` | The same, with `instance.kind: Hagane`; the owner joins `infra/admin` after enrolling (see Decisions) |

## Not in the first release

`pivot run --forge hagane` refuses each of these with an error that says why:

- **`--renovate`.** Its UI signs in through an OAuthApp, which a Hagane now has; Renovate itself works against `/compat/gitea`, which is still to try.
- **Argo CD Image Updater.** It needs a copy of a registry token, and a Hagane token lasts at most 30 days (forge-operator rotates it at 20). This needs forge-operator to write a token Secret in the shape a consumer wants (see Gaps).
- **`--actions`.** The `Runner` kind is refused on a Hagane. Hagane's runners are `HaganeRunnerScaleSet`.
- **`--crucible` workload git.**
- **`pivot commit`, `pull`, `upgrade`, `sample`, `workload` and `app` on a Hagane.** They find the forge through `findRepoForge`, which says so for `hagane/hagane.yaml`. `commit` moves to the Gitea compatibility API, `/compat/gitea/api/v1`. `upgrade` moves `spec.version`, and pushes charts as `run` does. `app` needs no `infra-repo-<project>` copies, since the credential templates aren't scoped to a project.
- **A forge-operator older than v0.13.0,** which has no `Hagane` kind (before v0.12.0), nor the signing, webhook hosts and token Secret templates (v0.12.0) and OAuthApps on a Hagane (v0.13.0) this needs.

## Gaps elsewhere

- **forge-operator: in-cluster TLS.** Hagane's Service is plain HTTP on 80 (8080 in the pod). Argo CD uses the public host for that reason, and pivot's own traffic goes through the port-forward. In-cluster TLS, as the `Forge`'s `tls: true` gives, would let Argo CD skip the Ingress.
- **forge-operator: token Secrets for consumers.** Done in v0.12.0 (hyperspike/forge-operator#1019). A token's Secret holds `token` and `username`, and Argo CD's repository Secret needs `password`, `url`, `type` and a label, from a token that rotates every 20 days. `AccessToken.secretTemplate` (labels, plus data templated from the token) has forge-operator write Argo CD's credential templates itself. The `argocd` bot User lives in the `argocd` namespace (its `spec.instance.namespace` names the forge's), so its token Secrets land where Argo CD reads them, and each rotation rewrites them.
- **Hagane: OAuth apps.** Done in Hagane 0.2.0 and forge-operator v0.13.0 (Decisions).
- **gitdb: OpenPGP file keys in a Cell.** Done in gitdb v0.2.4 (hyperspike/gitdb#16). gitdb took a file key's OpenPGP creation time, part of its fingerprint, from the file's modification time, which changes with every pod in a Secret volume. It now reads it from a `.created` file beside the key, which forge-operator writes, so a Cell signs with a stable key and no OpenBao.
- **pivot: more than one signing key.** Hagane's `/api/v1/signing-key.gpg` serves every version of gitdb's instance key, one after another, so old commits keep verifying after a rotation. A new install has one, which is what pivot run's `gpgKey` takes. Anything that reads the key after a rotation, such as `pivot upgrade`, must split the keys into argocd-gpg-keys-cm entries, one per key ID.
- **Hagane: a webhook host allow-list.** Done in Hagane 0.1.1 (hyperspike/hagane#21) and forge-operator v0.12.0 (#1018). Hagane refuses webhooks to private addresses unless `HAGANE_WEBHOOK_ALLOW_PRIVATE=1`, which admits every one of them. `HAGANE_WEBHOOK_ALLOWED_HOSTS`, set by forge-operator from `Hagane.spec.webhookHosts`, admits only argocd-server.
