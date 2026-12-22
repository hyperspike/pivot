# Image Updater

`pivot run --image-updater` installs [Argo CD Image Updater](https://argocd-image-updater.readthedocs.io/en/stable/) ([#241](https://github.com/hyperspike/pivot/issues/241)). It watches the `infra` org's container registry in the forge. When an app's image has a new tag there, it commits the tag to `main` of `infra`, and Argo CD deploys it. With [Actions](actions.md) building the images, `git push` → image → deploy happens entirely inside the cluster.

It's off by default, because it gives a second identity write access to `infra`. See [Security](#security) before turning it on.

## What pivot sets up

| What | Where | Notes |
|---|---|---|
| Image Updater v1.5.1 | `argocd`, from `infra/argocd-image-updater/` | Its chart is pinned and its signature checked, like the other components. It's in Argo CD's namespace, as its `ImageUpdater`s and the Applications they name must be. |
| The `image-updater` bot | `forgejo/forgejo.yaml` | A forge bot that nobody can sign in as. It has two tokens: `registry` (`read:package`) and `git` (`write:repository`, limited to `infra/infra` on Forgejo). |
| The `image-updater` team | `forgejo/forgejo.yaml`, in the `infra` Org | Read access to the org's packages, and no access to its repos. Only the bot is in it. |
| Write access to `infra` | `forgejo/forgejo.yaml`, in the `infra` Repo | The bot is the repo's one collaborator, with `write`. |
| A push rule on `main` | `forgejo/forgejo.yaml`, in the `infra` Repo | `unprotectedFilePatterns: "**/.argocd-source-*.yaml"`: a push to `main` that changes only those files is allowed; anything else still needs a pull request. `protectedFilePatterns` excepts the directories of pivot's own Applications, such as `init/` and `argocd/`, where no push or merge may change them. |
| The bot's signing key | Secret `argocd/argocd-image-updater-signing-key`, and `configs.gpg` in `argocd/values.yaml` | pivot generates it. The private half is only in the Secret; the public half is trusted by Argo CD and listed in the `pivot` AppProject's `sourceIntegrity`. |
| The bot's tokens, for Image Updater | Secrets `argocd/argocd-image-updater-git` and `argocd/argocd-image-updater-registry` | Copies of what forge-operator writes to `image-updater-git-token` and `image-updater-registry-token` in the pivot namespace, in the shape Image Updater reads. Not committed. |

Image Updater reaches the registry at `--remote`, as the nodes pull from it. It verifies the registry's certificate against the pivot CA, or the public roots with ACME. It verifies the forge's certificate for git against the CA Argo CD trusts for the forge's host (`argocd-tls-certs-cm`).

## Updating an app's image

Image Updater does nothing until an `ImageUpdater` says which Applications' images to update. Add them to `infra/argocd-image-updater/imageupdaters.yaml`, which starts with an example commented out, through a pull request like any other change. Each one must be in the `argocd` namespace, which that directory's kustomization sets.

For an app added with `pivot app add shop`, whose image is `git.local.net/infra/shop`:

```yaml
apiVersion: argocd-image-updater.argoproj.io/v1alpha1
kind: ImageUpdater
metadata:
  name: shop
spec:
  writeBackConfig:
    method: git:secret:argocd/argocd-image-updater-git
    gitConfig:
      branch: main
  applicationRefs:
    - namePattern: shop
      images:
        - alias: shop
          imageName: git.local.net/infra/shop
          commonUpdateSettings:
            updateStrategy: semver
```

- **`method: git:secret:argocd/argocd-image-updater-git`** has it commit as the bot. Leave this as it is. With `argocd`, Image Updater's default, it would change the Application in the cluster instead, which the `init` and `apps` ApplicationSets put back.
- **`branch: main`.** The apps' Applications track `HEAD`, which isn't a branch Image Updater can push to.
- **No `writeBackTarget`.** Image Updater writes the tag to `shop/.argocd-source-shop.yaml`, which Argo CD reads as overrides for the `shop` Application. That's the only kind of file the push rule lets the bot change. `writeBackTarget: kustomization` would edit `shop/kustomization.yaml` instead, and the forge would refuse the push.
- **`updateStrategy`.** `semver` takes the highest version tag. For the [sample app](actions.md#a-sample-app), which tags each build with its commit, use `newest-build` with `allowTags: regexp:^[0-9a-f]{12}$`, and the Deployment's `imagePullPolicy` no longer needs to be `Always`.

The image's registry needs no `pullSecret`: Image Updater reads the forge's registry as the bot, which has its own read token. Pods still pull as the kubelet does, with the app's pull Secret.

Once the pull request is merged, see what Image Updater did with:

```bash
kubectl -n argocd logs deploy/argocd-image-updater-controller
kubectl -n argocd get imageupdaters
```

Each commit it makes is signed by the bot, so Argo CD syncs it like a merge. If `main`'s head is the bot's commit and an Application shows a `ComparisonError` about a signature, check that `configs.gpg` in `argocd/values.yaml` still has the bot's key.

## Security

Push access to `infra` is effectively cluster-admin ([#227](https://github.com/hyperspike/pivot/issues/227)), and the bot has some of it. What limits it:

- **It can change only apps' write-back files on `main`.** The forge refuses a push to `main` that changes any other file. The pattern is matched lower-cased, with `.` and `/` as separators, so `*` can't stand for a path or a dotted name: `**/.argocd-source-*.yaml` matches `shop/.argocd-source-shop.yaml`, and not `.argocd-source.yaml` or anything outside a directory.
- **Not in pivot's own directories.** A write-back file overrides its Application's Helm parameters, or its Kustomize images and patches. In `init/` it could patch the AppProject, and in `argocd/` Argo CD itself. So `protectedFilePatterns` lists `.argocd-source*.yaml` in the directory of every component pivot can install, and in `init/`, the forge's directory, `workloads/` and `gatekeeper-policies/`. The forge checks those first, so no push can change them, and a pull request that does can't be merged. That leaves the bot the Applications of the `apps` AppProject, which can only reach their own namespaces.
- **An app's write-back file is still a lot.** Whoever holds the bot's token can deploy any image, or any Kustomize patch, to any app, within that app's namespace. Treat the token as you would a deploy key for every app.
- **It can write other branches.** Branch protection covers `main`. The bot can push any branch and open pull requests, which still need an admin to merge.
- **It signs with a key of its own.** Argo CD syncs only a signed commit at the head of `main`. The bot's key is a second trusted signer next to the forge's. The private half is in `argocd-image-updater-signing-key`, so anyone who can read Secrets in `argocd` can sign as the bot. A commit signed that way still has to get past the push rule, unless it's pushed by someone who can push to `main` anyway.
- **Its ServiceAccount can patch Applications.** The chart's RBAC lets Image Updater patch every Application in `argocd`, which its `argocd` write-back method needs. pivot doesn't use that method, but the chart has no setting to drop it, so anyone who can run code as that ServiceAccount can change an Application until the ApplicationSet controller puts it back. Sources still have to be signed commits of `infra`.
- **It reads, but doesn't write, the registry.** Its registry token is `read:package`, and its team has no access to the org's repos. It isn't the `argocd` reader, and isn't an admin.
- **Anyone with write access can push write-back files.** The push rule isn't the bot's alone: it applies to everyone with write access to `infra`. Out of the box that's the bot and the `admin` team, who can merge anything anyway.

To revoke the bot's access, delete its tokens' Secrets, `image-updater-git-token` and `image-updater-registry-token` in the pivot namespace. forge-operator revokes the tokens and mints new ones, which Image Updater won't have until you copy them into its Secrets again (see [Rotating the tokens](#rotating-the-tokens)). To remove the bot for good, see [Turning it off](#turning-it-off).

## Rotating the tokens

pivot copies the bot's tokens into Image Updater's Secrets once, during `pivot run`. If forge-operator replaces a token, Image Updater keeps the old one until you copy the new one over:

```bash
ns=pivot   # the pivot namespace
tok=$(kubectl -n $ns get secret image-updater-git-token -o jsonpath='{.data.token}' | base64 -d)
kubectl -n argocd patch secret argocd-image-updater-git --type merge -p "{\"stringData\":{\"password\":\"$tok\"}}"
tok=$(kubectl -n $ns get secret image-updater-registry-token -o jsonpath='{.data.token}' | base64 -d)
kubectl -n argocd patch secret argocd-image-updater-registry --type merge -p "{\"stringData\":{\"creds\":\"image-updater:$tok\"}}"
```

Image Updater reads the registry's credentials again within the hour (`credsexpire`), and the git ones on its next commit.

## Rotating the signing key

The key has no expiry. To replace it, generate a new one with no passphrase, put the armored private key in `argocd-image-updater-signing-key` under `private.asc`, and, through a pull request, add its public key to `configs.gpg.keys` in `argocd/values.yaml`, its ID to the `sourceIntegrity` keys of the `pivot` and `apps` AppProjects, and its ID as `config.git.commit-signing-key` in `argocd-image-updater/values.yaml`. Restart the Deployment once the pull request is merged. Leave the old key trusted until no commit at the head of `main` is signed with it.

## Turning it off

Through a pull request:

1. Remove `argocd-image-updater` from the `charts` ApplicationSet in `init/init.yaml`, and delete the `argocd-image-updater/` directory. Argo CD doesn't prune, so delete the Application and the `argocd-image-updater` Deployment by hand once it's merged (see [Sync policy](day-2.md#sync-policy)).
2. In `forgejo/forgejo.yaml`, remove the `image-updater` User, the `image-updater` team from the `infra` Org, and the `collaborators`, `unprotectedFilePatterns` and `protectedFilePatterns` from the `infra` Repo. forge-operator then removes the bot's access.
3. Leave the bot's key in `configs.gpg` and `sourceIntegrity` while commits it signed are still at the head of `main`.

Then delete the three Secrets in `argocd`. `pivot uninstall` removes all of it with the rest.
