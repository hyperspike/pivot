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

## The nodes

A job can push an image to the forge's registry as `<--remote>/infra/<image>`, which names it the way a cluster pulls it. But the kubelets pull images, not pods, so each node needs to:

1. resolve `--remote`, and
2. trust the certificate the forge's ingress serves for it.

pivot doesn't change nodes. With `--acme-email` and public DNS for `--remote`, both are true already ([DNS and TLS](dns-and-tls.md)). With the pivot CA, add it to each node's container runtime for `--remote`: for CRI-O, `/etc/containers/certs.d/<remote>/ca.crt`; for containerd, a `hosts.toml` in `/etc/containerd/certs.d/<remote>/`. Read the CA with:

```bash
kubectl get secret -n cert-manager pivot-ca -o jsonpath='{.data.ca\.crt}' | base64 -d
```

On the [local development cluster](README.md#local-development-cluster), `make minikube-registry` does both for every node, once `pivot run` is done. It points `--remote` at the ingress controller in each node's `/etc/hosts`, and puts the pivot CA in CRI-O's `certs.d`. Run it again after the nodes restart.

## Removing them

Delete the `Runner` from `<forge>/<forge>.yaml` in a pull request. forge-operator removes the runners' registrations from the forge before it deletes them. `pivot uninstall` deletes the `Runner` with the forge's other objects.
