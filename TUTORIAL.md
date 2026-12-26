# Pivot Tutorial

Pivot is a tool designed to take a Kubernetes cluster from a bare state to a fully GitOps-managed environment in a single command. It bootstraps **Forgejo** (for git hosting; or Gitea, with `--forge gitea`) and **ArgoCD** (for continuous deployment), creating a self-hosted, self-managed infrastructure.

This tutorial will guide you through installing Pivot, bootstrapping your cluster, and making changes using a GitOps workflow.

## Prerequisites

Before you begin, ensure you have the following:

*   A Kubernetes cluster (e.g., Minikube, Kind, or a cloud provider cluster).
*   `kubectl` installed and configured to access your cluster.
*   `git` installed on your local machine.

The cluster also needs a default StorageClass, a Gateway API implementation (or an ingress controller, with `--expose ingress`), outbound internet access, and DNS for `--remote` that resolves from inside the cluster. See [Prerequisites](docs/prerequisites.md) for the full list.

## 1. Installation

You can install `pivot` using one of the following methods.

### Option A: Download Binary (Recommended)

1.  Visit the [Releases page](https://github.com/hyperspike/pivot/releases) of the Pivot repository.
2.  Download the binary appropriate for your operating system (Linux, macOS) and architecture (amd64, arm64).
3.  Make the binary executable:
    ```bash
    chmod +x pivot
    ```
4.  Move it to a directory in your system's `PATH` (e.g., `/usr/local/bin`):
    ```bash
    sudo mv pivot /usr/local/bin/
    ```

### Option B: Install via Go

If you have Go installed (1.27+), you can build and install it from a clone:

```bash
git clone https://github.com/hyperspike/pivot.git
cd pivot
go install ./cmd/pivot
```
*Note: Ensure `$GOPATH/bin` is in your system's `PATH`.*

### Option C: Build from Source

1.  Clone the repository:
    ```bash
    git clone https://github.com/hyperspike/pivot.git
    cd pivot
    ```
2.  Build the binary using the Makefile:
    ```bash
    make build
    ```
    Or to build for multiple platforms:
    ```bash
    make cli
    ```
3.  The `pivot` binary will be created in the current directory.

## 2. Start Pivoting

Once installed, you can start the bootstrapping process.

1.  **Verify Context**: Ensure your `kubectl` context is set to the target cluster.
    ```bash
    kubectl config current-context
    ```

2.  **Check the cluster**: `pivot check --pre` tests the [prerequisites](docs/prerequisites.md#checking-first) without changing anything. Fix whatever it marks `FAIL` before going on.
    ```bash
    pivot check --pre
    ```

3.  **Run Pivot**: Execute the run command to start bootstrapping.
    ```bash
    pivot run
    ```

    **What happens next?**
    *   **Repo Generation**: Pivot creates a local directory named `infra`. This is a git repository containing Kubernetes manifests for the forge, ArgoCD, Cert-Manager, and other components.
    *   **Apply Manifests**: It applies these manifests to your cluster.
    *   **Push to the forge**: It pushes the `infra` repository to the newly created forge running inside your cluster.
    *   **ArgoCD Sync**: It wires up ArgoCD to watch this repository.

    **Useful Flags:**
    *   `--forge string`: The forge to run, `forgejo` (default) or `gitea`. See [Forgejo or Gitea](README.md#forgejo-or-gitea).
    *   `-n, --namespace string`: Namespace for the forge and pivot's secrets (default "pivot").
    *   `--password-file string`: Read the forge `pivot` user's password from a file, or `-` for stdin (or set `PIVOT_PASSWD`). If not set, one is generated.
    *   `-u, --user string`: Remote user the `infra` repository is pushed as (default "pivot"). `pivot password` takes the same flag.
    *   `-r, --remote string`: Set the remote repository domain (default "git.local.net").
    *   `--argocd-host string`: Host Argo CD is served at, for SSO through the forge (default "argocd.local.net").
    *   `--profile string`: How much to run: `cutdown` (default), which fits a small cluster such as single-node k3s, `standard`, which gives the forge's database a replica, or `ha`. See [Profiles](README.md#profiles).
    *   `-c, --context string`: Use an explicit Kubernetes context (env `PIVOT_CONTEXT`) instead of the current one. A global flag: `pivot proxy` and `pivot password` honor it too.
    *   `--progress`: Show each step as it runs and how long it took, one line each, instead of the log, which goes to `--log-file` (default `pivot-run.log`, appended to). Warnings and errors still show. Good for watching a run, or showing one live.
    *   `-d, --dry-run`: Generate `infra/` locally without touching the cluster. It still pulls the charts and commits. Delete `infra/` before the real run. See [What `--dry-run` does](docs/prerequisites.md#what---dry-run-does).
    *   `--argocd-version`, `--cert-manager-version`, `--valkey-operator-version`, `--cnpg-version`, `--forge-operator-version`: The release of each component to install. pivot installs components from Helm charts it pins, so only the release this pivot pins is accepted; anything else stops the run. See [Component versions](README.md#component-versions).

### Re-running pivot

`pivot run` is a one-shot bootstrap. It doesn't resume a run that failed partway, and it doesn't reconcile a cluster it has already bootstrapped. If `./infra` already exists, it exits with an error before it changes anything. That includes an `infra/` left by `pivot run --dry-run`, so delete it before the real run.

If a run fails before it creates anything in the cluster (for example, while downloading manifests), delete `infra/` and run it again:

```bash
rm -rf infra
pivot run
```

If a run fails after it has started applying manifests, start over on a fresh cluster. pivot creates objects and leaves alone most that already exist, so a second run against the same cluster would keep the first run's CA, Secrets and forge password while `infra/` holds new ones. The exceptions are the `Forge` and the `infra` `Repo`: an existing one may lack the commit signing or branch protection the run depends on, so pivot stops with an error that names it. For a local `kind` cluster:

```bash
rm -rf infra
kind delete cluster && kind create cluster
pivot run
```

On a cluster you can't recreate, run `pivot uninstall`, which finds what `pivot run` applied even before Argo CD tracks it, then `rm -rf infra`; see [Teardown](docs/teardown.md). `--remove-repo` won't remove an `infra/` that never reached the forge.

If only the final push fails, the cluster is fine but Argo CD can't sync `init/` until it reaches the forge. pivot exits non-zero and lists the commits the forge doesn't have. Push them by hand, with `pivot proxy` running and the password from `pivot password` (see [Steps 3 to 5](#step-3-open-proxy) below):

```bash
git -C infra push local main
```

This works even though `main` is protected: pivot's user may push to it until Argo CD first syncs `forgejo/`, and pivot signed those commits when it made them.

## 3. Post-Installation: Making Changes

After `pivot run` completes, your cluster's state is defined by the `infra` git repository. To make changes (like adding applications or modifying configurations), you must follow a GitOps workflow.

### Step 1: Edit Configuration
Navigate to the generated `infra` directory and make your changes.

```bash
cd infra
# Example: Edit the forge's configuration
vim forgejo/forgejo.yaml
```

### Step 2: Commit Changes
Commit your changes to a new branch of the local git repository.

```bash
git switch -c update-forge
git add .
git commit -m "Update the forge configuration"
```

### Step 3: Open Proxy
Since your forge is running inside the cluster and might not be exposed externally yet, you need to use `pivot` to open a tunnel.

Open a **new terminal window** and run:
```bash
pivot proxy
```
*Leave this command running.*

### Step 4: Authenticate
If you didn't manually set a password during the run step, retrieve the generated password:

```bash
pivot password    # add -u <user> / -n <namespace> if you changed them
```
*Copy the output password.*

### Step 5: Push Changes
Push your branch to the `local` remote (which is tunneled to your cluster via the proxy).

```bash
git push local update-forge
```
*   **Username**: `pivot` (or the user you specified with `-u`)
*   **Password**: The password from Step 4.

### Step 6: Merge a Pull Request
Open `https://localhost:3000/infra/infra` in a browser, sign in with the same user and password, and open a pull request from your branch into `main`. Merge it with **Create merge commit** or **Squash**; the forge doesn't offer rebase or fast-forward merges for this repo.

The forge signs the commit it makes when it merges, and ArgoCD syncs it to your cluster.

Why a pull request? `main` doesn't accept pushes, and ArgoCD only syncs a commit at the head of `main` if it's signed by a key it trusts: pivot's bootstrap key, which only signed the commits `pivot run` made, and the forge's. Your own commits on the branch don't need to be signed, since ArgoCD only checks the merge commit. Edits made in the forge's web editor are signed by the forge too.

### Trusting your own signing key

To have ArgoCD sync commits you sign yourself, for example to push to `main` in an emergency, trust your key and allow yourself to push. Make the change through a pull request, as above:

1.  Export your public key and note its 16-digit key ID:
    ```bash
    gpg --list-keys --keyid-format long you@example.com   # the ID follows "ed25519/" or "rsa4096/"
    gpg --armor --export <KEY_ID>
    ```
2.  Add it to `argocd/values.yaml`, under `configs.gpg.keys`, keyed by its ID:
    ```yaml
    configs:
      gpg:
        keys:
          <KEY_ID>: |
            -----BEGIN PGP PUBLIC KEY BLOCK-----
            ...
    ```
3.  Add the ID to the `keys` of the `pivot` AppProject's `sourceIntegrity` policy in `init/init.yaml`. If your key has a signing subkey (`gpg --list-keys --keyid-format long` shows a `sub` line marked `[S]`), git signs with that subkey, so add its ID too.
4.  To push to `main` directly, edit the `infra` `Repo` in `forgejo/forgejo.yaml`: under `branchProtections`, set `enablePush: true` and list your forge user in `pushAllowlistUsers`.

Once ArgoCD has synced the merge, it syncs commits signed with your key. Commits pushed to `main` unsigned, or signed with a key ArgoCD doesn't trust, aren't synced.

## 4. Your first app

With runners (`pivot run --actions`), `pivot app add --sample` makes an app that goes from a push to a deploy:

```bash
pivot app add hello --sample
pivot commit -b app-hello    # pushes the branch, and prints the pull request's URL
```

Merge the pull request. Once Argo CD has synced it, push the app's source, which `--sample` wrote to `hello/`:

```bash
pivot proxy &
git -C hello push local main
```

The push runs the repo's workflow on the forge's runners. It builds the image and pushes it to the forge's registry, and Argo CD's Deployment of it starts once the image is there. The nodes have to be able to pull from the registry first; on the local development cluster, run `make minikube-registry`. See [Actions](docs/actions.md#a-sample-app) for what it sets up, and for how a change to `hello/index.html` gets deployed.

## Troubleshooting

*   **View Help**:
    ```bash
    pivot --help
    pivot run --help
    ```
*   **Check the bootstrap**: `pivot check` reports the pivot CA, the Forge, the OAuthApps, whether Argo CD's repo server has imported the keys it trusts, and each Argo CD Application's sync and health status, with Argo CD's reason when an Application isn't synced. See [Checking a bootstrap](docs/day-2.md#checking-a-bootstrap).
    ```bash
    pivot check
    ```
*   **Check Pods**: If something fails, check the status of the pods in the `pivot` namespace.
    ```bash
    kubectl -n pivot get pods
    ```
*   **An Application shows a `ComparisonError` about a signature**: the commit at the head of `main` isn't signed by a key ArgoCD trusts, so ArgoCD won't sync it. Merge through a pull request (see [Step 6](#step-6-merge-a-pull-request)), or [trust your key](#trusting-your-own-signing-key). To see who signed the head commit:
    ```bash
    git -C infra fetch local && git -C infra log --show-signature -1 local/main
    ```
    `pivot run` waits for ArgoCD to load the forge's key before it finishes. If it warned that it hadn't, run `pivot check`; if that says the repo server still lacks a key, restart it with `kubectl -n argocd rollout restart deployment argocd-repo-server`.
*   **`pivot run` can't fetch the forge's signing key**: check the Forge's `SigningReady` condition. pivot gives up at once if the forge refuses the request or serves a key it can't read, and otherwise keeps trying for about 3 minutes.
    ```bash
    kubectl -n pivot get forge forgejo -o jsonpath='{.status.conditions[?(@.type=="SigningReady")]}'
    ```
*   **Every merge shows a signature `ComparisonError` after the forge's signing key changed**: see [If the forge's signing key changes](#if-the-forges-signing-key-changes).
*   **Logs**: View logs of specific pods for debugging.
    ```bash
    kubectl logs <pod-name> -n pivot
    ```

<a id="if-giteas-signing-key-changes"></a>

### If the forge's signing key changes

If forge-operator generates a new signing key, for example because the Forge was recreated or its signing Secret was deleted, ArgoCD won't trust anything the forge signs from then on. A pull request can't fix that, because the forge signs its merge with the new key, and pivot's bootstrap key can't sign anything once `pivot run` has exited. Trust the new key in the cluster by hand, then commit the same change so ArgoCD doesn't revert it:

1.  With `pivot proxy` running, fetch the forge's public key and note its IDs:
    ```bash
    kubectl -n cert-manager get secret pivot-ca -o jsonpath='{.data.ca\.crt}' | base64 -d > pivot-ca.crt
    curl --cacert pivot-ca.crt -o forge.asc https://localhost:3000/api/v1/signing-key.gpg
    gpg --show-keys --keyid-format long forge.asc
    ```
    The key's ID follows `ed25519/` (or `rsa4096/`) on the `pub` line; a signing subkey's follows it on a `sub` line marked `[S]`.
2.  Add the key to ArgoCD's keyring, keyed by the `pub` ID, and add each ID (the `pub` one, and any `[S]` subkey's) to the `pivot` AppProject:
    ```bash
    kubectl -n argocd patch configmap argocd-gpg-keys-cm --type merge \
      -p "$(jq -n --rawfile key forge.asc '{data: {"<PUB_ID>": $key}}')"
    kubectl -n argocd patch appproject pivot --type json \
      -p '[{"op": "add", "path": "/spec/sourceIntegrity/git/policies/0/gpg/keys/-", "value": "<ID>"}]'
    ```
3.  Make the same change in the repo through a pull request: the key under `configs.gpg.keys` in `argocd/values.yaml` and the IDs in `init/init.yaml`, as in [Trusting your own signing key](#trusting-your-own-signing-key). You can drop the old key's entries in the same pull request. The forge signs the merge with the new key, which ArgoCD now trusts.
