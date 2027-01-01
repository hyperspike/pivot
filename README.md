<p align="center">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="https://raw.githubusercontent.com/hyperspike/pivot/main/docs/img/logo-dark.svg">
    <img src="https://raw.githubusercontent.com/hyperspike/pivot/main/docs/img/logo.svg" alt="pivot logo: a reconcile loop around a lightning bolt in a purple heptagon" width="160">
  </picture>
</p>

# Pivot

pivot from cluster-bootstraping to GitOps, Self-hosted, and self-managed, with a single command. Using [Forgejo](https://forgejo.org) (or [Gitea](https://about.gitea.com)), run by [forge-operator](https://github.com/hyperspike/forge-operator), and [ArgoCD](https://argo-cd.readthedocs.io/en/stable/).

Read the documentation at [docs.hyperspike.io/pivot](https://docs.hyperspike.io/pivot/), or skip to the tutorial: [here](./TUTORIAL.md)

## Usage

```bash
$ pivot --help
Pivot is a tool for pivoting from bootstrap to GitOps

Usage:
  pivot [command]

Available Commands:
  check       check that a cluster can run pivot (--pre), or that what pivot set up is healthy
  completion  Generate the autocompletion script for the specified shell
  help        Help about any command
  password    fetch the generated pivot password
  proxy       proxy a service
  run         start pivoting
  upgrade     upgrade the components in an infra repo to the charts this pivot pins
  version     print the version of the application

Flags:
  -c, --context string      use an explicit Kubernetes context [env PIVOT_CONTEXT]
  -f, --format string       output format (default "text")
  -h, --help[=true|false]   help for pivot

Use "pivot [command] --help" for more information about a command.
```

```bash
$ pivot run --help
run bootstraps the cluster once: it installs a forge (Forgejo, or Gitea
with --forge gitea), Argo CD and the operators, commits the infra repo and
pushes it to the forge, and leaves the cluster to Argo CD.

--dry-run still makes infra/, pulls and renders the charts, and commits;
it skips only the cluster and the pushes. Delete infra/ before a real run.

Usage:
  pivot run [flags]

Flags:
      --acme-ca-file string               PEM roots the ACME server's certificates chain to; pivot knows Let's Encrypt's [env PIVOT_ACME_CA_FILE]
      --acme-email string                 get publicly trusted certificates for --remote and --argocd-host with ACME, with this account email (from the pivot CA if not set) [env PIVOT_ACME_EMAIL]
      --acme-server string                ACME directory URL; Let's Encrypt staging is https://acme-staging-v02.api.letsencrypt.org/directory [env PIVOT_ACME_SERVER] (default "https://acme-v02.api.letsencrypt.org/directory")
      --acme-solver string                how the ACME server checks the hosts: http01 (through the Gateway or the Ingress, on port 80), or dns01 (with --dns-provider) [env PIVOT_ACME_SOLVER] (default "http01")
      --actions[=true|false]              run Actions runners for the infra org's repos, in user namespaces; needs Kubernetes 1.33+ and nodes that support them (see docs/actions.md) [env PIVOT_ACTIONS]
      --agent-host string                 with --crucible, the DNS name or IP address workload clusters reach the hub's argocd-agent principal at [env PIVOT_AGENT_HOST] (default "argocd-agent.local.net")
      --argocd-host string                host Argo CD is served at, for SSO through the forge [env PIVOT_ARGOCD_HOST] (default "argocd.local.net")
      --argocd-version string             release tag to install; it must be one pivot pins a chart for [env PIVOT_ARGOCD_VERSION] (default "v3.6.7")
      --cert-manager-version string       release tag to install; it must be one pivot pins a chart for [env PIVOT_CERT_MANAGER_VERSION] (default "v1.22.0")
      --cnpg-version string               release tag to install; it must be one pivot pins a chart for [env PIVOT_CNPG_VERSION] (default "v1.31.0")
      --crucible[=true|false]             make this cluster a crucible hub: install crucible-operator and argocd-agent's principal [env PIVOT_CRUCIBLE]
      --crucible-version string           release tag to install; it must be one pivot pins a chart for [env PIVOT_CRUCIBLE_VERSION] (default "v0.3.0")
      --dns-credentials-file string       file of the DNS provider's credentials, as KEY=value lines: CF_API_TOKEN, DO_TOKEN, or AWS_ACCESS_KEY_ID and AWS_SECRET_ACCESS_KEY [env PIVOT_DNS_CREDENTIALS_FILE]
      --dns-provider string               DNS provider for --acme-solver dns01 and --external-dns: cloudflare, digitalocean or route53 [env PIVOT_DNS_PROVIDER]
      --dns-zone string                   DNS zone --remote and --argocd-host are in, such as example.com; only it is used [env PIVOT_DNS_ZONE]
  -d, --dry-run[=true|false]              generate and commit infra/ locally without touching the cluster; delete infra/ before a real run [env PIVOT_DRY_RUN]
      --expose string                     how the forge, Argo CD and Renovate are served: gateway, through a Gateway of --gateway-class, or ingress, through Ingresses of class nginx (see docs/dns-and-tls.md) [env PIVOT_EXPOSE] (default "gateway")
      --external-dns[=true|false]         install external-dns, which publishes --remote and --argocd-host with --dns-provider [env PIVOT_EXTERNAL_DNS]
      --external-dns-version string       release tag to install; it must be one pivot pins a chart for [env PIVOT_EXTERNAL_DNS_VERSION] (default "v0.24.0")
      --external-secrets-version string   release tag to install; it must be one pivot pins a chart for [env PIVOT_EXTERNAL_SECRETS_VERSION] (default "v3.0.0")
      --forge string                      forge to run: forgejo, or gitea [env PIVOT_FORGE] (default "forgejo")
      --forge-operator-version string     release tag to install; it must be one pivot pins a chart for [env PIVOT_FORGE_OPERATOR_VERSION] (default "v0.13.0")
      --image-updater[=true|false]        install Argo CD Image Updater, which commits new image tags from the forge's registry to main as a bot with its own signing key (see docs/image-updater.md) [env PIVOT_IMAGE_UPDATER]
      --gatekeeper[=true|false]           install OPA Gatekeeper, with baseline Pod policies that only warn [env PIVOT_GATEKEEPER]
      --gatekeeper-version string         release tag to install; it must be one pivot pins a chart for [env PIVOT_GATEKEEPER_VERSION] (default "v3.24.0")
      --gateway-class string              GatewayClass of the Gateway pivot makes, with --expose gateway [env PIVOT_GATEWAY_CLASS] (default "cilium")
  -h, --help[=true|false]                 help for run
  -n, --namespace string                  namespace for the forge and pivot's secrets [env PIVOT_NAMESPACE] (default "pivot")
      --notify string                     send word of failed syncs and degraded Applications with Argo CD Notifications: webhook, slack or email [env PIVOT_NOTIFY]
      --notify-credentials-file string    file of --notify's settings, as KEY=value lines: WEBHOOK_URL (and WEBHOOK_AUTHORIZATION), SLACK_TOKEN, or EMAIL_HOST, EMAIL_PORT, EMAIL_FROM (and EMAIL_USERNAME, EMAIL_PASSWORD) [env PIVOT_NOTIFY_CREDENTIALS_FILE]
      --notify-to string                  the Slack channel, or the email address, --notify sends to [env PIVOT_NOTIFY_TO]
      --password-file string              file holding the forge admin password, or - for stdin (generated if not set) [env PIVOT_PASSWD]
      --profile string                    how much to run: cutdown (one Postgres instance, no Dex), standard, or ha (two of each Argo CD server, repo server and ApplicationSet controller, Argo CD's cache with Sentinel, and a Valkey for the forge) [env PIVOT_PROFILE] (default "cutdown")
  -r, --remote string                     remote repository [env PIVOT_REMOTE] (default "git.local.net")
      --renovate[=true|false]             install renovate-operator, which runs Renovate as a bot that opens pull requests for the apps' dependencies and says when pivot has a new release (see docs/renovate.md) [env PIVOT_RENOVATE]
      --renovate-host string              host of renovate-operator's UI, with --renovate [env PIVOT_RENOVATE_HOST] (default "renovate.local.net")
      --secrets string                    where secrets are kept: openbao runs OpenBao as the pivot CA, and External Secrets Operator to sync apps' secrets from it (the pivot CA's key is in a Secret if not set) [env PIVOT_SECRETS]
  -u, --user string                       remote user [env PIVOT_USER] (default "pivot")
  -k, --valkey[=true|false]               run a Valkey for the forge's cache, sessions and queue; --profile ha always does [env PIVOT_VALKEY]
      --valkey-operator-version string    release tag to install; it must be one pivot pins a chart for [env PIVOT_VALKEY_OPERATOR_VERSION] (default "v0.7.1")
      --vault-operator-version string     release tag to install; it must be one pivot pins a chart for [env PIVOT_VAULT_OPERATOR_VERSION] (default "v1.25.0")
      --workload-allow-from string        with --crucible, the IPs or CIDRs, separated by commas, that may connect to --workload-git-host; any if not set [env PIVOT_WORKLOAD_ALLOW_FROM]
      --workload-git-host string          with --crucible, the DNS name workload clusters pull their git repos from; it can't be --remote [env PIVOT_WORKLOAD_GIT_HOST] (default "workloads.local.net")

Global Flags:
  -c, --context string   use an explicit Kubernetes context [env PIVOT_CONTEXT]
  -f, --format string    output format (default "text")
```

The forge's database runs on [CloudNativePG](https://cloudnative-pg.io/): pivot sets `spec.postgres.provider: cnpg` on the `Forge`. Before [#249](https://github.com/hyperspike/pivot/issues/249) it used Zalando's postgres-operator, and `--postgres-operator-version` is now `--cnpg-version`. Existing installs keep working as they are; see [docs/upgrading.md](docs/upgrading.md#from-zalando-postgres-operator-to-cloudnativepg).

### Forgejo or Gitea

pivot runs [Forgejo](https://forgejo.org) by default, pinned to `codeberg.org/forgejo/forgejo:17.0.5`, the release the pinned forge-operator is tested with. `--forge gitea` runs Gitea instead, as pivot did before: the `Forge` has no `spec.image`, so it runs the Gitea release forge-operator ships with (28.5.0 for v0.13.0), and upgrading forge-operator upgrades Gitea.

The choice is made once, by `pivot run`. forge-operator can't switch a running forge from one to the other, since their databases have diverged, and `pivot upgrade` never changes it, so a cluster bootstrapped with Gitea stays on Gitea. `pivot upgrade` moves a Forgejo `Forge` on the official image to the release a newer pivot pins; see [Upgrading Forgejo](docs/upgrading.md#upgrading-forgejo). To move it yourself, change `spec.image` on the `Forge` in `forgejo/forgejo.yaml` through a pull request; forge-operator refuses a downgrade or an upgrade path Forgejo doesn't support.

The `Forge` is named after the forge: `forgejo`, or `gitea` with `--forge gitea`. So are its directory in the infra repo, `forgejo/` or `gitea/`, its Argo CD Application, its pod, `forgejo-0` or `gitea-0`, and its in-cluster host, `forgejo.<namespace>.svc` or `gitea.<namespace>.svc`. pivot v0.6.0 and earlier named the `Forge` `gitea` whichever forge ran, and those clusters keep that name: pivot never renames it. `pivot check`, `proxy`, `upgrade`, `uninstall` and `workload` find the `Forge` either way. On the cluster, it's the one with the `pivot.hyperspike.io/forge` label pivot sets, or else the one named `gitea`, or else the only `Forge` in the namespace. In the infra repo, it's in whichever of `forgejo/forgejo.yaml` and `gitea/gitea.yaml` is there. These docs use the names a Forgejo bootstrap has. With Forgejo, Argo CD's sign-in button says Forgejo, and the first time each person signs in, Forgejo asks them to authorize Argo CD: Forgejo has no setting to skip that, which forge-operator's `skipSecondaryAuthorization` sets on Gitea.

### Hagane (preview)

`pivot run --forge hagane` runs [Hagane](https://github.com/hyperspike/hagane) 0.2.0 on gitdb 0.2.4, as forge-operator's `Hagane` kind, named `hagane`, in `hagane/hagane.yaml`. It needs forge-operator v0.13.0 or later. It differs from Forgejo in four ways:

- **There's no password admin.** pivot works as the bot User `--user`, with a token. At the end of the run it invites `--hagane-owner` (default `admin`) to own the Hagane, and prints the one-time enrolment link. The owner signs in with a passkey.
- **Argo CD's admins need the owner added.** Argo CD signs people in through Hagane, as through Forgejo, and its admins are the `infra` org's `admin` team. The owner doesn't exist until they enrol, so pivot can't put them in the team: after enrolling, add them to its `members` in `infra/hagane/hagane.yaml` and push. Until then, Argo CD's local `admin` signs in.
- **Argo CD's credentials are templates.** forge-operator writes them from the `argocd` bot's tokens, in `argocd/hagane-bot.yaml`, and rewrites them each time it rotates the tokens, every 20 days.
- **The charts are in the repo `infra/charts`,** at `oci://<--remote>/infra/charts/<chart>`, since Hagane's registry is per repo.

`--renovate`, `--image-updater`, `--actions` and `--crucible` aren't supported with Hagane yet. Neither are `pivot commit`, `upgrade`, `sample`, `workload` and `app` on a Hagane. See [docs/design/hagane.md](docs/design/hagane.md).

### Profiles

`--profile` sizes what `pivot run` installs for the cluster it's on:

| | `cutdown` (default) | `standard` | `ha` |
|---|---|---|---|
| The forge's Postgres (`spec.postgres.instances`) | 1, no replica | forge-operator's default: a primary and a replica | as `standard` |
| The forge's Valkey (`spec.valkey`) | with `--valkey` | with `--valkey` | always |
| A Hagane (`--forge hagane`) | one pod, beside its Postgres | a cell (`gitdb.routers: 2`): serve, the registry, distribution and gitdb's parts as their own Deployments | as `standard` |
| argocd-server, the repo server, the ApplicationSet controller | 1 each | 1 each | 2 each, with a PodDisruptionBudget of `minAvailable: 1` |
| Dex | off | on | on |
| The notifications controller | off, unless `--notify` | on | on |
| Argo CD's cache ([Valkey](#valkey)) | one server | one server | a primary and 2 replicas, 3 Sentinels, 2 HAProxy pods |

`cutdown` is the default, and fits a small cluster, such as single-node k3s. `standard` is what pivot installed before `cutdown` became the default: pass `--profile standard` for the forge's database to have a replica. Dex is safe to leave out, since Argo CD signs people in through the forge itself, not through Dex. With one Postgres instance there's nothing to fail over to, and the database has no PodDisruptionBudget, so node drains go through.

`ha` needs at least two schedulable nodes to spread over: the chart's default soft anti-affinity puts the second pod of each pair on another node when it can. Some things stay single in every profile. The forge is one pod, since forge-operator runs Gitea and Forgejo as one replica. Argo CD's application controller is one pod: more replicas only shard it by cluster.

The profile can't later move Argo CD's cache to or from Sentinel: valkey-operator refuses to add or remove `spec.sentinel` on a Valkey that exists. Moving between `ha` and the other profiles means deleting `argocd-redis` and letting Argo CD recreate it. Argo CD loses its cache, which it rebuilds.

The profile's settings are at the end of `argocd/values.yaml` and in the `Forge`, so they're changed like anything else in the infra repo, through a pull request.

### Valkey

Argo CD's cache is a standalone [Valkey](https://github.com/hyperspike/valkey-operator), `argocd-redis` in the `argocd` namespace, which valkey-operator runs, and not the chart's own Redis. It's committed as `argocd/argocd-redis.yaml`. It has cluster mode off, because Argo CD and argocd-agent's principal can only use a single server or Sentinel, not a Valkey Cluster. With `--profile ha` it runs a primary with two replicas, [Sentinel](https://github.com/hyperspike/valkey-operator/blob/main/docs/sentinel.md) to fail the primary over, and HAProxy in front. The `argocd-redis` Service goes through HAProxy to whichever server is the primary, so Argo CD and the principal connect to `argocd-redis:6379` the same way in every profile. That needs valkey-operator v0.6.0 or later. It keeps nothing on disk, and its NetworkPolicy lets in only Argo CD's pods and the principal. Its password is in the Secret `argocd-redis`, which pivot makes and doesn't commit. Argo CD reads the password from it as an external Redis's. Clusters bootstrapped before this keep the chart's Redis; see [docs/upgrading.md](docs/upgrading.md).

`-k`/`--valkey` sets `spec.valkey` on the `Forge` pivot creates, so forge-operator gives the forge a Valkey Cluster for its cache, sessions and queue. It is off by default, and always on with `--profile ha`. Off, the forge keeps its built-in in-memory cache.

### Public certificates and DNS

By default, pivot serves `--remote` and `--argocd-host` through a Gateway (`--expose gateway`, of `--gateway-class`, Cilium's by default), or with `--expose ingress` through Ingresses of class `nginx`; see [DNS and TLS](docs/dns-and-tls.md#gateway-or-ingress). Either way, they serve certificates from the pivot CA, which only Argo CD, the forge and pivot trust. `--acme-email` gets them from Let's Encrypt instead (or another ACME server, with `--acme-server`), through an HTTP-01 challenge on the Ingress or, with `--acme-solver dns01`, a DNS-01 challenge with your DNS provider. Everything inside the cluster keeps the pivot CA. `--external-dns` installs [external-dns](https://github.com/kubernetes-sigs/external-dns), which publishes both names with the same provider. Cloudflare, DigitalOcean and Route53 are supported. See [DNS and TLS](docs/dns-and-tls.md).

`--secrets openbao` makes [OpenBao](https://openbao.org/) the pivot CA, so its key never leaves OpenBao instead of sitting in a Secret, and installs [External Secrets Operator](https://external-secrets.io/) to sync apps' secrets from it into their namespaces. See [Secrets with OpenBao](docs/secrets.md).

`--gatekeeper` installs [OPA Gatekeeper](https://open-policy-agent.github.io/gatekeeper/), with baseline Pod policies in `infra/gatekeeper-policies/` that only warn to start with: no privileged containers, privilege escalation, host namespaces or host network, and a memory limit on every container. `--notify webhook`, `slack` or `email` has Argo CD Notifications report Applications whose sync fails or whose health degrades. See [Guardrails](docs/guardrails.md).

`--actions` runs Actions runners for the `infra` org's repositories, in a user namespace of their own rather than a privileged pod, so a push can build and test a repo and push an image to the forge's registry. It needs Kubernetes 1.33 or later, and nodes whose kernel and container runtime support user namespaces. See [Actions](docs/actions.md).

`--image-updater` installs [Argo CD Image Updater](https://argocd-image-updater.readthedocs.io/en/stable/), which watches the forge's registry and commits new image tags to `main` of `infra`, so a pushed image deploys without a pull request. It commits as a bot that may change only Image Updater's `.argocd-source-*.yaml` files on `main`, signed with a key of its own that Argo CD trusts. See [Image Updater](docs/image-updater.md).

`--renovate` installs [renovate-operator](https://github.com/mogenius/renovate-operator), which runs [Renovate](https://docs.renovatebot.com/) in the cluster every six hours. It opens pull requests against `infra` for the images and charts of your apps, as a bot that can push branches but not to `main`, and leaves pivot's own directories to `pivot upgrade` and the forge registry's images to Image Updater. Its Dependency Dashboard issue also lists a newer pivot release, as a reminder to run `pivot upgrade`. The operator's UI, at `--renovate-host`, signs users in through the forge. See [Renovate](docs/renovate.md).

### Crucible hubs

`--crucible` makes the cluster a [crucible](https://github.com/hyperspike/crucible) hub, which bootstraps workload clusters on AWS, GCP, Azure and DigitalOcean. pivot then also installs crucible-operator, and issues `argocd/argocd-agent-ca`, an intermediate of the pivot CA that crucible-operator gives each workload cluster's argocd-agent a certificate from. It's off by default. Run it on a hub `crucible bootstrap` provisioned, which already runs crucible-operator; pivot takes it over and from then on Argo CD delivers it.

A hub also runs [argocd-agent](https://github.com/argoproj-labs/argocd-agent)'s principal, which workload clusters' agents connect to. Set `--agent-host` to the DNS name or IP address they reach it at: it's in the principal's certificate, and has to match `hub.principal` in each workload's crucible `Cluster`.

Each workload cluster pulls from a git repo of its own in the hub's forge, at `--workload-git-host`. `pivot workload add <cluster>` makes the repo, and a forge user that can read it and nothing else. See [Workflow](docs/workflow.md#provisioning-the-hub-209).

## How it works

Pivot builds a local `infra' repository with all the necessary files to bootstrap a forge (Forgejo or Gitea) and ArgoCD.

It then applies the manifests to the cluster, and pushes the `infra` repository to the remote repository.

Finally it wires up the now cluster local `infra` repository to ArgoCD for continuous deployment.

See [docs/workflow.md](docs/workflow.md) for the step-by-step workflow and a diagram, and the [docs index](docs/README.md) for the rest: [prerequisites](docs/prerequisites.md), the [security model](docs/security-model.md), [day 2](docs/day-2.md), [upgrading](docs/upgrading.md), [disaster recovery](docs/disaster-recovery.md), [teardown](docs/teardown.md) and the [roadmap](docs/roadmap.md).

### GitOps Repository

The `infra` repository is a GitOps repository that contains the manifests for bootstrapping bare Cluster to self-hosted, self-managed, GitOps.

```bash
$ tree infra/
infra/
├── AGENTS.md
├── argocd
│   ├── kustomization.yaml
│   ├── namespace.yaml
│   ├── oauthapps.yaml
│   └── values.yaml
├── cert-manager
│   ├── kustomization.yaml
│   ├── namespace.yaml
│   ├── pivot-ca.yaml
│   └── values.yaml
├── CLAUDE.md
├── cloudnative-pg
│   ├── kustomization.yaml
│   ├── namespace.yaml
│   └── values.yaml
├── forge-operator
│   ├── kustomization.yaml
│   ├── namespace.yaml
│   └── values.yaml
├── forgejo
│   ├── forgejo.yaml
│   └── kustomization.yaml
├── GEMINI.md
├── init
│   ├── init.yaml
│   └── kustomization.yaml
├── README.md
└── valkey-operator
    ├── kustomization.yaml
    ├── namespace.yaml
    └── values.yaml
```

`AGENTS.md` tells coding agents, and people, how to change the repo: through pull requests the forge signs, without plaintext Secrets, leaving the settings pivot generated alone. `CLAUDE.md` and `GEMINI.md` import it, for Claude Code and Gemini CLI.

Each component is installed from its Helm chart ([#164](https://github.com/hyperspike/pivot/issues/164)). Its directory holds `values.yaml`, the values the chart is installed with, and a kustomization of what pivot adds beside the chart: the namespace, and for cert-manager the pivot CA and for Argo CD the `OAuthApp`s. The charts themselves are in the `infra` org's package registry in the forge, and `init/init.yaml` pins each by digest. Argo CD's `values.yaml` ends with the settings pivot generates for the cluster: its URL, SSO, RBAC, the CA it trusts for the forge, and the commit signing keys.

## Making Changes

The `infra` directory generated by `pivot` is a fully functional Git repository. To make changes to your infrastructure (e.g., adding new applications, changing configurations):

1.  **Edit Files**: Make your desired changes within the `infra/` directory.
2.  **Commit**: Commit your changes to a branch of the local git repository.
    ```bash
    cd infra
    git switch -c update-configuration
    git add .
    git commit -m "Update configuration"
    ```
3.  **Proxy**: Open a tunnel to the in-cluster forge.
    ```bash
    pivot proxy
    ```
    *Note: This command runs in the foreground. Keep this terminal open and use a new terminal for the next steps.*
4.  **Password**: Retrieve the generated forge password (if you didn't specify one).
    ```bash
    pivot password    # add -u/-n if you changed --user or --namespace
    ```
5.  **Push**: Push your branch to the cluster's forge.
    ```bash
    git push local update-configuration
    ```
    Use `pivot` (default) or your configured username, and the password from the previous step.
    `pivot run` configures the `infra` repo to trust the pivot CA for `https://localhost:3000/` and for `https://<--remote>/`, so TLS is verified on both remotes.
6.  **Merge**: Open a pull request at `https://localhost:3000/infra/infra` and merge it with a merge commit or a squash. The forge signs the commit it makes, and Argo CD syncs it.

Or do steps 2 to 5, and open the pull request, in one: from `infra/`'s parent directory, `pivot commit -m "Update configuration"` commits your changes to a new branch, pushes it through a port-forward of its own, and opens the pull request. Once it's merged, `pivot pull --main` brings `main` up to date. See [Day 2](docs/day-2.md#making-a-change).

`main` doesn't accept pushes, and Argo CD only syncs signed commits; see [Security model](#security-model). The forge's webhook tells Argo CD about a merge within seconds; see [Day 2](docs/day-2.md) for that, the sync policy, and adding apps.

## Security model

See [docs/security-model.md](docs/security-model.md) for the trust boundary, with a diagram.

- **Push access to `infra` is effectively cluster-admin** ([#227](https://github.com/hyperspike/pivot/issues/227)). Argo CD applies whatever reaches `main`, including cluster-scoped kinds. Signed commits narrow that to whoever may merge a pull request or holds a trusted key, as below. The forge's credentials, `pivot proxy` and the forge itself are inside the cluster's trust boundary.
- **TLS is verified end to end.** `pivot run` creates a pivot CA with cert-manager (`pivot-ca` ClusterIssuer, committed in `cert-manager/pivot-ca.yaml`). The forge's certificate is issued from it, ArgoCD trusts it through `argocd-tls-certs-cm` (`configs.tls` in `argocd/values.yaml`), and pivot's own pushes verify against it. With `--acme-email`, the two public Ingresses get their certificates from the ACME server instead, and ArgoCD trusts that server's roots for them; see [DNS and TLS](docs/dns-and-tls.md).
- **ArgoCD has read-only access.** It pulls as the `argocd` forge user, which is only in the `infra` org's `readers` team (read access to code and packages). The admin user's credentials are never given to ArgoCD.
- **ArgoCD installs only the charts pivot checked** ([#164](https://github.com/hyperspike/pivot/issues/164)). `pivot run` pulls each component's Helm chart from upstream, checks it against the digest this pivot release pins and the publisher's signature, and pushes it to the `infra` org's package registry in the forge, as pivot's admin user. ArgoCD pulls each chart from there by the digest of its OCI manifest, which is in `init/init.yaml`, a signed commit. A digest always names the same content, so pushing to the registry can't change what ArgoCD installs: changing a chart takes a pull request that changes its digest, like any other change. ArgoCD can't check a chart's signature itself yet ([argoproj/argo-cd#30964](https://github.com/argoproj/argo-cd/pull/30964)). Write access to packages is the `admin` team's, as merging is, and the `readers` team, ArgoCD included, can only read them.
- **ArgoCD only syncs signed commits.** Pushing to `infra` would otherwise be as good as cluster-admin. The `pivot` AppProject's `sourceIntegrity` policy has ArgoCD sync a commit at the head of `main` only if it's signed by a key in `argocd-gpg-keys-cm` (`configs.gpg` in `argocd/values.yaml`) that the policy lists. Two keys are trusted:
  - **pivot's bootstrap key.** `pivot run` generates an OpenPGP key in memory and signs every commit it makes with it. The private key is gone when pivot exits, so nobody can sign with it again, while the commits it signed keep verifying.
  - **The forge's key.** forge-operator generates it, and the forge signs every merge and web edit it makes. pivot fetches its public key from `/api/v1/signing-key.gpg`; the private key never leaves the cluster. The policy lists the key's ID and the IDs of any signing subkeys, since ArgoCD matches the key that made the signature. If the key changes, nothing the forge signs is synced until you trust the new key by hand; see [If the forge's signing key changes](TUTORIAL.md#if-the-forges-signing-key-changes).

  `main` changes only through pull requests. The `infra` repo's branch protection refuses pushes to `main` (pivot's own user may push until ArgoCD first syncs `forgejo/`), and pull requests merge only with a merge commit or a squash, never a rebase or fast-forward, so a commit the forge signed is always at the head. To push signed commits of your own, see [Trusting your own key](TUTORIAL.md#trusting-your-own-signing-key).

  A signature shows that a change reached `main` through the forge. It doesn't show that anyone reviewed it. Anyone who may merge to `infra` can still change the cluster: by default that's the `infra` org's `admin` team. A review that requests changes blocks the merge, but no approval is required, because the forge doesn't count an author's approval of their own pull request, so a forge with a single admin couldn't merge anything. Once there's more than one admin, require reviews by setting `requiredApprovals` (and, if you like, `approvalsAllowlistTeams` and `dismissStaleApprovals`) on the `main` rule under `branchProtections` of the `infra` `Repo` in `forgejo/forgejo.yaml`, through a pull request.
- **Pivot's resources live in the `pivot` namespace**, not `default`. pivot's Applications use a `pivot` AppProject limited to the infra repo and the charts' repositories, the namespaces pivot deploys to, and the cluster-scoped kinds it installs.
- **ArgoCD signs people in through the forge.** Two forge-operator `OAuthApp`s (`argocd/oauthapps.yaml`) register ArgoCD's UI and CLI with the forge, and `argocd-rbac-cm` makes the `infra` org's `admin` team ArgoCD admins and its `readers` team read-only. Anyone else gets no access. The local `admin` account is kept as a break-glass login. pivot gives ArgoCD an Ingress at `https://<--argocd-host>`, which needs an `nginx` IngressClass, and the forge's public address (`--remote`) must resolve from inside the cluster, since ArgoCD verifies tokens against it.
- **Passwords are not passed as flags.** Use `--password-file` (or `-` for stdin) or `PIVOT_PASSWD`; otherwise one is generated. DNS provider credentials come from `--dns-credentials-file` in the same way, and are never committed.

## Component versions

Each pivot release installs fixed, tested versions of its components:

| Component | Default version | Flag |
|---|---|---|
| [Argo CD](https://github.com/argoproj/argo-cd) | `v3.6.7` | `--argocd-version` |
| [cert-manager](https://github.com/cert-manager/cert-manager) | `v1.22.0` | `--cert-manager-version` |
| [valkey-operator](https://github.com/hyperspike/valkey-operator) | `v0.7.1` | `--valkey-operator-version` |
| [CloudNativePG](https://github.com/cloudnative-pg/cloudnative-pg) | `v1.31.0` | `--cnpg-version` |
| [forge-operator](https://github.com/hyperspike/forge-operator) | `v0.13.0` | `--forge-operator-version` |
| [crucible](https://github.com/hyperspike/crucible), with `--crucible` | `v0.3.0` | `--crucible-version` |
| [argocd-agent](https://github.com/argoproj-labs/argocd-agent)'s principal, with `--crucible` | `v0.11.1` | none: it has to be the version crucible installs on workload clusters |
| [external-dns](https://github.com/kubernetes-sigs/external-dns), with `--external-dns` | `v0.24.0` | `--external-dns-version` |
| bank-vaults' [vault-operator](https://github.com/bank-vaults/vault-operator), running [OpenBao](https://github.com/openbao/openbao) `2.7.4`, with `--secrets openbao` | `v1.25.0` | `--vault-operator-version` |
| [External Secrets Operator](https://github.com/external-secrets/external-secrets), with `--secrets openbao` | `v3.0.0` | `--external-secrets-version` |
| [OPA Gatekeeper](https://github.com/open-policy-agent/gatekeeper), with `--gatekeeper` | `v3.24.0` | `--gatekeeper-version` |
| [Argo CD Image Updater](https://github.com/argoproj-labs/argocd-image-updater), with `--image-updater` | `v1.5.1` | none: pivot's values run its image in an init container too |
| [renovate-operator](https://github.com/mogenius/renovate-operator), with `--renovate` | `7.2.0` | none: `--renovate` installs the release pivot pins |

So two runs of the same pivot release produce the same stack. Each component is installed from its Helm chart, and pivot carries the chart version, digest and, except for argocd-agent, external-dns, vault-operator and External Secrets Operator, which pivot checked by their cosign signatures, and Gatekeeper, whose chart is unsigned and was checked against its git tag, signing key for each default ([#164](https://github.com/hyperspike/pivot/issues/164)), so a `--*-version` flag accepts only that release: any other, `latest` included, stops `pivot run` before it changes the cluster. Upgrading a component after bootstrap is a pull request that changes its chart's digest; see [Upgrading](docs/upgrading.md#upgrading-a-component).

pivot records the versions it installed in the `infra` repo's `README.md` and in the commit messages that add each component.

## Re-running pivot

`pivot run` doesn't resume or reconcile. If `infra/` already exists, it refuses to start and exits non-zero. See [Re-running pivot](TUTORIAL.md#re-running-pivot) to start over after a failed run.

## Upgrading

After installing a newer pivot, `pivot upgrade` moves an existing `infra` repo to the releases it pins. It pushes the new charts to the forge and commits their digests to a branch, and Argo CD rolls them out once you merge that branch through a pull request. Run `pivot upgrade --dry-run` first to see what would change. See [Upgrading a component](docs/upgrading.md#upgrading-a-component), which also covers doing it by hand. `infra` repos bootstrapped before pivot moved to forge-operator need a one-time migration; see [docs/upgrading.md](docs/upgrading.md).

## Uninstalling

`pivot app add <name>` scaffolds an app in `infra`: a directory with a Namespace and a kustomization, and an Application for it in the `apps` AppProject, which is narrower than the platform's. With `--secrets`, it also adds a SecretStore for the app's secrets in OpenBao. It commits to a branch, which you merge through a pull request. See [Adding an app](docs/day-2.md#adding-an-app).

`pivot uninstall` removes what `pivot run` installed, in an order that lets each operator finalize its objects first. It prints what it will delete and asks you to type the context's name; `pivot uninstall --dry-run` only prints it. It stops if Argo CD manages apps that aren't pivot's, and keeps `infra/` unless you pass `--remove-repo`. See [Teardown](docs/teardown.md).

## Installation

```bash
$ git clone https://github.com/hyperspike/pivot.git
$ cd pivot
$ go install ./cmd/pivot
```

The module path is `hyperspike.io/pivot`, so `go install <path>@latest` needs that vanity import to resolve. Until it does, install from a clone as shown.

## License

pivot is licensed under the Apache License, Version 2.0; see [LICENSE.md](LICENSE.md). The project logo (`docs/img/logo*`) is part of this repository and is covered by the same license.
