# actions-gateway Helm chart

Installs the **Gateway Manager Controller (GMC)** — the operator that provisions isolated per-tenant gateways from `ActionsGateway` custom resources.
This chart deploys the GMC and its cluster prerequisites only.
Per-tenant Actions Gateway Controller (AGC) instances and egress proxy pools are **provisioned by the GMC at runtime** from each `ActionsGateway` CR; they are not chart resources.

> This chart is the **sole** install path (Q142) — there is no kustomize overlay.
> The plain-YAML files under `cmd/gmc/config/` and `cmd/agc/config/` are the controller-gen codegen + envtest substrate (they back `make manifests` and envtest) and the single-source inputs to this chart's RBAC/webhook generators; they are not an install vehicle.
> Helm was chosen over a Kustomize overlay for versioned releases and a real day-2 `helm upgrade`/`rollback` lifecycle (decision D-M5-1).

## What it installs

- No tenant CRDs: the v2 kinds (`ActionsGateway`, `EgressProxy`, `RunnerSet`, `RunnerTemplate`, `ClusterRunnerTemplate`) ship in the separate [`actions-gateway-crds-v2`](../actions-gateway-crds-v2/README.md) chart.
- The `PriorityClassAllowlist` CRD, under the chart-root **`crds/`** dir: the chart also renders a `PriorityClassAllowlist` CR (the `priorityclass-allowlist-guard` policy's param).
  Helm resolves REST mappings for the entire manifest before applying any of it, so a CR whose CRD is a template in the same release fails the install with `no matches for kind`.
  Only `crds/` is installed ahead of that resolution.

  The cost lands on **upgrades**: Helm skips `crds/` there entirely.
  So applying the chart's CRDs is a standard pre-upgrade step for this chart, run every time rather than conditionally, except from 1.x to `v2.0.0`, where it goes after `helm upgrade` ([upgrade.md](../../docs/operations/upgrade.md#action-required-at-v200-apply-the-crds-with-the-upgrade-because-the-agcs-watch-depends-on-them)):

  ```sh
  helm pull <chart> --version <version> --untar --untardir gag-chart-<version>
  helm show crds gag-chart-<version>/actions-gateway | kubectl apply -f -
  ```

  Pull first: for an OCI reference, `helm show crds` prints its pull banner on stdout, and `kubectl` rejects the result.
  From a local chart directory, `helm show crds <dir> | kubectl apply -f -` is enough.

  It is idempotent, and reads the CRDs from the exact chart version you are upgrading to — so it covers any future schema change without anyone having to remember a release note.
  The chart preflights the CRD's presence and fails with that command if it is skipped.
  Fresh installs are unaffected; Helm applies `crds/` for you.

  **The CRD file here is generated** from the authoritative controller-gen source (`api/config/crd`) by `make chart-crds` — do not hand-edit them; a CI drift gate (`make chart-crds-check`) fails if they fall out of sync.
  See [code-generation.md](../../docs/development/code-generation.md).
- The GMC `Deployment` (HA: 2 replicas + leader election + PDB), `ServiceAccount`, cluster/namespaced RBAC, and the `agc-tenant-role` ClusterRole.
  The manager ClusterRole's **rules are generated** from the controller-gen output of the GMC's `+kubebuilder:rbac` markers (`cmd/gmc/config/rbac/role.yaml`) into `files/manager-role-rules.yaml` by `make chart-rbac`; a CI drift gate (`make chart-rbac-check`) fails if they fall out of sync.
  Do not hand-edit them.
- The validating webhook (`ValidatingWebhookConfiguration` + Service) and its serving cert (cert-manager or self-signed — see below).
- Six ValidatingAdmissionPolicies: `namespace-psa-guard` (the namespace PSA-label patch) and `tenant-resource-guard` (create/update/delete of Deployments, Secrets, RoleBindings, NetworkPolicies, etc.) confine the GMC's cluster-wide write grants to marked tenant namespaces, apart from the GMC deleting its own Secret-reader RoleBinding from a namespace that lost its marker; `namespace-security-profile-guard` guards a tenant namespace's `actions-gateway.com/security-profile` label; `priorityclass-allowlist-guard` backstops the PriorityClass allowlist on `runnersets`/`runnertemplates` writes, should the GMC webhooks be bypassed; `scaleset-record-guard` lets only a gateway's own AGC add or change the scale-set names recorded in a `RunnerSet`'s status; and `agc-workload-guard` holds any ServiceAccount named `*-agc` to creating pods only as its gateway's worker ServiceAccount with no projected ServiceAccount token, never changing a pod's spec and never writing a ServiceAccount token Secret.
  Its parameter is the cluster-scoped `PriorityClassAllowlist` CR rendered from `allowedPriorityClasses`, which the GMC also watches — a CRD rather than a ConfigMap because a core-type `paramKind` is destroyed by a kube-apiserver defect on `helm uninstall` (Q444/Q492).
- NetworkPolicies (default-deny ingress + metrics/webhook allows) and the metrics Service / optional ServiceMonitor.

## Prerequisites

- Kubernetes **>= 1.35**, the version CI tests.
- Helm 3.20 or later on 3.x and 4.1 or later on 4.x to render the chart with `helm template`, or pass `--kube-version <your cluster's version>`.
- A CNI that enforces `NetworkPolicy` (Calico/Cilium) for the egress/ingress controls to take effect.
  `kindnet` does not enforce egress.
- **cert-manager** *if* `certManager.enabled=true` (the default).
  Not required when you set `certManager.enabled=false`.
- **Image digests** for the GMC, AGC, proxy, and worker-wrapper images, only to install from a source checkout: a published chart carries its own (see below).

## Install

A published chart carries the digests of the four images its release pushed, so it needs none passed:

```sh
helm install gag oci://ghcr.io/actions-gateway/charts/actions-gateway --version <version> \
  --namespace gmc-system --create-namespace
```

From a source checkout the four are empty, so set them:

```sh
helm install gag charts/actions-gateway \
  --namespace gmc-system --create-namespace \
  --set gmc.image.digest=sha256:<gmc> \
  --set agc.image.digest=sha256:<agc> \
  --set proxy.image.digest=sha256:<proxy> \
  --set wrapper.image.digest=sha256:<wrapper>
```

Digest pinning is enforced for all four images at **render time** — this is the secure default.
The chart **fails to render** with `<image>.image must be pinned by digest …` (naming `gmc`, `agc`, `proxy`, or `wrapper`) when any of the four digests is empty, so no image can silently fall back to a mutable `:latest` tag.
Failing at render catches all four up front rather than letting an unpinned `AGC_IMAGE`/`PROXY_IMAGE`/`WRAPPER_IMAGE` surface later as a GMC crash-loop (the GMC does *also* re-check those three at startup as a second layer).
The worker-wrapper (Q235) is on by default — the chart always sets `WRAPPER_IMAGE`, so `wrapper.image.digest` is required like the rest.

**Leave the digests of a published chart alone.** One you set replaces the chart's, and Helm keeps it through later upgrades, so that image stays behind while the others move.
The notes Helm prints after an install or upgrade warn of each such image, unless its `repository` is changed too.
An upgrade from a chart older than 2.3.0 has to [clear the stored ones once](https://github.com/actions-gateway/github-actions-gateway/blob/main/docs/operations/upgrade.md#action-required-if-your-helm-release-stores-image-digests-clear-them-once).

`--set allowFloatingImageTags=true`, the one explicit opt-out covering both layers, is for **dev/test only**.
With it on, an image whose `tag` or `repository` you set runs from that tag, and the digest the published chart carries does not apply to it; a digest you set still does.

### Without cert-manager

```sh
helm install gag charts/actions-gateway \
  --namespace gmc-system --create-namespace \
  --set certManager.enabled=false \
  --set gmc.image.digest=sha256:<gmc> \
  --set agc.image.digest=sha256:<agc> \
  --set proxy.image.digest=sha256:<proxy> \
  --set wrapper.image.digest=sha256:<wrapper>
```

The chart generates a self-signed webhook serving cert and wires the webhook `caBundle` itself.
**Trade-off:** the cert rotates on a `helm upgrade` that cannot reuse the existing Secret — see [upgrade](../../docs/operations/upgrade.md).

## Upgrade

```sh
helm upgrade gag charts/actions-gateway --namespace gmc-system --reset-then-reuse-values
```

CRDs ship as templates, so field changes are applied on upgrade — except the `PriorityClassAllowlist` CRD, which ships in `crds/` and needs its CRD applied first (see *What it installs*).
Setting the removed `priorityClassAllowlist.configMapName`, or from `v2.0.0` the removed `egressDestinationAllowlist.configMapName`, fails the render with migration instructions.
The `namespace-psa-guard` and `tenant-resource-guard` bindings deny by default; if you are upgrading a cluster whose tenant namespaces are not yet labeled `actions-gateway.com/tenant=managed`, label them first (or temporarily set both bindings to `Audit`) — see [upgrade](../../docs/operations/upgrade.md).
From `v2.0.0` the policies and the GMC no longer honour the 1.x `actions-gateway.github.com/tenant=true` marker or the `actions-gateway.github.com/privileged-profile` grant.
A namespace carrying only the old marker stops being a tenant, so its gateways lose their credential and the guards deny the GMC's writes there; one carrying only the old grant loses privileged eligibility.
Relabel before upgrading, as [upgrade](../../docs/operations/upgrade.md#before-upgrading-to-v200-every-tenant-namespace-carries-the-actions-gatewaycom-labels) describes.

## Values

| Key | Default | Description |
|---|---|---|
| `namePrefix` | `gmc` | Prefix for all GMC resource names; also the SA identity the PSA-guard policy matches. Keep as `gmc` unless running two GMCs. |
| `replicaCount` | `2` | GMC controller-manager replicas (HA). |
| `imagePullSecrets` | `[]` | Image-pull Secret references (`[{name: …}]`) for the GMC pod, to pull from a private/mirrored registry. The AGC/proxy/worker images are pulled by runtime-provisioned pods — attach their pull Secret to the tenant ServiceAccount instead (see [air-gapped-install.md](../../docs/operations/air-gapped-install.md)). |
| `gmc.image.repository` | `ghcr.io/actions-gateway/gmc` | GMC image repo. Override (with `agc`/`proxy`) to relocate to a private mirror; keep the digest. |
| `gmc.image.tag` | `""` | GMC tag. Used only with `allowFloatingImageTags=true`, and only where you set no digest. |
| `gmc.image.digest` | the release's; `""` in the source tree | GMC image digest (`sha256:…`). **Required**: rendering fails when empty unless `allowFloatingImageTags=true`. |
| `gmc.imagePullPolicy` | `IfNotPresent` | GMC image pull policy. |
| `agc.image.{repository,tag,digest}` | `ghcr.io/actions-gateway/agc`, `""`, as `gmc.image.digest` | Image the GMC **injects** into provisioned AGCs. **Required** — rendering fails when the digest is empty (unless `allowFloatingImageTags=true`). |
| `proxy.image.{repository,tag,digest}` | `ghcr.io/actions-gateway/proxy`, `""`, as `gmc.image.digest` | Image the GMC **injects** into provisioned proxy pools. **Required** — rendering fails when the digest is empty (unless `allowFloatingImageTags=true`). |
| `wrapper.image.{repository,tag,digest}` | `ghcr.io/actions-gateway/wrapper`, `""`, as `gmc.image.digest` | Worker-wrapper image (Q235) the GMC forwards to every AGC, which injects it into each worker pod. On by default — the chart always sets `WRAPPER_IMAGE`. **Required** — rendering fails when the digest is empty (unless `allowFloatingImageTags=true`). |
| `allowFloatingImageTags` | `false` | Dev/test opt-out of digest pinning: lets the chart render all four images (`gmc`/`agc`/`proxy`/`wrapper`) from floating tags and disables the GMC's AGC/proxy/wrapper startup pin check. **Do not enable in production.** |
| `allowUncheckedRunnerTemplatePodShape` | `false` | Opt-out for a platform that decides tenant pod shape with its own admission policy: the GMC webhook stops holding a namespaced `RunnerTemplate` to Pod Security `baseline` and to the `restricted` volume types. The API-credential and privileged-container rules stay. Without such a policy it reopens two things: a host-reaching pod shape in a `privileged`-profile namespace, and a node-mounted `nfs` or `iscsi` volume in any namespace below `restricted`. Leave `false` unless such a policy is in place. |
| `leaderElection.enabled` | `true` | Pass `--leader-elect`. Keep on when `replicaCount > 1`. |
| `metrics.enabled` | `true` | Expose the HTTPS `:8443` metrics endpoint + Service. |
| `metrics.serviceMonitor.enabled` | `false` | Emit a Prometheus-Operator ServiceMonitor (needs its CRD). |
| `metrics.tls.certManager.enabled` | `true` | Issue a cert-manager metrics serving cert that the ServiceMonitor verifies (secure default). `false`/`certManager.enabled=false` falls back to the self-signed cert scraped with `insecureSkipVerify` (MITM trade-off). |
| `networkPolicy.enabled` | `true` | Ship the GMC ingress NetworkPolicies (needs an enforcing CNI). |
| `podDisruptionBudget.enabled` | `true` | Ship the `minAvailable: 1` PDB. |
| `admissionPolicy.enabled` | `true` | Ship the `namespace-psa-guard`, `namespace-security-profile-guard`, `tenant-resource-guard`, `priorityclass-allowlist-guard`, `scaleset-record-guard`, and `agc-workload-guard` VAPs + bindings. |
| `admissionPolicy.agcWorkloadGuard.allowProjectedTokens` | `false` | Let `agc-workload-guard` admit a worker pod carrying a projected ServiceAccount token, which a service-mesh sidecar injector adds. Set it only for in-mesh tenant namespaces: it lets a compromised GMC reach the token of any tenant ServiceAccount named `*-worker`. |
| `admissionPolicy.agcWorkloadGuard.skipUpgradeCheck` | `false` | The `helm upgrade` that first installs `agc-workload-guard` stops if a webhook already adds ServiceAccount tokens to a gateway's pods, or if a ServiceAccount that is not a gateway's ends in `-agc`. Set `true` to upgrade anyway. |
| `allowedPriorityClasses` | `[]` | PriorityClass names a tenant `RunnerSet` may name in `priorityTiers` (`--allowed-priority-classes`); the webhook rejects any other. Create each class with `preemptionPolicy: Never` unless it is meant to preempt across tenants. Empty forbids every reference. Also rendered into the `PriorityClassAllowlist` CR. See [security-operations.md](../../docs/operations/security-operations.md#priority-classes-the-allowed-priority-classes-allowlist). |
| `allowedInfraPriorityClasses` | `[]` | PriorityClass names an `EgressProxy` pool or `ActionsGateway` may set in `spec.scheduling.priorityClassName` (`--allowed-infra-priority-classes`). Must not overlap `allowedPriorityClasses`, or a tenant could lift its workers to infra priority; the GMC refuses to start if they intersect. Empty forbids every reference. See [security-operations.md](../../docs/operations/security-operations.md#infra-pods-the-separate-allowed-infra-priority-classes-allowlist). |
| `allowedEgressFQDNs` / `allowedEgressCIDRs` | `[]` / `[]` | Non-GitHub destinations a tenant `EgressProxy` may request in `spec.destinationFQDNs` / `spec.destinationCIDRs` (`--allowed-egress-fqdns` / `--allowed-egress-cidrs`), matched by FQDN suffix and CIDR containment. GitHub is always allowed. Empty forbids every other destination. See [security-operations.md](../../docs/operations/security-operations.md#worker-egress-destinations-the-egress-allowlist). |
| `fqdnPolicyBackend` | `""` | How an `EgressProxy` with `egressPolicyMode: FQDN` is enforced, cluster-wide: `none`, `cilium`, `calico` (Calico Enterprise only) or `gke` (`--fqdn-policy-backend`). Empty or `none` rejects FQDN intent at admission. See [security-operations.md](../../docs/operations/security-operations.md#expressing-github-egress-by-fqdn-the-egresspolicymode-opt-in). |
| `githubBlobEgress` | `Published` | Which Azure storage accounts a hostname allowlist admits for Actions logs, results, caches and artifacts (`--github-blob-egress`): the ones GitHub publishes, or with `Wildcard` every account on Azure, which lets a compromised job send data to one an attacker owns. Applies to `egressPolicyMode: FQDN` and to any `EgressProxy` with extra destinations. See [security-operations.md](../../docs/operations/security-operations.md#which-azure-storage-accounts-are-admitted). |
| `additionalGithubBlobHosts` | `[]` | Storage accounts to admit on top of GitHub's published list, as exact `<account>.blob.core.windows.net` names (`--additional-github-blob-hosts`). A wildcard fails the render. |
| `apiServerCIDRs` | `[]` | Narrows the AGC NetworkPolicy's apiserver egress rule (443/6443) to these CIDRs (`--apiserver-cidrs`). Empty allows any destination on those ports, which is required where the apiserver's post-DNAT address is unpredictable; a wrong CIDR cuts the AGC off from the apiserver. See [security-operations.md](../../docs/operations/security-operations.md#tightening-agc-apiserver-egress-the-apiserver-cidrs-allowlist). |
| `certManager.enabled` | `true` | Issue the webhook cert via cert-manager; `false` uses the self-signed fallback. |
| `certManager.selfSignedCertDurationDays` | `3650` | Validity of the self-signed cert when cert-manager is disabled. |
| `resources` | cpu 10m–500m / mem 64–128Mi | GMC container resources. |
| `vpa.enabled` | `false` | Emit a `VerticalPodAutoscaler` that right-sizes the GMC (needs the `autoscaling.k8s.io` CRDs, i.e. the Kubernetes vertical-pod-autoscaler installed). |
| `vpa.updateMode` | `"Off"` | `Off` = recommendation only; `Initial` applies at pod creation; `Recreate` lets the autoscaler evict a GMC pod to resize it. |
| `vpa.minAllowed` / `vpa.maxAllowed` | `{}` / `{}` | Autoscaler floor/ceiling for the GMC's **requests** (it is pinned to `RequestsOnly`, so `resources.limits` is never moved). `maxAllowed` defaults to `resources.limits`. |
| `priorityClassName` | `system-cluster-critical` | GMC PriorityClass (`""` to disable). |
| `systemCriticalPriorityQuota.enabled` | `true` | Ship a scoped `ResourceQuota` that **permits** the `system-*-critical` `priorityClassName` under GKE's restricted PriorityClass admission (without it GKE rejects the GMC pods with `insufficient quota to match these scopes`). Permit-only (generous ceiling, scoped to the system-critical classes), inert elsewhere, and rendered only while `priorityClassName` is a system-critical class. Set `false` to manage it out-of-band. |
| `systemCriticalPriorityQuota.maxPods` | `100` | Pod ceiling for that scoped quota; generous so it only satisfies admission, never caps scheduling. |
| `controllerWorkerSeparation` | `required` | Keep the GMC, AGC and egress proxy pods off nodes that run worker pods, with a required pod anti-affinity against workers in every namespace. `none` stamps nothing; use it only on a cluster with one schedulable node. See [upgrade notes](../../docs/operations/upgrade.md#action-required-if-controllers-and-workers-share-nodes-the-controllers-now-keep-off-worker-nodes). |
| `loopLivenessCheck` | `true` | Restart the GMC or an AGC when one of its long-lived loops is 15 minutes overdue. `false` turns the check off in the GMC and every AGC, so a stuck loop stays stuck; use it only if the check restarts a controller that was working. See [troubleshooting](../../docs/operations/troubleshooting.md#agc-or-gmc-restarted-by-its-liveness-probe). |
| `controlPlanePriorityClass.create` | `true` | Create `<namePrefix>-control-plane`, a PriorityClass with `preemptionPolicy: Never`, and give it to every AGC and egress proxy whose `spec.scheduling.priorityClassName` is empty, so no worker can preempt them. The GMC refuses to start if an `allowedPriorityClasses` entry or a `globalDefault` class is not below it. See [security-operations.md](../../docs/operations/security-operations.md#the-controllers-outrank-every-worker-class). |
| `controlPlanePriorityClass.name` | `""` | A PriorityClass you created to use instead; the chart then creates none. |
| `controlPlanePriorityClass.value` | `1000000000` | The created class's value, the highest a non-system class may take. |
| `nodeSelector` / `tolerations` / `affinity` | `{}` / `[]` / `{}` | GMC pod scheduling. The worker separation term is appended to `affinity`, never replaced by it. |
| `topologySpreadConstraints.enabled` | `true` | Spread the GMC replicas across nodes (soft, `ScheduleAnyway`) so one node failure can't evict both. Set `false` to drop it. |
| `topologySpreadConstraints.{maxSkew,topologyKey,whenUnsatisfiable}` | `1` / `kubernetes.io/hostname` / `ScheduleAnyway` | Spread tuning; raise to `topology.kubernetes.io/zone` on multi-zone clusters. |

A `values.schema.json` validates these at install/lint time (image digest format, security-profile enum, pull-policy enum, etc.).

## Offline validation

Rendering the source tree requires all four image digests (`gmc`/`agc`/`proxy`/`wrapper`, see above); any well-formed digest works for offline validation:

```sh
DIGEST=sha256:1111111111111111111111111111111111111111111111111111111111111111
PINS="--set-string gmc.image.digest=$DIGEST --set-string agc.image.digest=$DIGEST"
PINS="$PINS --set-string proxy.image.digest=$DIGEST --set-string wrapper.image.digest=$DIGEST"
helm lint charts/actions-gateway $PINS
helm template gag charts/actions-gateway --namespace gmc-system $PINS | \
  kubeconform -strict -summary -kubernetes-version 1.35.0 \
    -skip CustomResourceDefinition,PriorityClassAllowlist,Certificate,Issuer,ServiceMonitor
```

The `-skip` list covers the CRDs and the CRs whose schemas (cert-manager, Prometheus Operator) are not in kubeconform's default store.
