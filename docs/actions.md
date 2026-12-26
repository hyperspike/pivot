# Actions: CI in the forge

`pivot run --actions` runs Actions runners for the repositories of the `infra` org, so a push to one of them can build and test it and push an image to the forge's registry ([#239](https://github.com/hyperspike/pivot/issues/239)). It's off by default.

```bash
pivot run --actions
```

## What pivot sets up

| Where | What |
|---|---|
| `<forge>/<forge>.yaml` | A forge-operator `Runner`, `runner`, in the forge's namespace, registered in the `infra` org. |

forge-operator runs the runners as a StatefulSet, one pod with its own volume, which registers with the forge the first time it starts. Workflows pick them with `runs-on: ubuntu-latest`, and run in the `docker.gitea.com/runner-images:ubuntu-latest` image, which has the Docker CLI. Forgejo and Gitea both run them; Actions is on by default in both.

The `Runner` is in the forge's directory, so it changes like the rest of `infra`: through a pull request. See forge-operator's [runner docs](https://github.com/hyperspike/forge-operator/blob/main/docs/resources/runners.md) for its other settings, such as `replicas`, more `labels`, or `config.capacity`.

## How jobs run

Each runner pod runs a Docker daemon, and each job runs in that daemon's containers. The pod is not privileged: it runs in its own user namespace (`hostUsers: false`), and the daemon is root only in there, which on the node is an unprivileged user. A job that escapes its container gets no further than that.

The price is that job containers can't set their own resource limits or run `--privileged`: the pod's limits cover all of them.

Jobs trust the pivot CA, so `actions/checkout` and `git` reach the forge in-cluster, and so does the Docker daemon, for the forge's registry. forge-operator sets that up; see *TLS in jobs* and *The forge's registry* in its runner docs.

## Requirements

User namespaces need all of:

- **Kubernetes 1.33 or later.** `pivot run --actions` checks this and stops if it's older.
- **Linux 6.3 or later** on the nodes, for idmapped mounts of the pod's volumes.
- **CRI-O 1.25 or later, or containerd 2.0 or later.**

pivot can't check the nodes' kernel or runtime. If they fall short, the runner pod doesn't start, and its events say why:

```bash
kubectl describe pod -n pivot runner-0
```

The runner pod needs unconfined seccomp and AppArmor profiles, and an unmasked `/proc`, inside its user namespace. pivot doesn't label its namespace with a Pod Security level, so that's allowed. With [`--gatekeeper`](guardrails.md), expect the runner on the audit's lists, since its policies only warn.

## The registry's Ingress

This is for `--expose ingress`; the annotation doesn't apply to the Gateway. ingress-nginx refuses a request body over 1 MB by default, and most image layers are bigger, so `pivot run` lifts the limit on the forge's Ingress with `nginx.ingress.kubernetes.io/proxy-body-size: "0"`. The forge limits packages' sizes itself. An `infra` repo bootstrapped before this needs the same annotation on the `Forge` in `<forge>/<forge>.yaml`, through a pull request:

```yaml
spec:
  ingress:
    annotations:
      nginx.ingress.kubernetes.io/proxy-body-size: "0"
```

Without it, `docker push` fails on the first large layer with `unexpected status from PUT request ... 413`. Other ingress controllers ignore the annotation and have limits of their own.

## The nodes

A job can push an image to the forge's registry as `<--remote>/infra/<image>`, which names it the way a cluster pulls it. But the kubelets pull images, not pods, so each node needs to:

1. resolve `--remote`, and
2. trust the certificate the Gateway, or the ingress controller, serves for it.

pivot doesn't change nodes. With `--acme-email` and public DNS for `--remote`, both are true already ([DNS and TLS](dns-and-tls.md)). With the pivot CA, add it to each node's container runtime for `--remote`: for CRI-O, `/etc/containers/certs.d/<remote>/ca.crt`; for containerd, a `hosts.toml` in `/etc/containerd/certs.d/<remote>/`. Read the CA with:

```bash
kubectl get secret -n cert-manager pivot-ca -o jsonpath='{.data.ca\.crt}' | base64 -d
```

On the [local development cluster](README.md#local-development-cluster), `make minikube-registry` does both for every node, once `pivot run` is done. It points `--remote` at the Gateway's Service (or with `--expose ingress` the ingress controller's) in each node's `/etc/hosts`, and puts the pivot CA in CRI-O's `certs.d`. Run it again after the nodes restart.

## A sample app

`pivot app add --sample` scaffolds an app that shows the whole loop: a push builds an image on the runners, pushes it to the forge's registry, and Argo CD runs it.

```bash
pivot app add hello --sample
```

It does what `pivot app add` does ([Day 2](day-2.md#adding-an-app)), and on the same branch also commits:

| Where | What |
|---|---|
| `hello/` | A Deployment of `<--remote>/infra/hello:main`, pulled with the `registry` Secret, and a Service on port 80. |
| `<forge>/hello-repo.yaml` | A bot, `hello-ci`, with a `write:package` token, and the app's source repo, `infra/hello`, which has the token as the Actions secret `REGISTRY_TOKEN`, and `REGISTRY`, `REGISTRY_USER` and `IMAGE` as variables. |
| `<forge>/<forge>.yaml` | `hello-ci` in the `infra` org's `packagers` team, added the first time, which may push packages and do nothing else. |

The source goes to `hello/` in the current directory (`--source-dir` to put it elsewhere), as a git repo with the remote `local`. It has an nginx page, its `Dockerfile`, and a workflow, `.forgejo/workflows/build.yaml` (`.gitea/workflows` on Gitea), that builds the image on every push to `main`. The workflow pushes it tagged `main` and with the commit's ID.

On the cluster, besides the `apps` AppProject's credentials, it makes the app's namespace and gives it the `registry` Secret. That Secret lets the kubelet pull the image as `argocd`, the read-only user Argo CD pulls `infra` as, which can read the org's packages and code but not change them. It isn't in git, since it holds the reader's password.

A job's automatic token can't push to the forge's registry, so the workflow pushes as the bot. The bot is a restricted user, so it sees only the `packagers` team, and its token can only write packages. Like any Actions secret, though, the token is there for every workflow in `infra/hello`. Anyone who can push a workflow to that repo can push images to the org's registry, including over the image the app runs.

Once the pull request is merged and Argo CD has synced the forge's directory, the repo exists. Push the source:

```bash
pivot proxy &
git -C hello push local main
```

The run shows up under **Actions** in `https://localhost:3000/infra/hello`. Until it has pushed the image, the app's pod can't pull it. Kubernetes retries, and the pod starts once the image is there, provided the nodes can pull from the registry ([The nodes](#the-nodes)).

The Deployment runs `:main` with `imagePullPolicy: Always`, so a later build runs once the pod restarts:

```bash
kubectl rollout restart -n hello deployment/hello
```

To deploy a particular build instead, set the image to its commit's tag in `hello/deployment.yaml`, through a pull request. [#241](https://github.com/hyperspike/pivot/issues/241) will have Argo CD Image Updater make that change itself.

## Removing them

Delete the `Runner` from `<forge>/<forge>.yaml` in a pull request. forge-operator removes the runners' registrations from the forge before it deletes them. `pivot uninstall` deletes the `Runner` with the forge's other objects.
