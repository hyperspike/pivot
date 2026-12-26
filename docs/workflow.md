# Pivot workflow

`pivot run` runs once. It sets up every component on the bootstrap cluster, pushes the generated `infra` repository to the forge it just installed, and hands the cluster over to ArgoCD. From then on, ArgoCD on the bootstrap cluster manages everything from git, including the forge and ArgoCD themselves. pivot does not keep running.

Before you run it, check the [prerequisites](prerequisites.md). For what comes after, see [Day 2](day-2.md). All the docs are listed in the [docs index](README.md).

![pivot workflow](workflow.png)

> The diagram's source is [`workflow.drawio`](workflow.drawio). See [Diagrams](README.md#diagrams) to re-export it.

## Steps

The numbers match the diagram. Steps 2 to 5 overlap: each component is installed as soon as what it needs is ready, rather than one after another. cert-manager, valkey-operator, CloudNativePG and forge-operator (and External Secrets Operator and external-dns, if they're installed) start together, since none of them needs another, and no chart renders differently for another's APIs. The pivot CA follows cert-manager, Argo CD's Valkey follows valkey-operator, and Argo CD follows both. The forge is created as soon as CloudNativePG and forge-operator are ready, while Argo CD is still installing: its database, then the forge itself, take longest, and every push waits for them. What needs Argo CD (crucible, Image Updater) follows it, and Gatekeeper is still last, so its webhook sees none of the other installs. pivot writes `infra` from one place, in the order it starts the components, so only the cluster's side runs at once. Charts are pulled, and pushed to the forge, four at a time. `pivot run --progress` shows each step as it runs, and how long it took.

1. **Build the local `infra` repo and pull the charts.** pivot generates a throwaway OpenPGP key, kept only in memory, and signs every commit it makes with it ([#243](https://github.com/hyperspike/pivot/issues/243)). It runs `git init infra/`, and its first commit has `README.md`, which lists the releases it installs, and `AGENTS.md`, the rules for changing the repo that coding agents read, with `CLAUDE.md` and `GEMINI.md` importing it. Every component (ArgoCD, cert-manager, CloudNativePG, valkey-operator and forge-operator) is installed from its Helm chart ([#164](https://github.com/hyperspike/pivot/issues/164)), so pivot pulls each chart from upstream and checks it before it changes the cluster: against the digest this pivot release pins, and against its publisher's signature. A chart that fails either check, can't be pulled after a few tries, or has no pin for the component's version (see [Component versions](../README.md#component-versions)) stops the run.
2. **Install cert-manager.** As for each component, pivot commits its directory to `infra`: `values.yaml`, the values its chart is installed with, and a `kustomization.yaml` holding its namespace. It then renders the chart with those values, the way `helm template` and ArgoCD do, for the cluster's Kubernetes version and APIs, and applies the result server-side: the namespace, the chart's pre-install hooks, its CRDs and objects, then its post-install hooks, waiting for each stage to be ready.
3. **Create the pivot CA.** pivot creates a self-signed root, a `pivot-ca` CA Certificate in `cert-manager`, and a `pivot-ca` ClusterIssuer, then waits for the CA to be issued. It commits `cert-manager/pivot-ca.yaml`, the CA objects, and lists it in `cert-manager/kustomization.yaml`, so ArgoCD manages them later. The local `infra` repo is also set to trust the CA for `https://localhost:3000/`.
4. **Install ArgoCD and the operators.** valkey-operator goes first, then Argo CD's cache: the Valkey `argocd-redis`, standalone, committed as `argocd/argocd-redis.yaml`, and the Secret `argocd-redis` with its password, which isn't committed. Argo CD's pods wait for that Secret. See [Valkey](../README.md#valkey). ArgoCD's `values.yaml` turns off the chart's Redis and points Argo CD at `argocd-redis` as an external Redis. It ends with the settings pivot generates for the cluster, under `global`, `configs`, `server` and those `--profile` sizes ([Profiles](../README.md#profiles)):
   - `global.domain`, which sets `url` in `argocd-cm` to `https://<--argocd-host>`.
   - `server.httproute`, argocd-server's HTTPRoute at `<--argocd-host>`, on the `argocd` listener of pivot's Gateway, and `server.backendTLSPolicy`, with which the Gateway reaches argocd-server over HTTPS and checks its certificate against the pivot CA, in the `argocd-server-ca` ConfigMap. The Gateway serves `argocd-server-ingress-tls` at `<--argocd-host>` ([Gateway or Ingress](dns-and-tls.md#gateway-or-ingress)). With `--expose ingress`, `server.ingress` instead: argocd-server's Ingress at `<--argocd-host>`, on the `nginx` IngressClass, serving the `argocd-server-tls` certificate, which then names `<--argocd-host>` as well as argocd-server's in-cluster names. On a crucible hub, `server.extraArgs` also adds `--application-namespaces=*`.
   - `configs.cm`'s `oidc.config`, for SSO through the forge ([#213](https://github.com/hyperspike/pivot/issues/213)). The issuer is the forge's public address, `https://<--remote>`, with no trailing slash, as the forge's discovery document names it; Argo CD refuses any other. argocd-server must be able to resolve and reach that address from inside the cluster (an `/etc/hosts` entry on your workstation is not enough), and `rootCA` is the pivot CA. The client ID and secret are `$argocd-gitea-oauth:…` references, not values.
   - `configs.rbac`, which maps the `infra` org's teams to roles in `argocd-rbac-cm`: `infra:admin` to `role:admin` and `infra:readers` to `role:readonly`.
   - `configs.tls`, so ArgoCD trusts the pivot CA for `forgejo.<namespace>.svc` and for `<--remote>`, which the forge's registry names as its token endpoint.
   - `configs.gpg`, which adds the public half of pivot's signing key to `argocd-gpg-keys-cm`.

   Then [CloudNativePG](https://cloudnative-pg.io/) (in `cnpg-system`, [#249](https://github.com/hyperspike/pivot/issues/249)) and forge-operator, each with pivot's values for its chart.
5. **Create the forge and its users** in the pivot namespace (`--namespace`, default `pivot`, from [#210](https://github.com/hyperspike/pivot/issues/210)):
   - Password Secrets for the admin user and the `argocd` reader. These are created through the API and never committed.
   - A `Forge` (forge-operator's forge: Forgejo, with `spec.image` set to the Forgejo release pivot pins, or with `--forge gitea` Gitea, with no `spec.image`; see [Forgejo or Gitea](../README.md#forgejo-or-gitea). It's named after the forge, `forgejo` or `gitea`, and has the label `pivot.hyperspike.io/forge`, with its database on CloudNativePG (`spec.postgres.provider: cnpg`), [#214](https://github.com/hyperspike/pivot/issues/214)) with a certificate from `pivot-ca`, and another from `pivot-ca` for `--remote`, which pivot's Gateway serves it at (`spec.gateway`, on the Gateway's `forge` listener), or with `--expose ingress` its Ingress (`spec.ingress`). pivot commits the Gateway, `pivot`, beside it. It signs the merges and web edits it makes (`spec.signing`, and `MERGES` and `CRUD_ACTIONS` set to `always` in `[repository.signing]`) with an OpenPGP key forge-operator generates.
   - `User`s, the `infra` `Org` (an `admin` team, and a read-only `readers` team that holds `argocd`), and the `infra` `Repo`. Pull requests to it merge only with a merge commit or a squash, and branch protection refuses pushes to `main`.

   The custom resources are committed to the Forge's directory, `forgejo/` or `gitea/`. The `Repo` pivot creates lets its own user push to `main`, which it needs for steps 6 and 7. The committed one doesn't, so pushing to `main` stops once ArgoCD syncs that directory.

   pivot then creates two `OAuthApp`s in the `argocd` namespace and commits them to `argocd/oauthapps.yaml`: `argocd`, a confidential client for the UI, and `argocd-cli`, a public PKCE client for `argocd login --sso`. forge-operator registers them in the forge and writes their credentials to the `argocd-gitea-oauth` and `argocd-cli-gitea-oauth` Secrets, labelled so ArgoCD can read them.
6. **Push to the forge.** pivot port-forwards `forgejo-0:3000` and waits for `/api/healthz`. It fetches the forge's public signing key from `/api/v1/signing-key.gpg`, adds it to `configs.gpg` in `argocd/values.yaml` and to the live `argocd-gpg-keys-cm`, and restarts Argo CD's repo server, which imports every key in it as it starts, rather than wait a minute or two for the kubelet to refresh its copy. It pushes to the `local` remote (`https://localhost:3000/infra/infra.git`), checking TLS against the pivot CA. An `origin` remote is also added for `https://<--remote>/infra/infra.git`, and the repo trusts the pivot CA for `https://<--remote>/` as well, since the forge's Ingress certificate comes from it. With `--acme-email` that certificate is publicly trusted, so origin uses the system's CAs.

   It then pushes each component's chart to the `infra` org's package registry, at `localhost:3000/infra/<chart>`, tagged with the chart's version. The manifest pivot pushes is built only from the chart archive and its `.prov`, with no timestamp, so its digest is the same on every run, and pivot knows it before it pushes. The forge names its public address (`--remote`) as the registry's token endpoint; pivot asks the port-forward instead, and sends the admin credentials nowhere else. ArgoCD installs every component from these charts, so a chart that can't be pushed within 10 minutes stops the run. A dry run (`-d`) pushes nothing, gives the pull 30 seconds, and if it can't pull a chart it warns and goes on without rendering it.
7. **Register the repo and the charts with ArgoCD.** pivot creates these directly:
   - The `infra-repo` repository Secret, and a `chart-<chart>` Secret for each chart's repository (`type: oci`), all with the read-only `argocd` user's credentials.
   - The `pivot` AppProject, whose sources are the `infra` repo and the charts' repositories, and whose `sourceIntegrity` policy has ArgoCD sync only commits at the head of `main` signed by pivot's key or the forge's (`mode: head`: a pull request's own commits are unsigned ancestors of the signed merge). In a dry run there's no forge, so the policy lists only pivot's key.
   - The `init` Application, which syncs `init/`. It isn't committed: the `init` ApplicationSet generates an Application of the same name and takes this one over.

   It commits `init/init.yaml` (the AppProject, and the `init` and `charts` ApplicationSets) and pushes again.
8. **pivot exits.** ArgoCD syncs `init/`, which creates the two ApplicationSets:
   - `init` makes an Application for each directory of plain manifests: `init` and the Forge's, `forgejo` or `gitea`.
   - `charts` makes an Application for each component: `argocd`, `cert-manager`, `cloudnative-pg`, `valkey-operator` and `forge-operator`. Each has two sources. One is the component's chart, from `oci://forgejo.<namespace>.svc/infra/<chart>`, pinned by the digest of the manifest pivot pushed and installed as a release named after the directory, with the directory's `values.yaml` as its values. The other is the directory itself, as the `$values` ref and for its kustomization. The digests are in signed commits, so pushing to the registry can't change what ArgoCD installs.

   From here on, git is the source of truth. The Applications sync automatically and self-heal, but don't prune; see [Sync policy](day-2.md#sync-policy).

   If a push fails, pivot exits non-zero and lists the commits the forge doesn't have ([#221](https://github.com/hyperspike/pivot/issues/221)). pivot doesn't resume a failed run ([#220](https://github.com/hyperspike/pivot/issues/220)); see [Re-running pivot](../TUTORIAL.md#re-running-pivot).

### Access boundaries

See [Security model](security-model.md) for the full picture, with a diagram.

- ArgoCD pulls `https://<--remote>/infra/infra`, the URL the forge's webhook reports, so a push refreshes the Applications that use it ([#230](https://github.com/hyperspike/pivot/issues/230)), and the charts in the `infra` org's registry in-cluster. It does both as `argocd`, which can only read code and packages.
- Every pivot Application is in the `pivot` AppProject. Its only sources are `infra` and the charts' repositories, and it allows only the namespaces and cluster-scoped kinds that pivot applied in steps 2–5.
- ArgoCD pulls each chart by the digest committed in `init/init.yaml`, so what it installs is the chart pivot checked, whoever can push to the registry.
- ArgoCD syncs only commits signed by pivot's bootstrap key, whose private half is gone once pivot exits, or by the forge's key, which never leaves the cluster. `main` changes only through pull requests that the forge merges and signs.
- Passwords come from `--password-file`, stdin, or `PIVOT_PASSWD`, never from a flag.
- People sign in to ArgoCD through the forge. Members of the `infra` org's `admin` team are ArgoCD admins, `readers` are read-only, and anyone else who signs in gets no access. ArgoCD's local `admin` account stays enabled as a break-glass login.

## Making changes after bootstrap

Changes go through pull requests in the forge. ArgoCD applies them once they're merged.

```bash
cd infra
git switch -c update-configuration
# edit, then
git commit -am "Update configuration"
pivot proxy &          # tunnels localhost:3000 to forgejo-0
pivot password         # the admin password, if it was generated
git push local update-configuration
# open a pull request at https://localhost:3000/infra/infra and merge it
```

See [Day 2](day-2.md) for details, including how to add an app and when Argo CD picks up a merge.

## Provisioning the hub ([#209](https://github.com/hyperspike/pivot/issues/209))

[crucible](https://github.com/hyperspike/crucible) provisions the hub from outside, since no cluster exists yet to run anything in. Then:

1. You run `pivot run --crucible` against the new cluster (steps 1–8 above). `--crucible` also installs crucible-operator from its signed chart, taking over the copy `crucible bootstrap` installed, issues the argocd-agent CA, `argocd/argocd-agent-ca`, from the pivot CA, and installs argocd-agent's principal for workload clusters to connect to at `--agent-host`.
2. You commit the hub's own cluster definition into the `infra` repo.
3. Argo CD on the hub manages the hub from git, like every other component, and crucible-operator reconciles the hub's cloud resources with the hub's own identity.

crucible's CLI isn't needed again after that. See crucible's [hub bootstrap](https://github.com/hyperspike/crucible/blob/main/docs/hub-bootstrap.md).

## Multi-cluster ([#209](https://github.com/hyperspike/pivot/issues/209))

![multi-cluster flow](multi-cluster.png)

> Source: [`multi-cluster.drawio`](multi-cluster.drawio). Re-export it the same way as the workflow diagram.

The hub from the section above is the control plane for workload clusters (spokes), using [argocd-agent](https://github.com/argoproj-labs/argocd-agent). pivot sets up the hub's side, and crucible the workload's. The two haven't been tried together on real clusters yet.

- **Pull-based.** Each spoke runs an argocd-agent *agent* that dials out to the *principal* on the hub over gRPC with mTLS. The hub needs no inbound access to spokes and holds no credentials for them.
- **The mTLS certificates come from the argocd-agent CA**, an intermediate of the pivot CA that `pivot run --crucible` issues. crucible-operator holds its key, not the pivot CA's, and gives each workload's agent its certificate when it bootstraps the cluster.
- **Each spoke reconciles locally** with its own Argo CD application-controller. Karpenter manages nodes where the provider supports it.
- **The hub keeps managing itself.** argocd-server on the hub shows every agent's Applications, but the hub's application-controller only looks at the `argocd` namespace, so it never reconciles a spoke's.
- **There are two kinds of workload cluster:**
  - managed services (EKS, GKE, AKS, DOKS);
  - self-managed control planes.

### Connecting a workload cluster

1. Run `pivot run --crucible --agent-host agents.example.com` on the hub.
2. Point that name at the principal's load balancer: `kubectl get service -n argocd argocd-agent-principal`.
3. Set `hub.principal: agents.example.com:443` in the workload's crucible `Cluster`, and bootstrap it as in crucible's [workload bootstrap](https://github.com/hyperspike/crucible/blob/main/docs/workload-bootstrap.md).
4. The agent connects, and the principal makes the Secret `argocd/cluster-<name>` for it. Its Applications appear in the hub's namespace `<name>`.

To change the host later, edit the `argocd-agent-principal-tls` Certificate in `infra/argocd-agent-principal/principal.yaml`.

### Workload clusters' git

A spoke's Argo CD reads git itself: argocd-agent doesn't carry it. Each spoke has a repo of its own in the hub's forge, `workloads/<cluster>`.

1. Bootstrap the hub with `--workload-git-host workloads.example.com`, and `--workload-allow-from` with the addresses the workload clusters and the hub connect from, if you know them.
2. Run `pivot workload add prod-use1` beside `infra/`. It commits the repo and its read-only user to a branch.
3. Push the branch and merge the pull request. forge-operator makes the repo, with a first commit, and writes the user's token to the Secret `workloads/prod-use1-git`.
4. Point the cluster's crucible `Seed` at them, in `spec.git`: `url` is the repo `pivot workload add` printed, `credentials` names the Secret `prod-use1-git`, and `ca` names the ConfigMap `workload-git-ca`, unless the host's certificate is publicly trusted. The `Seed` has to be in `workloads`, the namespace both are in. The seed writes Argo CD's repository Secret on the workload cluster and adds the CA to `argocd-tls-certs-cm`. Until both the Secret and the ConfigMap exist, the `Seed` stays `Pending` with reason `GitCredentials`, and no cluster is created. When either changes, the hub launches the seed again within 10 minutes, which also renews the agent's certificate. The seed makes no Application, so something on the workload cluster still has to sync the repo.

`workloads/` in `infra` is also the place for the cluster's crucible `Seed`, in the namespace `workloads`.

To take a cluster's access away, remove its directory and its line in `workloads/kustomization.yaml`, merge that, then delete its `User` from the hub: Argo CD doesn't prune.

### What to know

- **Versions move together.** The principal refuses an agent whose version isn't exactly its own, so upgrading it cuts off every workload cluster until its agent is upgraded too. They keep running and syncing from git meanwhile, but the hub doesn't hear from them.
- **The UI has no resource tree for a spoke's Applications**, only their status. That would need argocd-server to use the principal as its Redis.
- **A hub bootstrapped before pivot installed the principal doesn't get it from `pivot upgrade`**, which only upgrades components the repo already has. Generate the files with `pivot run --dry-run --crucible --agent-host ...` in another directory, then copy them into `infra` in a pull request: `argocd-agent-principal/`, its entries in `init/init.yaml`, and `server.extraArgs` in `argocd/values.yaml`. The chart has to be in the registry first, as in [By hand](upgrading.md#by-hand), and the `argocd-agent-jwt` Secret has to be created by hand, with `argocd-agentctl jwt create-key`.
- **Managed mode isn't set up.** Autonomous is crucible's default: Applications come from git on the spoke, and the hub observes.

Still open (tracked in #209):

- Serving that git over the agents' mTLS instead of exposing part of the forge ([#269](https://github.com/hyperspike/pivot/issues/269)).
- Where the kine datastore for self-managed spokes lives: an independent database, or one hosted on the hub.

## Logo credits

The diagrams embed each project's or vendor's own logo to identify it. The logos are trademarks of their respective projects and are used here only for identification. Sources:

- Kubernetes, Argo, cert-manager: [cncf/artwork](https://github.com/cncf/artwork)
- Forgejo: [forgejo/forgejo](https://codeberg.org/forgejo/forgejo/src/branch/forgejo/assets/logo.svg)
- forge-operator: [hyperspike/forge-operator](https://github.com/hyperspike/forge-operator/blob/main/docs/img/logo.svg)
- Valkey: [valkey-io/valkey-io.github.io](https://github.com/valkey-io/valkey-io.github.io/blob/main/static/img/Valkey-logo.svg)
- PostgreSQL: [Wikimedia Commons](https://commons.wikimedia.org/wiki/File:Postgresql_elephant.svg)
- Git: [git-scm.com](https://git-scm.com/downloads/logos)
- GitHub: [primer/octicons](https://github.com/primer/octicons) (`mark-github`)
- Karpenter: [aws/karpenter-provider-aws](https://github.com/aws/karpenter-provider-aws/blob/main/website/assets/icons/logo.svg)
- k3s, SQLite, Akamai (Linode), DigitalOcean: [simple-icons](https://github.com/simple-icons/simple-icons), coloured with each brand's colour
- EKS, GKE, AKS: draw.io's built-in AWS, Google Cloud and Azure architecture icon libraries

The SVGs are embedded in the `.drawio` files, and the EKS, GKE and AKS icons are draw.io built-in shapes, so no diagram depends on any external files.
