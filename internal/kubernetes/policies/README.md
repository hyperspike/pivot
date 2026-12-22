# Gatekeeper policies

The policies `pivot run --gatekeeper` commits to `infra/gatekeeper-policies/`: ConstraintTemplates, and the constraints in `constraints.yaml` that use them. See [Guardrails](../../../docs/guardrails.md).

Templates are CEL (`K8sNativeValidation`), so Gatekeeper generates a ValidatingAdmissionPolicy for each and the API server enforces them itself. A template that also carries Rego keeps it for older Gatekeepers; Gatekeeper uses the CEL. Write a new one in CEL, and use Rego only for a policy that has to look up other objects or external data.

| File | Kind | From |
|---|---|---|
| `k8spspprivilegedcontainer.yaml` | `K8sPSPPrivilegedContainer` | library 1.1.3, `pod-security-policy/privileged-containers` |
| `k8spspallowprivilegeescalationcontainer.yaml` | `K8sPSPAllowPrivilegeEscalationContainer` | library 1.1.1, `pod-security-policy/allow-privilege-escalation` |
| `k8spsphostnamespace.yaml` | `K8sPSPHostNamespace` | library 1.1.1, `pod-security-policy/host-namespaces` |
| `k8spsphostnetworkingports.yaml` | `K8sPSPHostNetworkingPorts` | library 1.1.5, `pod-security-policy/host-network-ports` |
| `pivotcontainerlimits.yaml` | `PivotContainerLimits` | pivot. The library's `general/containerlimits` is Rego only. |

The library's are copied unchanged from [gatekeeper-library](https://github.com/open-policy-agent/gatekeeper-library) at `ed70ef090927582c0814f568587f55d1ab2a1a53`, under its Apache License 2.0. To update one, copy its `template.yaml` from a newer commit, and update the version and commit here.
