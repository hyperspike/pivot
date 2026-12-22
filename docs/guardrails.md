# Guardrails: policy and notifications

Two optional guardrails on what a merge to `infra` can do, both off by default ([#240](https://github.com/hyperspike/pivot/issues/240)):

- [`--gatekeeper`](#policy-with-opa-gatekeeper) installs [OPA Gatekeeper](https://open-policy-agent.github.io/gatekeeper/) with a few baseline Pod policies, which only warn to start with.
- [`--notify`](#notifications) has Argo CD Notifications report Applications whose sync fails or whose health degrades.

Neither replaces the [security model](security-model.md). Push access to `infra` is still cluster-admin: a merge can change or delete the policies as easily as anything else. What they add is a second look at what's deployed, and word when something goes wrong.

## Policy with OPA Gatekeeper

```bash
pivot run --gatekeeper
```

### What pivot sets up

| Where | What |
|---|---|
| `gatekeeper/` | Gatekeeper's chart, in `gatekeeper-system`: one controller, and the audit. Mutation and external data are off. |
| `gatekeeper-policies/` | ConstraintTemplates, and `constraints.yaml`, a constraint for each. The `init` ApplicationSet syncs it as the `gatekeeper-policies` Application. |
| `init/init.yaml` | The `pivot` AppProject allows `ConstraintTemplate` and each constraint's kind. |

`gatekeeper-system` is labelled `admission.gatekeeper.sh/ignore`, so Gatekeeper's webhook leaves its own namespace alone, and Pod Security `restricted`. The chart's hook Jobs, which would otherwise label it, are off: Argo CD would run them on every sync.

Gatekeeper's chart is in a classic Helm repository, not an OCI registry, and it isn't signed. pivot downloads the archive and checks it against the digest it pins, like the charts it checks by their cosign signatures, and pushes it to the forge's registry like the others. See [`internal/chart/keys`](../internal/chart/keys/README.md) for how a new release is checked before it's pinned.

### The policies

| Constraint | Kind | Warns about a Pod that |
|---|---|---|
| `pivot-privileged-container` | `K8sPSPPrivilegedContainer` | runs a privileged container |
| `pivot-privilege-escalation` | `K8sPSPAllowPrivilegeEscalationContainer` | doesn't set `allowPrivilegeEscalation: false` |
| `pivot-host-namespace` | `K8sPSPHostNamespace` | shares the host's PID or IPC namespace |
| `pivot-host-network` | `K8sPSPHostNetworkingPorts` | uses the host's network |
| `pivot-memory-limits` | `PivotContainerLimits` | has a container or init container with no memory limit |

The first four are copied from the [Gatekeeper library](https://github.com/open-policy-agent/gatekeeper-library); the last is pivot's, since the library's `K8sContainerLimits` has no CEL. Every template is written in CEL, so Gatekeeper generates a ValidatingAdmissionPolicy from it and the API server checks it itself, without a call to Gatekeeper's webhook. Each constraint matches Pods in every namespace but Kubernetes' own (`kube-system`, `kube-public`, `kube-node-lease`).

Each one only warns (`enforcementAction: warn`). A Pod that breaks it is still admitted. Whoever created it gets a warning, which for a Deployment's Pods is the ReplicaSet controller, so you won't see it in `kubectl`. Gatekeeper's audit checks every Pod each minute and lists what it finds on the constraint:

```bash
kubectl get constraints
kubectl get k8spspprivilegedcontainer pivot-privileged-container -o jsonpath='{.status.totalViolations}{"\n"}{range .status.violations[*]}{.namespace}/{.name}: {.message}{"\n"}{end}'
```

Expect some from the start: some of the charts pivot installs set no memory limits. Look through them before you make any constraint deny.

### Changing them

Everything is in `infra/gatekeeper-policies/`, and changes through a pull request like the rest of `infra`.

- **To refuse what breaks a constraint**, set its `enforcementAction` to `deny`. Fix the Pods it lists first, or they won't be recreated once they're gone.
- **To exempt a namespace**, add it to the constraint's `match.excludedNamespaces`. An image can be exempt too, with `parameters.exemptImages` on the library's four.
- **To add a policy**, add its ConstraintTemplate and a constraint, and list both files in the directory's `kustomization.yaml`. Give the constraint the two annotations the others have: Gatekeeper makes the constraint's kind from the template, so Argo CD applies constraints in a later sync wave and doesn't dry-run them before their kind exists. Then add the new kind to the `pivot` AppProject's `clusterResourceWhitelist` in `init/init.yaml`, in the same pull request:

  ```yaml
  - group: constraints.gatekeeper.sh
    kind: K8sRequiredLabels
  ```

  Otherwise Argo CD refuses to sync it.

Write templates in CEL (`K8sNativeValidation`), and prefer library templates that have a CEL version. Use Rego only for a policy that has to look up other objects or external data, which CEL can't. A Rego-only template is checked by Gatekeeper's webhook, which fails open (`failurePolicy: Ignore`): while Gatekeeper is down, nothing is checked against it.

Only list namespaced kinds in a constraint that should only see namespaced objects. The policies Gatekeeper generates ignore `spec.match.scope` ([open-policy-agent/gatekeeper#4960](https://github.com/open-policy-agent/gatekeeper/issues/4960)), so a constraint with `scope: Namespaced` that lists a cluster-scoped kind is applied to it too.

### What it doesn't do

- **It doesn't restrict cluster-scoped changes by directory.** Gatekeeper sees the object, not the directory in `infra` it came from. The AppProjects already decide that: the `pivot` one allows only the cluster-scoped kinds pivot applied, and the `apps` one none but `Namespace`. See [Adding an app](day-2.md#adding-an-app).
- **It doesn't stop a merge that removes it.** Argo CD syncs whatever reaches `main`. Branch protection and review are what guard that; see [Who can change the cluster](security-model.md#who-can-change-the-cluster).
- **It doesn't check what's already running** until the audit's next pass, and never evicts anything.

## Notifications

```bash
pivot run --notify slack --notify-to platform-alerts --notify-credentials-file slack.env
```

Argo CD's notifications controller, which its chart already runs, gets two triggers, and a subscription of every Application to both:

| Trigger | When |
|---|---|
| `on-sync-failed` | A sync's operation ends in `Error` or `Failed`. |
| `on-health-degraded` | The Application's health is `Degraded`. |

Each message names the Application and links to it in Argo CD, at `https://<--argocd-host>/`.

### Services

`--notify-credentials-file` is a file of `KEY=value` lines, read once by `pivot run`. Lines starting with `#` are skipped.

| `--notify` | `--notify-to` | The file |
|---|---|---|
| `webhook` | none | `WEBHOOK_URL`, and optionally `WEBHOOK_AUTHORIZATION`, sent as the `Authorization` header. Each notification is a JSON `POST`: `{"app", "namespace", "event", "detail", "url"}`, where `event` is `sync-failed` or `health-degraded`. |
| `slack` | the channel | `SLACK_TOKEN`, a bot token with `chat:write`. Invite the bot to the channel. |
| `email` | the address | `EMAIL_HOST`, `EMAIL_PORT` and `EMAIL_FROM`, and `EMAIL_USERNAME` and `EMAIL_PASSWORD` if the server needs them |

The secrets go in the `argocd-notifications-secret` Secret in `argocd`, which pivot creates and doesn't commit: the webhook's URL and `Authorization` header, the Slack token, the email username and password. `argocd/values.yaml` refers to them as `$webhook-url`, `$slack-token` and so on. The email server's host, port and from address aren't secret, and are committed: Argo CD Notifications puts a Secret's value only where a string goes, and the port is a number.

### Changing them

The service, triggers, templates and subscription are under `notifications` in `argocd/values.yaml`. Change them through a pull request. See Argo CD's [notifications docs](https://argo-cd.readthedocs.io/en/stable/operator-manual/notifications/) for other services and triggers. An Application can subscribe on its own, with an annotation such as `notifications.argoproj.io/subscribe.on-sync-failed.slack: other-channel`.

To change a credential, change the Secret; Argo CD's chart doesn't manage it once `notifications.secret.create` is `false`:

```bash
kubectl -n argocd patch secret argocd-notifications-secret -p '{"stringData":{"slack-token":"xoxb-..."}}'
```

## Adding them to an existing repo

`pivot run` is a one-shot, and `pivot upgrade` doesn't add components. To add either guardrail to a repo bootstrapped without it, run a dry run with the flag in another directory (`pivot run --dry-run --gatekeeper`), and copy what it adds through a pull request:

- **Gatekeeper:** the `gatekeeper/` and `gatekeeper-policies/` directories; Gatekeeper's element of the `charts` ApplicationSet and `gatekeeper-policies`' of the `init` one; and, in the `pivot` AppProject, the `gatekeeper-system` destination, the `oci://<forge>/infra/gatekeeper` source, and the cluster-scoped kinds. Push the chart to the forge's registry first, and pin the digest `helm push` prints, as in [Upgrading a component by hand](upgrading.md#by-hand).
- **Notifications:** the `notifications` section of `argocd/values.yaml`. Create `argocd-notifications-secret` with `kubectl` before you merge, since the chart then stops making it.

## Removing them

`pivot uninstall` removes Gatekeeper first, its policies and the constraints' CRDs with it, so its webhook and policies are gone before the rest. To remove it and keep pivot, delete Gatekeeper's elements from the `charts` and `init` ApplicationSets through a pull request; pivot never prunes, so then delete the `gatekeeper-system` namespace, the ConstraintTemplates and Gatekeeper's CRDs yourself.

To stop notifications, remove the subscription from `argocd/values.yaml`.
