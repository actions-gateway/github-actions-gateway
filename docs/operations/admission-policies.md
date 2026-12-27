# Admission policies: Kyverno / Gatekeeper compatibility

**Audience:** Platform engineer, Security **Goal:** know — *before* you install — whether your cluster's admission policies will let github-actions-gateway (GAG) pods schedule, and apply complementary sample policies that lock GAG's own hardened posture in place.

Many clusters run a policy engine — [Kyverno](https://kyverno.io) or [OPA Gatekeeper](https://open-policy-agent.github.io/gatekeeper/) — that **rejects pods at admission** when they violate a cluster rule: require `runAsNonRoot`, drop all Linux capabilities, block the `:latest` image tag, allow only certain registries, require resource limits, require a seccomp profile.
If one of those rules rejects a GAG worker, egress-proxy, Actions Gateway Controller (AGC), or Gateway Manager Controller (GMC) pod, the pod **never schedules** — a confusing, silent failure that surfaces only as "no runners ever come online" or a `Deployment` stuck at zero ready replicas.

This page does two things:

1. A [**compatibility matrix**](#compatibility-matrix) — for each common policy class, whether each GAG pod already complies (and why), or what you must allow.
   Every row is grounded in the real pod specs GAG produces.
2. [**Sample policies**](#sample-policies) you can apply to *enforce* GAG's own security posture, plus *exception* snippets for where a strict cluster policy would otherwise block GAG.

> GAG uses in-tree [Pod Security Admission](https://kubernetes.io/docs/concepts/security/pod-security-admission/) (PSA) as its **floor**, not as a replacement for your policy engine — the GMC stamps a `pod-security.kubernetes.io/enforce` level on every tenant namespace ([§5.3 of the security design](../design/05-security.md#53-security-profiles-and-the-privileged-opt-in)).
> A Kyverno/Gatekeeper layer on top is fully supported and encouraged; this page is how to make the two layers agree.

One GAG rule sits in front of your engine and not beside it.
The GMC webhook refuses a tenant-authored `RunnerTemplate` whose pod shape goes past Pod Security `baseline` or uses a volume type the `restricted` level forbids, and a policy that permits such a shape cannot override that refusal.
If your engine is where tenant pod shape is decided, set the chart value `allowUncheckedRunnerTemplatePodShape` so the webhook steps aside, and make sure a policy of yours then covers both things it stops refusing ([what they are](upgrade.md#action-required-if-a-namespaced-runnertemplate-goes-past-pod-security-baseline-the-shape-is-now-rejected)).

## GAG pod classes

The matrix distinguishes seven pod classes because their security posture differs by design:

| Pod class | Created by | Namespace | Lifecycle |
|---|---|---|---|
| **Worker — `baseline`** *(default)* | AGC | tenant | Ephemeral, per-job, run-to-completion |
| **Worker — `restricted`** | AGC | tenant | As above, hardened tenant opt-in |
| **Worker — `privileged`** | AGC | tenant | As above, escape-hatch tenant opt-in (Docker-in-Docker (DinD), host caps) |
| **Egress proxy** | GMC | tenant | Long-running per-tenant `Deployment` |
| **AGC** | GMC | tenant | Long-running per-tenant control plane; the GMC gap-fills resource defaults |
| **GMC manager** | Helm chart | install ns | Long-running cluster control plane |

The worker profile is the namespace's `actions-gateway.com/security-profile` label (`baseline` default, `restricted`, or `privileged`); the GMC mirrors it onto the worker pods and the namespace PSA level.
The proxy, AGC, and GMC pods are **uniformly hardened** and not tenant-tunable.

## Compatibility matrix

Legend: ✅ already complies · ⚠️ complies by default but a tenant override or profile can change it · ❌ does **not** comply — you must allow it (exempt the pod, or pick a stricter worker profile).

| Policy class | Worker `baseline` | Worker `restricted` | Worker `privileged` | Egress proxy | AGC v1 | AGC v2 | GMC |
|---|:--:|:--:|:--:|:--:|:--:|:--:|:--:|
| **`runAsNonRoot: true`** | ✅ | ✅ | ❌ | ✅ | ✅ | ✅ | ✅ |
| **`seccompProfile: RuntimeDefault`** | ✅ | ✅ | ❌ | ✅ | ✅ | ✅ | ✅ |
| **Drop ALL capabilities** | ❌ | ✅ | ❌ | ✅ | ✅ | ✅ | ✅ |
| **`allowPrivilegeEscalation: false`** | ❌ | ✅ | ❌ | ✅ | ✅ | ✅ | ✅ |
| **`readOnlyRootFilesystem: true`** | ❌ | ❌ | ❌ | ✅ | ✅ | ✅ | ✅ |
| **No privileged containers** | ✅ | ✅ | ❌ | ✅ | ✅ | ✅ | ✅ |
| **No host namespaces** (`hostPID/Network/IPC`) | ✅ | ✅ | ✅ | ✅ | ✅ | ✅ | ✅ |
| **Block `:latest` / require digest pin** | ⚠️ | ⚠️ | ⚠️ | ✅ | ✅ | ✅ | ✅ |
| **Registry allowlist** | ⚠️ | ⚠️ | ⚠️ | ⚠️ | ⚠️ | ⚠️ | ⚠️ |
| **Require CPU/memory requests + limits** | ✅ | ✅ | ✅ | ✅ | ❌ | ✅ | ✅ |

### Row notes (the *why*, grounded in the pod specs)

**`runAsNonRoot: true`** — On `baseline`/`restricted` the AGC gap-fills pod-level `runAsNonRoot: true` *and* a numeric `runAsUser: 1001` ([`provisioner.go`](../../cmd/agc/internal/provisioner/provisioner.go) `applySecurityDefaults`).
The numeric UID matters: kubelet cannot verify `runAsNonRoot` against the runner image's non-numeric `USER runner`, so without it the pod is rejected with `CreateContainerConfigError` (Q115).
The `privileged` profile stamps **no** securityContext defaults — that is its whole purpose (DinD, root-requiring builds) — so a `runAsNonRoot` policy will reject it; that is correct, and those tenants need an explicit exception.
Proxy, AGC, and GMC containers set `runAsNonRoot: true` directly.

**`seccompProfile: RuntimeDefault`** — Set on every `baseline`/`restricted` worker (pod-level) and on every proxy/AGC/GMC container.
`privileged` workers get no default.

**Drop ALL capabilities** — Here is the most common surprise.
The `baseline` worker profile **deliberately does not** drop capabilities or set `allowPrivilegeEscalation: false`, because baseline PSA permits in-job privilege escalation (`sudo`) and a large fraction of real CI jobs rely on it.
A cluster policy that requires `drop: [ALL]` on *all* pods will therefore **reject default workers**.
Your options, in order of preference:

- Have the tenant namespace labelled `actions-gateway.com/security-profile=restricted` — that profile gap-fills `allowPrivilegeEscalation: false` + `drop: [ALL]` on every worker container, satisfying the policy with no exception needed.
- Or scope the cluster policy to exclude tenant namespaces (see the [exception samples](#sample-policies)) so `baseline` keeps working.

`restricted`, proxy, AGC, and GMC pods already drop all capabilities.

**`allowPrivilegeEscalation: false`** — Same story as capabilities: only `restricted` (and the proxy/AGC/GMC pods) set it.
`baseline` leaves it unset on purpose.

**`readOnlyRootFilesystem: true`** — **No** worker profile sets this, including `restricted`.
The runner writes to its working tree (`_work`), tool cache, and temp dirs on the root filesystem; a read-only root would break virtually every job.
If your cluster requires `readOnlyRootFilesystem`, you **must** exempt worker pods.
The proxy, AGC, and GMC containers all run with `readOnlyRootFilesystem: true`.

**No privileged containers / no host namespaces** — The AGC unconditionally forces `hostPID/hostNetwork/hostIPC: false` and `automountServiceAccountToken: false` on every worker pod (all three profiles), overwriting any tenant `PodTemplate` value, and removes any projected `serviceAccountToken` volume source.
`baseline`/`restricted` also forbid privileged containers via PSA.
Only the `privileged` profile permits a privileged container — by design, and gated behind an admission webhook that requires an explicit per-tenant opt-in ([§5.3](../design/05-security.md#53-security-profiles-and-the-privileged-opt-in)).

**Block `:latest` / require digest pin** — All GAG-managed images are pinned by `@sha256:` digest: the GMC, AGC, and proxy images are digest-pinned and the Helm chart **refuses to render** without a digest (`validateImageDigest`); the default worker image is also digest-pinned ([`names.go`](../../cmd/agc/names/names.go)).
The ⚠️ is only because a tenant *may* override `spec.workerImage` (or a `PodTemplate` container image) with a floating tag — a tenant choice, not a GAG default.
A "require digest" policy scoped to tenant namespaces is a good way to force tenants to pin too.

**Registry allowlist** — ⚠️ for every class because you must add GAG's registries to your allowlist:

- Control-plane images (`GMC`, `AGC`, egress proxy): `ghcr.io/actions-gateway/*`.
- Default worker image: `ghcr.io/actions/actions-runner`.
- Any registry your tenants set via `spec.workerImage` / `PodTemplate`.

**Require CPU/memory requests + limits** — Workers are gap-filled with `500m` CPU / `1Gi` memory as *both* requests and limits when a container sets neither.
The proxy sets requests+limits.
The AGC gets `500m`/`2Gi` requests and `2`/`4Gi` limits unless `ActionsGateway.spec.agcResources` overrides them, so a "require limits" policy admits it.
The GMC's resources come from the chart's `resources` value, which ships with a sane default (`10m`/`64Mi` request, `500m`/`128Mi` limit).

## Sample policies

Ready-to-apply samples live in [`examples/policies/`](examples/policies/README.md).
Two complementary kinds, for both engines:

| File | Engine | Purpose |
|---|---|---|
| [`kyverno/enforce-gag-worker-hardening.yaml`](examples/policies/kyverno/enforce-gag-worker-hardening.yaml) | Kyverno | **Enforce** GAG's posture: in tenant namespaces require `runAsNonRoot`, seccomp `RuntimeDefault`, no host namespaces, no privileged container, and digest-pinned images. |
| [`kyverno/policyexception-gag.yaml`](examples/policies/kyverno/policyexception-gag.yaml) | Kyverno | **Allow** GAG where a strict cluster policy would block it (read-only-rootfs, drop-ALL-caps) — scoped to tenant namespaces and the GMC install namespace. |
| [`gatekeeper/enforce-gag-worker-hardening.yaml`](examples/policies/gatekeeper/enforce-gag-worker-hardening.yaml) | Gatekeeper | Same **enforce** intent as the Kyverno policy, as a `ConstraintTemplate` + `Constraint`. |
| [`gatekeeper/exclude-gag-namespaces.yaml`](examples/policies/gatekeeper/exclude-gag-namespaces.yaml) | Gatekeeper | **Exclude** GAG namespaces from strict cluster `Constraint`s, two ways: `excludedNamespaces` and a namespace-marker `labelSelector`. |
| [`kyverno/restrict-gag-placement.yaml`](examples/policies/kyverno/restrict-gag-placement.yaml) | Kyverno | **Govern placement**: pin controllers, proxies, and workers to separate node pools, and keep every pod but a worker off the worker pool. See [Governing where GAG pods schedule](#governing-where-gag-pods-schedule) below. |
| [`gatekeeper/restrict-gag-placement.yaml`](examples/policies/gatekeeper/restrict-gag-placement.yaml) | Gatekeeper | Same **placement** intent, as `Assign` mutations plus a `ConstraintTemplate` + `Constraint`. |

All samples key off two stable signals so they keep working as tenants come and go:

- The **tenant-namespace marker** `actions-gateway.com/tenant: managed`, which the GMC requires on every namespace it provisions into (worker, proxy, and AGC pods all live in marked namespaces).
- The **GMC install namespace**, where only the GMC manager pod runs.

> **Kyverno 1.20 and later run only the placement sample.** The other two Kyverno files use `ClusterPolicy` and `PolicyException` from `kyverno.io`, which [Kyverno 1.20 removed](https://kyverno.io/blog/2026/11/12/announcing-kyverno-release-1.20/): it refuses to create them, and stops enforcing any that already exist.
> Porting them is [Q1523](../queue/Q1523.md).

### Apply the enforce policies

```bash
# Kyverno (cluster-scoped ClusterPolicy)
kubectl apply -f docs/operations/examples/policies/kyverno/enforce-gag-worker-hardening.yaml

# Gatekeeper (ConstraintTemplate must exist before its Constraint)
kubectl apply -f docs/operations/examples/policies/gatekeeper/enforce-gag-worker-hardening.yaml
```

Start with `validationFailureAction: Audit` (Kyverno) or `enforcementAction: dryrun` (Gatekeeper) — both samples ship in that mode — and promote to enforce once you confirm no false positives against your real workloads.

### Apply the exceptions

If you already run a strict cluster baseline (e.g. the Kyverno `require-ro-rootfs` / `disallow-capabilities-strict` policies, or a Gatekeeper PodSecurityPolicy (PSP)-style constraint), apply the matching exception so GAG pods are not caught:

```bash
# Kyverno PolicyException — requires Kyverno's PolicyExceptions feature enabled.
kubectl apply -f docs/operations/examples/policies/kyverno/policyexception-gag.yaml

# Gatekeeper — exclude GAG namespaces from your strict Constraints.
kubectl apply -f docs/operations/examples/policies/gatekeeper/exclude-gag-namespaces.yaml
```

Read the comments in each file: the exceptions are deliberately **narrow** (only the properties GAG legitimately cannot satisfy, only in GAG namespaces) so they do not widen your cluster posture more than necessary.

## Governing where GAG pods schedule

GAG passes pod placement through to the CR author, in three places:

| Field | Governs | Since |
|---|---|---|
| `RunnerTemplate.spec.podTemplate` (a full `PodTemplateSpec`) | Worker pods | v2, always |
| `EgressProxy.spec.scheduling` | Egress-proxy pool pods | v2 |
| `ActionsGateway.spec.scheduling` | AGC control-plane pod | v2 |

Each carries the standard `nodeSelector`, `tolerations`, and `affinity`.
**This is deliberate and not admin-gated.** Distinct per-tenant egress IPs exist so tenants do not share a rate limit or a block radius; a tenant electing where its own traffic leaves the cluster is the intended use, and worker placement has always been able to do it.

It follows that **per-tenant egress-IP *attribution* is a property of your cluster configuration, not something GAG enforces on its own.** If a downstream firewall allowlist or an audit trail attributes traffic by source IP, and CR authors in tenant namespaces are not fully trusted, constrain placement here — at the pod admission layer, where it also covers any pod a tenant can create directly.

### Three pins, one per kind of pod

The samples pin a tenant's pods to three node pools, the same three the [recommended topology](security-operations.md#recommended-separate-pools-for-the-control-plane-egress-and-workers) uses.
A worker that escapes its container can read the credentials of every pod on its node, and the AGC's include the tenant's GitHub App private key, so the two must not share a pool.

| Pod | Recognized by `app.kubernetes.io/component` | Pool | Namespace label (Kyverno) |
|---|---|---|---|
| AGC | `controller` | System | `actions-gateway.com/controller-node-pool` |
| Egress proxy | `proxy` | The tenant's egress pool, whose NAT or subnet owns its public IP | `actions-gateway.com/egress-node-pool` |
| Worker | `runner`, and any pod whose label is neither of the above | Worker | `actions-gateway.com/worker-node-pool` |

The last row is a catch-all, so a pod a tenant creates with no label goes to the worker pool.
Do not key a policy on `actions-gateway/component: workload` alone, because the AGC pod carries that label too.

**Pin by mutation, because an allowlist does not hold.** `affinity.nodeAffinity` supports `NotIn` and `DoesNotExist`, so "any pool except my own" is expressible, and no key=value allowlist rejects it in general.
Kubernetes ANDs `nodeSelector` with `nodeAffinity`, so affinity can only narrow a stamped `nodeSelector`, never widen it.
The worst a hostile author achieves is an unschedulable pod (`Pending`), never another tenant's egress IP.
The pin also holds against a pod that sets `nodeName` to bypass the scheduler, because kubelet's `PodMatchNodeSelector` admission re-checks `nodeSelector` against the node it landed on.

### Which node decides the egress IP

It depends on whether the traffic goes through a proxy:

| Traffic to GitHub | Goes through a proxy when | Otherwise it leaves by |
|---|---|---|
| A worker's | Its `RunnerSet` sets `proxyRef`, or its gateway sets `defaultProxyRef` | The worker's node |
| The AGC's | Its gateway sets `defaultProxyRef`; a `RunnerSet`'s own `proxyRef` does not count | The AGC's node |

- **With a proxy**, the egress pool alone decides the tenant's IP, so tenants can share one worker pool.
- **With direct egress for workers**, give the tenant its own worker pool, with its own NAT or subnet, and name that pool as its worker pool.
  Never name the system pool or an egress pool there.
- **With no `defaultProxyRef`**, the AGC's own GitHub calls leave by the system pool's IP, which every such tenant shares.
  Add that IP to the GitHub organization's IP allow list if it has one.
  To attribute those calls to the tenant, set `defaultProxyRef`; do not move the AGC to the tenant's worker pool.

A tenant that can edit its gateway and runner sets can remove those references and switch itself to direct egress.
Its jobs then leave by the worker pool's IP, and the objects report [`EgressUnattributed`](tenant-onboarding.md#proxy-less-onboarding-direct-egress).

### Apply the placement samples

Both files name GKE's pool label, a `dedicated=gag-workers` taint on the worker pool, and example pool names.
Edit those first; the header of each file lists them.

**The Kyverno sample needs Kyverno 1.18 or later, and the Gatekeeper one 3.23 or later.** Kyverno 1.17 accepts the sample and then pins nothing: every pod is admitted where its author put it, with no error to whoever created it (read from the 1.17.2 source).
Upgrade Kyverno before you start, to 1.18 or 1.19 if you still run an earlier copy of the sample, because the 1.20 Helm chart refuses to install while one exists.

1. **Give every worker template the worker pool's toleration** ([example](security-operations.md#recommended-separate-pools-for-the-control-plane-egress-and-workers)).
   The samples do not add it, so a worker without it stays `Pending`.

2. **Kyverno only: label each tenant namespace.** Set all three labels, because a pod whose label is missing is left where its author put it.

    ```bash
    kubectl label namespace tenant-a \
      actions-gateway.com/controller-node-pool=gag-system \
      actions-gateway.com/egress-node-pool=pool-tenant-a \
      actions-gateway.com/worker-node-pool=gag-workers
    ```

3. **Remove an earlier copy of the sample.** It pinned every pod to one pool, and both versions would write the same `nodeSelector` key.
   Skip this if you never applied one.

    ```bash
    # Kyverno
    kubectl delete clusterpolicy gag-pin-pods-to-tenant-node-pool gag-no-blanket-tolerations

    # Gatekeeper: one Assign per tenant, so repeat the first line for each
    kubectl delete assign gag-pin-tenant-a-node-pool
    kubectl delete constrainttemplate gagnoblankettolerations
    ```

4. **Apply the sample for your engine.** If Gatekeeper reports `no matches for kind "GAGRestrictTolerations"`, apply it again once its template is ready.

    ```bash
    # Kyverno 1.18 or later
    kubectl apply -f docs/operations/examples/policies/kyverno/restrict-gag-placement.yaml

    # Gatekeeper 3.23 or later
    kubectl apply -f docs/operations/examples/policies/gatekeeper/restrict-gag-placement.yaml
    ```

5. **Restart the AGC and the proxies**, because the pins act only when a pod is created.
   Workers move as their jobs finish.

    ```bash
    kubectl rollout restart deployment -n tenant-a -l app.kubernetes.io/part-of=actions-gateway
    ```

6. **Check the pins.** Every pod should show the pool from the table above.

    ```bash
    kubectl get pods -n tenant-a -o custom-columns='NAME:.metadata.name,COMPONENT:.metadata.labels.app\.kubernetes\.io/component,SELECTOR:.spec.nodeSelector'
    ```

7. **Turn on the toleration rule.** It ships reporting only: once its reports are clean, change `Audit` to `Deny` (Kyverno) or `dryrun` to `deny` (Gatekeeper).

The two engines fail in opposite directions.
The Kyverno sample sets `failurePolicy: Fail`, so while Kyverno is down no pod starts in a tenant namespace.
Gatekeeper's mutating webhook ships with `failurePolicy: Ignore` (read from its 3.24.0 manifest), so a pod created while it is down is not pinned.

**How far these are tested.** The project's CI runs the Kyverno sample's expressions in a Kubernetes API server, as the `MutatingAdmissionPolicy` and `ValidatingAdmissionPolicy` those types extend, against the AGC and proxy pods the GMC builds.
It checks the Gatekeeper pins' label selectors against the same pods.
Neither engine itself has been run, and the Gatekeeper toleration rule has not been evaluated, so try both on a non-production cluster first.

### The toleration rule is the second layer

The samples also deny two tolerations in a tenant namespace:

- **On any pod, `operator: Exists` with no `key`.** It tolerates every taint in the cluster, and no pod GAG builds needs one.
- **On any pod that is not a worker, one that matches the worker pool's taint.** A worker carries both `actions-gateway/component: workload` and `app.kubernetes.io/component: runner`.

With those denied, the worker pool's taint keeps the AGC and proxy out even where a pin is missing, for example in a namespace nobody labelled.
Unlike the `nodeSelector` allowlist, this check is sound: a toleration matches a taint by its key, operator, value and effect, so the forms that match one taint are a short, complete list.

It does not protect any other pool.
A pod that names another tenant's taint passes it, and taint keys are readable from `kubectl get nodes`, so the pins are what keep a pod off another tenant's egress pool.

> **Not a substitute for tenant RBAC.** A policy can only read the labels a pod arrives with.
> A tenant that can create pods or Deployments in its namespace can label one `app.kubernetes.io/component: controller`, and the pin then sends it to the system pool, beside the GMC and every tenant's AGC.
> Do not grant tenants that: they need to write only GAG's own objects.
> GAG's NetworkPolicies select GAG-labelled pods as well, so an unlabelled pod a tenant creates is selected by none of them and egresses unrestricted.
> See [security design §5.2](../design/05-security.md#52-agc--proxy-level-threats-namespace-scoped).

## See also

- [Security design §5.3 — security profiles and the privileged opt-in](../design/05-security.md#53-security-profiles-and-the-privileged-opt-in)
- [Security operations — posture scanning, abuse response](security-operations.md)
- [Install — pin images by digest](install.md)
- [Tenant onboarding — choosing a security profile](tenant-onboarding.md)
