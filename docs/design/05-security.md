# 5. Security & Threat Risk Assessment

← [Operational Flows](04-operational-flows.md) | [Back to index](README.md) | Next: [Implementation Phases →](06-implementation-phases.md)

---

The two-tier architecture introduces both stronger isolation guarantees and new attack surfaces.
Threats are grouped by which tier they affect.

## 5.1. GMC-Level Threats (Cluster-Scoped)

| Threat Vector | Impact | Mitigation Strategy |
| --- | --- | --- |
| **GMC Privilege Escalation** (Blast Radius: All Tenants) | Critical | Cluster-wide provisioning writes are confined to marked tenant namespaces by two `ValidatingAdmissionPolicy` objects (`namespace-psa-guard`, `gmc-tenant-resource-guard`), and Secret *reads* are granted per tenant namespace through a RoleBinding the same policy fences (Q1188). ConfigMap reads, Events and the GMC's own API kinds stay cluster-wide. Full blast radius and compensating controls: [see below](#gmc-privilege-escalation-blast-radius-and-compensating-controls). |
| **Admission Webhook Unavailability or Bypass** | Medium | The reserved-namespace validating webhook serves as a safety check, not a security boundary — namespace isolation is enforced by RBAC and NetworkPolicy regardless of webhook state. The webhook uses `failurePolicy: Fail` so requests are rejected when the webhook pod is unhealthy rather than silently bypassed. Serving certificates are managed by cert-manager with automatic rotation; the CA bundle is injected via `caBundle` from the cert-manager-managed Secret. Webhook pod runs `replicas: 2` behind a Service with `podAntiAffinity` to survive single-node loss without stalling tenant onboarding. |
| **Metrics Scrape Interception (MITM)** | Low | The `:8443` metrics endpoint is TLS + TokenReview/SAR-authorized, served with a cert-manager metrics cert the `ServiceMonitor` verifies (secure default), with a documented `insecureSkipVerify` fallback only when cert-manager is absent; the manager NetworkPolicy admits `:8443` **only** from `metrics: enabled` namespaces. Full TLS/network posture: [see below](#metrics-scrape-interception-and-the-mtls-posture). |
| **Tenant Namespace Escape via Overpermissioned AGC** | Critical | Each AGC's ServiceAccount is bound by a RoleBinding limited to its own namespace. The AGC cannot list or touch resources in any other tenant namespace. |
| **Cross-Tenant GitHub App Credential Leakage** | High | `ActionsGateway` is namespace-scoped so a `gitHubAppRef` cannot cross namespaces, and the credential Secret is mounted into the AGC pod only (never worker pods). Secret **writes** are confined by `gmc-tenant-resource-guard`, and *reads* are granted only in tenant namespaces (Q1188), with two-layer cache isolation (metadata-only informer + `DisableFor` uncached `Get`) keeping key material out of the GMC's memory. Full detail: [see below](#cross-tenant-github-app-credential-leakage-and-cache-isolation). |
| **`ActionsGateway` CR in Reserved Namespace** | Medium | An admission webhook rejects `ActionsGateway` CRs created in reserved namespaces: the universal `kube-system` and `kube-public`, the GMC's default install namespace `gmc-system`, and the namespace the GMC pod is actually running in (read from the `POD_NAMESPACE` downward-API env var, so custom installs are protected too). The same guard applies to the v2 kinds that make the GMC provision workloads into their namespace — the v2 `ActionsGateway` (AGC control plane) and `EgressProxy` (proxy Deployment + NetworkPolicies) — via the shared `validation` package (Q323); a v2 `RunnerSet`/`RunnerTemplate` needs no guard of its own because it is inert without a same-namespace gateway. Since the CR is namespace-scoped, a tenant can only affect their own namespace — the risk is self-harm or collision with operator-owned resources, not cross-tenant impact. |

### GMC privilege-escalation blast radius and compensating controls

The GMC's ClusterRole grants cluster-wide *write* (`create`/`update`/`delete`) on the tenant provisioning kinds — Deployments, Services, ServiceAccounts, ConfigMaps, RoleBindings, NetworkPolicies, the CNI-native policy kinds (`CiliumNetworkPolicy`, Calico `NetworkPolicy`, GKE `FQDNNetworkPolicy`), HPAs, VerticalPodAutoscalers (Q360; the grant is inert on a cluster without the optional `autoscaling.k8s.io` CRDs, and a VPA only ever resizes the workload it targets), PodDisruptionBudgets, ServiceMonitors, and Secret `create`/`update` — because RBAC cannot express "only namespaces that carry a marker label".

Two `ValidatingAdmissionPolicy` objects close that gap by confining the GMC ServiceAccount at admission: `namespace-psa-guard` confines `namespaces:patch` to the six `pod-security.kubernetes.io/*` keys on marked namespaces, at the values the namespace's own profile label selects, and **`gmc-tenant-resource-guard` confines every `create`/`update`/`delete` of the kinds above to namespaces an administrator has marked `actions-gateway.com/tenant: managed`** (Q121 write path / Q122).
So a compromised GMC cannot create a Deployment or RoleBinding in `kube-system`, write a Secret into an arbitrary namespace, or relabel `kube-system` PSA to `privileged` (see [§5.3](#53-security-profiles-and-the-privileged-opt-in)).

The guard and the ClusterRole are held to each other by a test: `admission_policy_coverage_test.go` fails when the role grants a write on a kind that no shipped policy matches and that is not on its short exempt list.
The role had outgrown the guard once: ConfigMaps, the CNI-native policy kinds and ServiceMonitors gained write grants the guard did not match, so a compromised GMC could write them into any namespace until the guard was extended.
The exempt list is what the GMC can still write cluster-wide, and each entry carries no authority outside a tenant namespace:

* **Events** (`create`/`patch`).
  An Event records an occurrence and configures nothing.
* **`ActionsGateway` and `EgressProxy` objects and their status, and `ActionsGateway` finalizers** (`update`/`patch`).
  Nothing is provisioned from one outside a tenant namespace, because every kind it would produce is gated, and gating the finalizer update would wedge the deletion of a gateway created there.

ConfigMaps have two exceptions of their own, each needed by a controller:

* **Any ConfigMap write in the GMC's own install namespace**, where the GitHub IP-range store lives (Q1227, §5.2).
  Nothing else there is opened: a Secret or Deployment write in the install namespace is still denied.
* **Deleting a ConfigMap labelled as one of the GMC's two projections into a consumer namespace**, in any namespace: a proxy share (`actions-gateway/proxy-share: "true"`) or a failure-attribution port (`actions-gateway.com/proxy-attribution: "true"`), each with `app.kubernetes.io/managed-by: actions-gateway-gmc`.
  It lets the GMC withdraw either from a namespace that has since lost its tenant marker.
  A denied withdrawal would fail the provider `EgressProxy`'s whole reconcile, since the attribution step runs ahead of the proxy's own NetworkPolicy and Deployment.
  The GMC cannot create or relabel a ConfigMap outside a tenant namespace, so the labels on one there were written while the namespace was a tenant, or by someone who can already write ConfigMaps in it.

Secret **reads** need a different mechanism, because admission never runs on `get`/`list`/`watch`.
RBAC cannot scope a grant by namespace label either, so the reads leave the ClusterRole altogether (Q1188).
A singleton ClusterRole, `gmc-tenant-secret-reader`, holds `get`/`list`/`watch` on Secrets, and `list` on Pods for the gateway teardown hold in [§4.1.1](04-operational-flows.md#411-tenant-teardown-and-child-reclamation) (Q1328), and the GMC creates a RoleBinding to it in each namespace carrying the tenant marker, and deletes that RoleBinding when the namespace loses the marker.
The GMC holds `bind` on that one `resourceName` and nothing broader, the pattern it already uses to hand the AGC `agc-tenant-role`, so RBAC escalation prevention is satisfied without `escalate`.
What stops the GMC binding the reader into `kube-system` is `gmc-tenant-resource-guard`, which confines its RoleBinding writes to tenant namespaces, together with `namespace-psa-guard`, which makes the tenant marker immutable to it.
The guard admits one RoleBinding write outside a tenant namespace: the GMC deleting a RoleBinding named `gmc-tenant-secret-reader` whose `roleRef` is the ClusterRole of that name and whose only subject is the GMC's own ServiceAccount (Q1271).
That delete can only remove the GMC's access, and the match leaves out updates, Roles, ClusterRoleBindings, and any binding with another subject.

The ClusterRole's Secret write verbs are `create` and `update`, and never `patch`, because a `patch` is a read.
A PATCH needs no prior `get` and its response carries the stored object, so an empty merge patch returns a Secret's `.data` to a caller holding `patch` alone (measured on kind, Kubernetes v1.36.1, 2026-10-26).
Granted cluster-wide, that verb would read any Secret admission lets through, which is every namespace whenever `gmc-tenant-resource-guard` runs in `Audit` or is disabled.
An `update` cannot read: it returns only what it sent, and the GMC fetches an owned Secret through its tenant reader binding before updating it (Q1214).

A `bind` grant also lets the GMC create a ClusterRoleBinding to the same role, and a ClusterRoleBinding to `gmc-tenant-secret-reader` or `agc-tenant-role` would grant Secret reads in every namespace.
The GMC needs `create` on ClusterRoleBindings for the per-gateway `agc-clusterrunnertemplate-reader` binding, so the guard also checks ClusterRoleBinding writes: the GMC may create, update or delete one only when its `roleRef` names `agc-clusterrunnertemplate-reader`.
Inside a tenant namespace the guard fixes the shape of each RoleBinding the GMC writes, too (Q1328): its own reader binding naming itself, or an `agc-tenant-role` binding whose subjects are ServiceAccounts of that namespace.
Unmarking a namespace deletes the reader binding by name, and before this rule envtest admitted a second binding to either role naming the GMC, which kept its Secret reads after the unmark.

The metadata-only informer cannot keep the reads off the cluster-wide grant, because RBAC cannot tell a metadata `list` from a full-body one.
A metadata request is an ordinary `list secrets` whose `Accept` header asks for `PartialObjectMetadataList`, and authorization decides on user, verb, namespace, resource, name, path and selectors, never the response format.
So the GMC runs one metadata-only Secret informer per tenant namespace instead of one cluster-wide, started when the namespace's RoleBinding exists and stopped when the namespace loses its marker.

**Explicit blast radius if compromised.** A compromised GMC can:

* Enumerate every `ActionsGateway` CR in the cluster, learning each tenant's `gitHubAppRef` name and namespace.
* `list`/`watch` and `get` the full `.data` of any Secret **in a marked tenant namespace**, including that tenant's GitHub App private key.
* `list` the Pods **in a marked tenant namespace**, environment values included.
* Create/update/delete workloads, Secrets, ConfigMaps, network policies and ServiceMonitors **only in marked tenant namespaces** (the `gmc-tenant-resource-guard` VAP denies writes elsewhere), and never a ServiceAccount token Secret.
* `get` and `list` any ConfigMap **in any namespace**.
  Admission never runs on a read, and the grant is cluster-wide because the GMC finds its share projections by label across namespaces.
* Write any ConfigMap in its own install namespace, including the IP-range store, and delete a ConfigMap labelled as a proxy-share or failure-attribution projection in any namespace.
* Create Events, and update `ActionsGateway` and `EgressProxy` objects, in any namespace.

It CANNOT exec into pods, create new namespaces, write a provisioning resource into an unmarked namespace such as `kube-system`, or read Secrets there.

**Residuals.**

* With `admissionPolicy.enabled=false` nothing fences the `bind`, so a compromised GMC can bind the reader into any namespace, or cluster-wide through a ClusterRoleBinding, and read every Secret.
  Its `bind` on `agc-tenant-role` reaches the same reads by the same two routes.
* Secret `create`/`update` stay cluster-wide.
  Admission rejects an out-of-tenant write before the API server responds, so neither verb returns another namespace's Secret body.
* Unmarking a namespace ends the GMC's reads there from then on and recalls nothing.
  A GMC compromised while the namespace was marked has already read every Secret in it, and may hold a credential minted there that outlives the unmark.
* **The GMC cannot mint a ServiceAccount token Secret (Q1343).** Kubernetes documents that its token controller fills a Secret of type `kubernetes.io/service-account-token`, annotated `kubernetes.io/service-account.name: <sa>`, with a non-expiring token for that ServiceAccount; this repo has not measured that on a cluster, since envtest runs no controller manager.
  Inside a tenant namespace the GMC could otherwise write one and read the token back through its reader binding, for any ServiceAccount there, including a tenant's own ones that hold far more than `agc-tenant-role`, and the token would keep working after the unmark.
  The guard refuses the GMC creating or updating a Secret of that type in any namespace, and the GMC writes only TLS and Opaque Secrets, so the rule costs nothing (`TestGMC_TenantResourceGuard_DeniesServiceAccountTokenSecrets`).
  It does not stop the GMC reading a token Secret that someone else created in a tenant namespace, which its reader binding allows like any other Secret there.
* **A GMC Deployment can run only as the AGC's ServiceAccount, or with no token (Q1373).** Kubernetes checks no permission on the ServiceAccount a pod names, so a Deployment the GMC writes in a tenant namespace could otherwise run as any ServiceAccount there and receive its tokens, and keep refreshing them after the unmark, since the guard then refuses the GMC deleting that Deployment.
  The guard admits a GMC Deployment write only in one of the two shapes the GMC provisions: pods running as the ServiceAccount named like the Deployment and ending in `-agc` (the AGC's), or pods holding no ServiceAccount token at all, with `automountServiceAccountToken: false`, no projected `serviceAccountToken` volume, and no ServiceAccount but `default` (the egress proxy's, which never calls the API).
  The deprecated `serviceAccount` field is checked too.
  A Deployment is the only kind through which the GMC can create a pod: its role grants no Pod, ReplicaSet, Job, StatefulSet or DaemonSet writes (`TestGMC_TenantResourceGuard_ConfinesDeploymentServiceAccounts`, which also runs the EgressProxy reconciler under the guard).
  Nothing pins what the AGC-shaped Deployment runs, so a compromised GMC can run its own image holding the AGC's token; the next bullet bounds what that token reaches.
  The rule matches on names, because admission cannot see which ServiceAccounts the GMC created, so a tenant ServiceAccount whose name ends in `-agc` can still be run as by a Deployment of the same name.
* **An AGC ServiceAccount can create pods only as its gateway's worker ServiceAccount (Q1483).** `agc-tenant-role` grants Pod `create` and `patch` and Secret `create` and `get`, so code holding an AGC's token, whether a compromised AGC or a compromised GMC running its own image as one, could otherwise create a pod running as any ServiceAccount in the namespace, swap the image of a running pod that already holds a tenant's token, or have the token controller mint a `kubernetes.io/service-account-token` Secret and read it back.
  The admission chain admitted all three in envtest before the `agc-workload-guard` policy.
  That policy matches any ServiceAccount whose name ends in `-agc`, in every namespace, since unmarking a namespace leaves its AGC running.
  It admits a pod create only as `<gateway>-worker` with `automountServiceAccountToken: false`, the shape of every worker pod, refuses any change to a pod's spec (the AGC only stamps annotations), and refuses a ServiceAccount token Secret (`TestGMC_AGCWorkloadGuard_ConfinesAGCPodsAndTokenSecrets`).
  It also refuses a pod that projects a ServiceAccount token.
  Without that, a compromised GMC reaches the token of any tenant ServiceAccount named `x-worker`: it creates its own `x-agc`, binds it `agc-tenant-role`, runs its own image as it, and from it creates a pod as `x-worker` with a projected token, all of which the policy without this clause admitted (`TestGMC_AGCWorkloadGuard_RefusesProjectedTokensUnlessAllowed`).
  A service-mesh sidecar injector adds a projected token to every worker pod, so a meshed install sets `admissionPolicy.agcWorkloadGuard.allowProjectedTokens`, and that setting reopens the route.
  Checking the token's audience would not close it: the pod's author chooses the audience, and a tenant's token is useful at audiences other than the API server's, such as a cloud provider's token exchange.
  Either way, a pod running as a tenant's `x-worker` gets whatever a cluster grants that ServiceAccount without a token in the pod, such as GKE Workload Identity (not measured here).
  Matching on the name also binds a ServiceAccount the platform did not create whose name ends in `-agc`, which the [upgrade guide](../operations/upgrade.md#action-required-if-a-serviceaccount-of-your-own-ends-in--agc-its-pod-and-secret-writes-are-now-confined) covers.
  The AGC's token can still `get` any Secret in its namespace by name, a token Secret someone else created included; the GMC's reader binding can list them too.

**Secret-read compensating controls**, inside the tenant namespaces where reads are granted:

* The per-namespace informers are metadata-only, so the cache holds Secret ObjectMeta and no `.data`.
* `client.Cache.DisableFor[*corev1.Secret]` forces `r.Get()` to hit the API server directly, so key material is never cache-resident.
* In practice the GMC only `get`s the named credential Secret and the Secrets it owns, in the CR's own namespace.
* The Q29 audit policy ([sample](../operations/examples/apiserver-audit-policy.yaml), [runbook](../operations/security-operations.md#api-server-audit-policy-sample)) surfaces any out-of-pattern Secret read, and a `Forbidden` outside a tenant namespace.

GMC pod runs with non-root user, read-only root filesystem, no host mounts, and `seccompProfile: {type: RuntimeDefault}`.
Image is digest-pinned, enforced at chart render time — the Helm chart refuses to render an unpinned `gmc.image`.
Treat the GMC pod as a Tier-0 workload for monitoring and access.

### Metrics scrape interception and the mTLS posture

The GMC metrics endpoint (`:8443`) is served over TLS and authorized by TokenReview/SubjectAccessReview.
By default the chart issues a dedicated metrics serving cert via cert-manager (`metrics-serving-cert` → `metrics-server-cert` Secret, minted from the same `selfsigned-issuer` as the webhook), the GMC serves it with `--metrics-cert-path`, and the rendered `ServiceMonitor` verifies it against the issuing CA (`tlsConfig.ca` + `serverName`) — so an in-cluster attacker cannot impersonate the metrics endpoint.
This is the secure default (`metrics.tls.certManager.enabled=true`), gated on `certManager.enabled=true` since it reuses the webhook Issuer.

When cert-manager is absent (`certManager.enabled=false`) or the toggle is off, the GMC falls back to controller-runtime's auto-generated self-signed cert and the `ServiceMonitor` scrapes with `tlsConfig.insecureSkipVerify: true` — an explicit, documented opt-out that loses server verification (the bearer token still authenticates the scraper to the server, but not the server to the scraper).

As network-layer defence in depth, the manager NetworkPolicy (`networkPolicy.enabled=true`, default; Q34/E5) flips the controller-manager pod to default-deny ingress and re-admits `:8443` **only** from namespaces labelled `metrics: enabled`, while leaving the webhook port `:9443` open (no source restriction) so admission keeps working under `failurePolicy: Fail`.

This deny-unlabelled / allow-labelled / admission-still-works posture was verified end-to-end at runtime on a Calico kind cluster on 2026-06-18 (Q83): a scrape from an unlabelled namespace timed out (no route to `:8443`), a scrape from a `metrics: enabled` namespace reached the endpoint (HTTP 401 — TLS/auth layer, not network), and the validating webhook on `:9443` returned its verdict (admission unaffected).
The check is codified as a Calico-gated cluster-only e2e spec (`Manager NetworkPolicy`).
See [observability.md § Verifying the metrics scrape TLS](../operations/observability-metrics-access.md#verifying-the-metrics-scrape-tls-gmc-manager).

Both TLS servers the manager exposes — the `:8443` metrics endpoint and the `:9443` admission webhook — are configured with HTTP/2 **disabled** (`TLSOpts` force `NextProtos: ["http/1.1"]`).
This closes the HTTP/2 Rapid Reset denial-of-service class (CVE-2023-44487 / CVE-2023-39325), where a client cheaply cancels a flood of streams to exhaust server resources.
The endpoints carry low request volume, so losing HTTP/2 multiplexing costs nothing; keeping it would expose a DoS surface for no benefit.
This matches the controller-runtime scaffold's own secure default.

### Cross-tenant GitHub App credential leakage and cache isolation

`ActionsGateway` is namespace-scoped, so a tenant's `gitHubAppRef` defaults to their own namespace — another tenant cannot reference it.
The GMC mounts credentials into the AGC Pod only; worker pods never have access to the Secret object.
Secrets are immutable; rotation creates a new Secret and updates the CR reference, producing a clean Deployment rollout.
Old Secrets are not readable by running Pods once the rollout completes.

The GMC reads Secrets only in marked tenant namespaces, through the per-namespace `gmc-tenant-secret-reader` RoleBinding described [above](#gmc-privilege-escalation-blast-radius-and-compensating-controls) (Q1188); Secret **writes** (`create`/`update`) are confined to the same namespaces by the `gmc-tenant-resource-guard` `ValidatingAdmissionPolicy`.

**Two-layer cache isolation**: the GMC's per-tenant-namespace Secret informers are metadata-only (not a full Secret watch), so the in-process informer cache holds only Secret ObjectMeta (name, namespace, resourceVersion — no `.data`); and `client.Cache.DisableFor[*corev1.Secret]` ensures `r.Get()` calls bypass the cache entirely and hit the API server directly, so actual key material is never resident in memory beyond the duration of a single reconcile call.

---

## 5.2. AGC & Proxy-Level Threats (Namespace-Scoped)

Several mitigations below rest on the per-tenant NetworkPolicies the GMC reconciles (workload egress restricted to DNS + proxy, with **DNS itself confined to the cluster DNS service** rather than any resolver — Q105; only AGC-labelled pods get apiserver egress; **workload pods default-deny all ingress** — Q128).

The ingress default-deny matters because worker pods run untrusted GitHub Actions job code and are outbound-only by design (they long-poll/dial out to GitHub via the proxy and to the AGC); nothing legitimately initiates a connection *to* a worker, so the workload NP declares `policyTypes: [Ingress, Egress]` with an empty ingress rule set.
Without it, worker pods were default-allow ingress and any pod in the cluster could open connections to untrusted job code — a lateral-movement / cross-tenant channel.

NetworkPolicy objects are inert unless the cluster CNI enforces them — kind's default kindnet does **not** drop traffic, so production clusters must run a policy-enforcing CNI (Calico, Cilium, or equivalent).
Runtime enforcement of the egress negatives was observed on a Calico kind cluster on 2026-06-11 (Q7b; see [network-architecture.md § How to Validate Network Isolation](network-architecture.md#how-to-validate-network-isolation)).

**Secure-by-default trade for the optional egress proxy (Q168, signed off).** In v2 the egress proxy is optional ([appendix-h §H.10](appendix-h-v2-api-decomposition.md#h10-the-egress-proxy-becomes-optional)): a gateway/runner set with no `defaultProxyRef`/`proxyRef` egresses **directly** to GitHub.
This is a deliberate, reviewed trade and it splits the two properties the proxy used to bundle:

* It drops egress **identity** (per-tenant IP attribution): direct egress leaves a workload with no stable per-tenant source IP, surfaced explicitly as `proxyMode: Direct` plus an advisory `EgressUnattributed` condition so the operator sees the property they opted out of.
* It does **not** drop egress **restriction**: the GMC still provisions the mandatory, on-by-default default-deny egress NetworkPolicy, now allowing **DNS (cluster DNS only) + the GitHub CIDR allowlist** for workers, plus the **kube API server** for the AGC — there is no proxy-less mode in which a worker or AGC can reach arbitrary internet, and the GMC's `IPRangeReconciler` keeps the direct-egress GitHub allowlist current as GitHub rotates ranges.

**The direct-egress allowlist reaches direct-mode workers only.** The workload policy selects every gateway's workers in the namespace, and NetworkPolicy is additive, so the GitHub rule lives on a separate `<gateway>-workload-direct` policy that selects workers whose `actions-gateway.com/egress-mode` label, stamped by the AGC from the proxy the `RunnerSet` resolved, is not `Proxied`.
A worker reporting `proxyMode: Proxied` therefore has no policy granting it GitHub, whether its namespace also holds a direct-egress gateway or its `RunnerSet` names a `proxyRef` under one.
The selector is `NotIn [Proxied]` rather than `In [Direct]` so a worker started before the upgrade, which carries no label, stays selected by a policy permitting the GitHub CIDRs while its job runs.
The residual: while an AGC older than the GMC runs, its proxied workers carry no label either and stay selected.
The chart sets the AGC image beside the GMC's, so a chart upgrade rolls each AGC and the residual lasts until the old AGC's last worker exits; an operator who pins `agc.image` to an older release keeps it until they move the pin.
The selector constrains the pods the AGC builds; a principal that can create pods in the namespace can set these labels, as it can set `actions-gateway/component: workload` on any pod.

Restriction stays mandatory and default-on; only **identity is the opt-in** (attach an `EgressProxy`).
Defaulting off the *restriction* would be a security regression and is out of scope.
The port-53 confinement below (DNS to cluster DNS only) is unchanged in direct mode; what direct egress removes is only the per-tenant *attribution* of the GitHub-bound leg, which is exactly the `EgressUnattributed`-flagged property.

**The GitHub CIDR allowlist survives a GMC restart, bounded by age (Q1227).** The `IPRangeReconciler` persists each successful `api.github.com/meta` fetch to the `actions-gateway-gmc-ip-ranges` ConfigMap in the GMC namespace, a GMC-owned object, and the GMC seeds its range cache from it at startup, and again when a standby takes the lead, before the proxy controller reconciles: a standby's own cache is as old as its process.
The seed fails closed: a copy with any unparseable entry, no entries, a future timestamp, or an age past the `EgressRulesStale` threshold seeds no ranges, and at that age the cache stops serving a seeded set even if no fetch has replaced it, so later reconciles rebuild from an empty cache as before; a policy already written from the seed keeps its rules until reconciled, as it would under a stalled refresh.
The seed is never older than a running GMC would serve before calling it stale, but its contents are not bounded: `Load` checks that each entry parses, not how wide it is.
So anyone who can write that ConfigMap can widen CIDR-mode egress for every proxy pool, up to a default route, from the next GMC start or failover until its first successful fetch replaces the set, which a rate-limited `/meta` can delay for the full 49 hours.
The copy also holds GitHub's storage account names, and there the contents are bounded in shape: every entry must be one exact `<account>.blob.core.windows.net` name, so a writer can admit accounts of their choosing but never the wildcard.
Unlike the ranges, the names do not expire, in memory or in the copy: dropping them would deny every upload from FQDN-mode pools until the next fetch, where keeping them admits only accounts GitHub named.
They carry their own timestamp, so a response with no names neither refreshes them nor replaces newer ones another replica saved, and `EgressRulesStale` reports them on their own age.
That write access is therefore trusted at the level of administering the GMC, not at the level of the egress destination allowlist, whose entries only widen what a tenant may request.

> **CNI-native FQDN egress is an opt-in, fail-closed, never a default (Q208 / Q245).** How the GitHub allowlist is *expressed* is operator-selectable on a v2 `EgressProxy`, split across two roles (Q245): the **tenant** expresses intent via `spec.egressPolicyMode` (`FQDN` = "by hostname"; default `CIDR` = the standard NetworkPolicy + 24h `IPRangeReconciler` above, works on every CNI), and the **operator** picks the enforcement mechanism via the GMC `--fqdn-policy-backend` flag (`none` | `cilium` | `calico` | `gke`).
> The GMC then emits a CNI-native DNS-aware policy (`CiliumNetworkPolicy` `toFQDNs` / Calico Enterprise `NetworkPolicy` `domains` / GKE `FQDNNetworkPolicy` `matches`) scoped to the GitHub hostnames, dropping the GitHub-CIDR rule from the standard NetworkPolicy; of the 24h refresh, such a proxy takes only GitHub's storage account names.
> Through 1.10 the deprecated `CiliumFQDN` / `CalicoFQDN` enum values still worked (each pinned its namesake backend); the GA `v2` version does not define them, so they were removed at `v2.0.0` ([why](../operations/v1alpha1-deprecation.md#the-ciliumfqdn--calicofqdn-aliases-ride-the-v200-clock)).
> This **does not** relax restriction: the standard NetworkPolicy still default-denies GitHub egress, so if the chosen backend cannot enforce the FQDN policy (wrong CNI / CRD absent) the apply fails loudly (`EgressProxy` → `Degraded`) and GitHub egress stays **denied** rather than opening wide — selecting an FQDN mode can only ever keep or tighten the posture, never weaken it.
> That holds only while the server stores the whole policy.
> An API server that does not know a field drops it and stores the rest, and a Calico Allow without its `domains` admits every address on TCP 443: open-source Calico has no such field.
> So the GMC writes these policies with strict field validation, reads the stored Calico policy back after every write, and deletes one whose Allow names no destination; the pool reports `Degraded` with reason `FQDNPolicyUnenforceable`.
> It also deletes another backend's policy before writing its own, and an open Calico one when an earlier step of the reconcile fails, so no unrelated failure keeps an open rule in force.
> The one exception is a pool whose base NetworkPolicy is missing: there the open rule is all that selects the pods, and removing it would open every port.
> Calico 3.29 and later also checks a permission on policy tiers, which the chart does not grant: it would let the GMC change any Calico policy in the `default` tier, for a backend most clusters never select.
> Where that check runs before the policy is looked up (3.29 to 3.31), a refused delete does not show that a policy exists.
> So with any backend but `calico` the pool is not `Degraded`, and its `Degraded` message says the policy could not be checked; a refusal that does show a stored policy still degrades it.
> The secure default `--fqdn-policy-backend=none` **rejects** an `FQDN`-intent `EgressProxy` at admission rather than guessing a mechanism.
>
> **The `gke` backend is additive-allow, so the base default-deny NetworkPolicy is a required invariant.** Unlike Cilium/Calico FQDN policies (self-default-denying), a GKE `FQDNNetworkPolicy` composes with a NetworkPolicy on the same pod as a **union** — it only *adds* an allow, it denies nothing on its own.
> GAG's fail-closed guarantee for `gke` therefore depends on the base standard NetworkPolicy (always emitted; GitHub-CIDR rule dropped, DNS-only allow kept) staying present alongside it: the `FQDNNetworkPolicy` only widens the union to permit GitHub, and if it is absent or unenforced GitHub egress stays denied by the base NP.
> A future refactor must not drop the base NP for the `gke` backend, or it opens egress.
> (`gke`-backend enforcement was validated on live GKE clusters; see the [Q245 plan](../plan/q245-fqdn-intent-backend-split.md).)
> See [network-architecture.md § CNI-native FQDN egress mode](network-architecture.md#cni-native-fqdn-egress-mode-opt-in-q208-q245) and the operator runbook [security-operations.md § Expressing GitHub egress by FQDN](../operations/security-operations.md#expressing-github-egress-by-fqdn-the-egresspolicymode-opt-in).

> **Pod placement is CR-author-settable, so per-tenant egress-IP *attribution* is a property of the cluster's policy layer, not of GAG alone (Q282).** A per-tenant egress IP is realized by pinning a tenant's pods to a node pool whose egress path (cloud NAT gateway, dedicated subnet) owns that IP — so the pod's **node** decides which IP its traffic leaves by.
> GAG passes placement through to the CR author in three places: `RunnerTemplate.spec.podTemplate` (a full `PodTemplateSpec`, always has), and — since Q282 — `EgressProxy.spec.scheduling` and `ActionsGateway.spec.scheduling`, each carrying `nodeSelector`/`tolerations`/`affinity`.
> This is **deliberate and not admin-gated**: choosing an egress path is a *feature* (tenants should not share a rate limit or a block radius).
> Stated precisely, since the symmetry with worker pods is only partial — in `proxyMode: Direct` worker placement already selects the egress IP with no gate, but in the **proxied default** it does not (NetworkPolicy forces worker traffic through the proxy, so the *proxy pool's* placement selects the IP).
> `EgressProxy.spec.scheduling` therefore *does* extend the capability to the default posture; gating it would still leave the direct-egress path open, and — see below — no *validating* gate on these fields can be sound anyway.
> What this means precisely: a CR author who retargets its pods onto another pool's egress path makes both tenants' traffic leave via one IP, so **attribution** no longer holds.
> **Isolation, RBAC, and the egress choke point are unchanged** — the pods still traverse the same default-deny NetworkPolicy and the same proxy.
> Operators who attribute traffic by source IP (a downstream firewall allowlist, an audit trail) and do not fully trust their tenant CR authors must constrain placement in the **pod admission layer**.
> Note that a validating *allowlist* of `nodeSelector` values is unsound — `affinity.nodeAffinity` supports `NotIn`/`DoesNotExist`, so "any pool but mine" is expressible — whereas pinning `nodeSelector` by **mutation** is sound, since Kubernetes ANDs it with `nodeAffinity` and affinity can only narrow.
> Ready-to-apply Kyverno and Gatekeeper samples: [admission-policies.md § Governing where GAG pods schedule](../operations/admission-policies.md#governing-where-gag-pods-schedule).
> The same layer is where a cluster that grants tenants `pods: create` must constrain placement anyway — GAG's NetworkPolicies select GAG-labelled pods, so an unlabelled tenant-created pod is selected by none of them.

> **Worker egress beyond GitHub is a platform-gated, deny-by-default opt-in (Q242 G.1).** By default the proxy carries GitHub's published endpoints only; in CIDR mode that set also takes in most of Azure's address space in 14 regions by address, and in FQDN mode the storage accounts GitHub publishes, by name ([the residual](#worker-exfiltration-to-azure-hosted-endpoints-inside-githubs-published-ranges)).
> A platform admin can allow a small, explicit set of **non-GitHub** destinations a v2 `EgressProxy` may forward to — by DNS host suffix (`spec.destinationFQDNs`) and CIDR (`spec.destinationCIDRs`) — so CI jobs reach their build dependencies without forfeiting per-tenant egress-IP attribution or the DNS-exfil containment.
> Because the `EgressProxy` is tenant-authorable, the destinations are **governed by a platform-owned allowlist**, not the CR's ownership: the GMC `--allowed-egress-fqdns` (suffix match) / `--allowed-egress-cidrs` (subnet containment) flags, which the chart sets from its `allowedEgressFQDNs`/`allowedEgressCIDRs` values, plus a validating webhook that **rejects** any destination not on the allowlist.
> **Both empty ⇒ deny-all-non-GitHub**, identical in spirit to the empty `--allowed-priority-classes` default (Q132/Q188).
> A referring gateway's `githubURL` host passes the same FQDN allowlist before the reconciler emits it into the FQDN policy or the CONNECT allowlist (Q1322): that field is tenant-authored too, and unchecked it was a second way to name a destination, one no admission path gated.
> The check is at reconcile because the binding is assembled from two or three objects and the allowlist can change after all of them are stored; a host it does not cover is named on `GitHubEgressIncomplete` (`GitHubHostNotAllowlisted`).
> The ActionsGateway and RunnerSet webhooks also return a warning when a write binds such a host to the pool, by the same verdict; a warning and not a rejection, since the reconciler stays the enforcement point and a stricter admission rule would need a major.
> Public GitHub needs no entry: the built-in host list is matched without regard to case, and the `www.github.com` spelling is emitted without one.
> The destinations widen one source into two enforcement surfaces (CIDR `ipBlock` / FQDN `toFQDNs` on the pod-egress policy, and the proxy CONNECT allowlist as defense-in-depth with DNS-rebinding revalidation on the CIDR path); GitHub stays implicit.
> This is a **deliberate, bounded relaxation** of the GitHub-only posture, accepted with the trade-offs recorded — the residual is that a compromised worker can exfiltrate to an allowlisted destination, which the allowlist bounds but does not eliminate; the docs therefore steer operators to an **in-cluster caching mirror** first and reserve the allowlist for what a mirror can't proxy.
> See the threat row below, [network-architecture.md § Worker egress to allowlisted non-GitHub destinations](network-architecture.md#worker-egress-to-allowlisted-non-github-destinations-opt-in-q242-g1), the operator runbook [security-operations.md § Worker egress destinations](../operations/security-operations.md#worker-egress-destinations-the-egress-allowlist), and the design [Q242 plan](../plan/archive/q242-g1-proxy-destination-allowlist.md).

> **A `noProxyCIDRs` entry must never route GitHub around the proxy.** The `EgressProxy`'s `noProxyCIDRs` entries are joined with commas into the AGC/worker `NO_PROXY` env var, so a tenant-authored entry like `github.com` (or an over-broad `.com`) would silently exclude GitHub from the proxy and defeat per-tenant egress-IP attribution.
> The GMC validating webhooks reject any entry that NO_PROXY-matches a protected GitHub host (shared guard: `gmc/internal/webhook/noproxy`), while still admitting the legitimate internal-destination entries (CIDRs, bare IPs, non-GitHub domain suffixes such as `svc.cluster.local`).
> The guard reads an entry the way the AGC's consumer does, Go's `net/http`: it splits on commas, treats `*` as every host, drops a `*.` or `.` prefix and a `:port` suffix before the domain-suffix comparison, compares a non-ASCII name in its IDNA form, and matches an address or CIDR against a GitHub host that is itself an IP literal.
> `TestMatchesAgreesWithNetHTTP` pins that reading against the client in a child process, so a toolchain whose parser changes fails the test (measured on go1.27.3).
> The guard is deliberately stricter than `net/http` in four places.
> A port-qualified entry matches whatever its port, because the guard is handed a host and not the port its traffic uses.
> The other three follow libcurl, which `git` and `curl` in a worker pod read the same variable through: a leading-dot entry matches the bare domain, a space or a tab separates entries as a comma does, and one trailing dot on the entry or the host is ignored.
> Those three were measured by hand against curl 8.7.1 on macOS and are not pinned by a test; the libcurl in a worker image and the Actions runner's own parser were not measured.
> The EgressProxy carries no `gitHubURL` of its own, so the protected set is the public GitHub hosts **plus the `gitHubURL` host (a GitHub Enterprise Server host included) of every referrer**, resolved through the uncached API reader from both directions (Q322): the `EgressProxy` write checks the gateways/RunnerSets that reference it, and the `ActionsGateway`/`RunnerSet` write checks the referenced proxy's `noProxyCIDRs`, so the bypass pair is rejected regardless of creation order (`gmc/internal/webhook/v2/noproxy_referrers.go`; unresolvable reads fail closed).
> Both directions resolve `ProxyObjectRef.namespace` and count a cross-namespace pair only where the proxy's `sharing.allowedNamespaces` grants the referrer's namespace, the binding the reconciler applies.
> An ungranted reference is admitted unread from the referrer side, because it wires nothing and judging it would tell a tenant what another namespace's proxy excludes; the `EgressProxy` write that adds the grant is where that pair is checked.
> On update each side judges only the pairs its own write can newly bind, so an object stored before the guard tightened at `v2.0.0` still takes an edit to an unrelated field.
> One accepted residual: a **CIDR/IP entry covering the addresses a GitHub hostname resolves to** is not detected.
> `net/http` never resolves a name before matching, so such an entry exempts nothing in the AGC; what the runner and job tooling in a worker pod do with one is unmeasured, and GitHub's published ranges rotate, so an in-tree IP blocklist would rot (operator responsibility).
> The runbook for the rejection: [troubleshooting.md § `proxy.noProxyCIDRs` rejected](../operations/troubleshooting.md#noproxycidrs-rejected-entry-would-bypass-the-proxy-for-github).

> **The GMC's own `NO_PROXY` defaults exempt the API server, not a network range (Q465).** The same `NO_PROXY` var carries a platform-authored half that the GMC appends to every tenant's entries, and it is subject to the identical rule: whatever it lists escapes the tenant's egress proxy and so escapes egress-IP attribution.
> The mandatory set is therefore **DNS names plus one address**: `svc.cluster.local` and `kubernetes.default.svc` (in-cluster names, not publicly resolvable), `localhost`/`127.0.0.1` (the pod's own loopback), and — for the AGC only — **this cluster's API server ClusterIP**, read from the GMC's own `KUBERNETES_SERVICE_HOST` and emitted as a single bare address.
> The API server entry cannot be dropped: client-go's in-cluster config dials by IP, so without it a proxied AGC CONNECTs to the API server through the tenant's proxy, fails to verify the proxy CA, and crash-loops.
> It also cannot be a hardcoded range — the ClusterIP differs on every distribution.
> It was previously written as the kubeadm Service CIDR `10.96.0.0/12`, which was **both a correctness bug and a widening**: wrong (so broken) on every managed distribution, and on a cluster whose pod or node addresses fall inside that range it exempted arbitrary unrelated traffic from the proxy.
> Worker pods get a strictly smaller set (no API server entry at all — they hold no kubeconfig and run with `automountServiceAccountToken: false`).
> `TestBuildNoProxy_DefaultsAreMinimal` pins the exact set, so widening it is a deliberate edit rather than a drift.

> **Cross-namespace proxy sharing is provider-consented and deny-by-default (Q166, M4).** A v2 `proxyRef`/`defaultProxyRef` may name an `EgressProxy` in another namespace, but naming it authorizes nothing.
> Consent is **provider-side**: the proxy owner lists consumer namespaces in `spec.sharing.allowedNamespaces`, mirroring Gateway API's `ReferenceGrant`, where the grant lives in the target namespace.
> **Absent or empty `sharing` denies**, so a namespace never gains reach because a field was left unset, and every reference that predates the feature keeps resolving in its own namespace exactly as before.
> An unconsented reference fails closed with `ProxyShareNotGranted` and no wiring at all: no NetworkPolicy peer, no CA, no worker pod.
> A reference to a proxy that does not exist in the other namespace reports the same reason and message, so a tenant cannot learn from its own gateway's status which proxy names another namespace holds; the GMC log records which it was (Q1323, `TestV2_ProxySharing_MissingAndUngrantedCrossNamespaceRefsReadAlike`).
> A projection's name joins the provider namespace and proxy name with `-`, so (`a-b`, `c`) and (`a`, `b-c`) derive one name; the GMC refuses to overwrite a projection only when its labels name another pool that exists, derives the same name and grants that namespace, healing any other label so a tenant cannot learn from its own projection which pools another namespace holds, and every reader, the GMC's and the AGC's, accepts a projection only when its `proxy-namespace` and `proxy-name` keys name the pool it is resolving, so a collision fails one reference closed rather than wiring it to the other pool (Q1323).
> Three surfaces enforce it rather than one: the controller's consent check gates provisioning; the **provider's** ingress admits a granted namespace through a single peer carrying both a `NamespaceSelector` and a `PodSelector`, which AND (two separate peers would OR and admit every pod in that namespace *and* every workload pod cluster-wide); and the consumer's egress peer is emitted only for a consented reference.
> Traffic needs both halves, so neither side alone opens a path.
> What sharing *does* surrender is per-tenant egress **attribution**, since a shared proxy is a shared egress identity, which is why it suits cooperating tenants or a platform-operated central pool and not mutually-distrusting ones.
> Trust distribution is a **ConfigMap, not a Secret**: only the proxy's public certificate crosses the namespace boundary, and the private key never leaves the provider.
> Withdrawing a grant deletes that ConfigMap and removes the ingress peer, so revocation is real rather than a stopped refresh.
> See [appendix-h §H.9](appendix-h-v2-api-decomposition.md#h9-cross-namespace-proxy-sharing) and the operator runbook [security-operations.md § Sharing an egress proxy across namespaces](../operations/security-operations.md#sharing-an-egress-proxy-across-namespaces).

| Threat Vector | Impact | Mitigation Strategy |
| --- | --- | --- |
| **Unauthorized Cross-Namespace Proxy Use** (egress through another tenant's pool) | High | A cross-namespace `proxyRef` resolves only with **provider consent** (`EgressProxy.spec.sharing.allowedNamespaces`); absent or empty sharing denies, so the pre-M4 same-namespace-only posture is both the default and the unset case. A consumer-side name alone never authorizes the reference: it fails closed with `ProxyShareNotGranted` and the controller wires nothing. Enforcement is dual-side and independent: the provider's NetworkPolicy ingress admits only workload pods in granted namespaces (both selectors in **one** peer, so they AND), and the consumer's egress peer is emitted only for a consented reference; traffic needs both. The proxy's **public certificate only** is distributed, as a ConfigMap, into granted namespaces. The private key never leaves the provider namespace, so a shared proxy cannot be impersonated by a consumer. Revoking a grant deletes the projection and drops the ingress peer, both on the GMC's `EgressProxy` watch, so no new connection from the consumer's workers is admitted from that moment. The consumer's own `Ready`/`Degraded` conditions are bounded rather than instant where the AGC owns them: a `RunnerSet`'s `proxyRef` is resolved against a ConfigMap the AGC may `get` but not `watch` (RBAC has no label selector, so a watch could not be narrowed to the labelled shares), so it re-checks on a one-minute cadence instead. Enforcement leads and reporting follows (Q999). Residual, and inherent to the feature: sharing surrenders per-tenant egress-IP **attribution** between the cooperating namespaces, which is why the field is documented for cooperating tenants and platform pools rather than mutually-distrusting ones. |
| **Host Namespace Escape via Malicious Workflow** (Container Breakout) | Critical | Enforced in three layers. (1) The AGC unconditionally sets `hostPID: false`, `hostNetwork: false`, `hostIPC: false`, and `automountServiceAccountToken: false` on every worker pod, overwriting tenant `PodTemplate` values at pod-creation time. (2) The GMC stamps `pod-security.kubernetes.io/enforce` on the tenant namespace at provisioning time, with the level chosen by `ActionsGateway.spec.securityProfile` — see [§5.3](#53-security-profiles-and-the-privileged-opt-in). The default `baseline` blocks privileged containers, hostPath, dangerous capabilities, and host namespaces via the in-tree PodSecurity admission plugin; no external policy engine is required. (3) Sandboxed container runtimes (Kata Containers, gVisor) are supported via `runtimeClassName` in the `PodTemplate` — optional but strongly recommended for tenants who select the `privileged` profile. See [Appendix B](appendix-b-worker-isolation.md) for tradeoffs. |
| **Node Escape Reaching a Co-Scheduled Control-Plane Pod** | Critical | A worker that escapes onto its node can read every credential on that node. If the GMC, an AGC, a proxy, or a cache shares the node, one compromised node becomes cluster-wide or GitHub-level access. The GMC pod, and every AGC and egress proxy pod the GMC builds, carry a required pod anti-affinity against worker pods (`actions-gateway/component: workload` with `app.kubernetes.io/component: runner`) in every namespace, appended after any tenant `spec.scheduling` so a tenant cannot remove it. The scheduler enforces a required term from both sides, so a new worker also avoids a controller's node. The platform can turn it off with the chart value `controllerWorkerSeparation: none` (GMC flag `--controller-worker-separation`), for clusters with one schedulable node. A worker template setting `nodeName` or another `schedulerName` would bypass the default scheduler and with it the rule, so a namespaced `RunnerTemplate` may set neither: the GMC webhook refuses both and the AGC clears both from a stored one (Q1347). A `ClusterRunnerTemplate` is platform-authored and keeps both. The cache, mirror, Athens and Dragonfly scheduler and seed peer manifests under `deploy/` carry the same term; the GMC flag does not reach them, and a kustomize patch removes it. Separate pools remain the recommendation, since GAG creates none: taint the worker pool, give no control-plane pod the toleration, and pin workers to that pool with a `nodeSelector`. Operator procedure and a live check: [security-operations.md § Keep GAG's control plane off worker nodes](../operations/security-operations.md#keep-gags-control-plane-off-worker-nodes). |
| **Supply-Chain Compromise of Worker Image** | High | `WorkerImage` should be digest-pinned; the GMC-injected AGC/proxy images are digest-pinning-*enforced* at startup and the GMC's own image at chart-render time. CI runs `govulncheck` + `trivy` on every PR; release images are multi-arch, keyless-`cosign`-signed with per-architecture SBOM and SLSA build-provenance attestations. Full scanning / signing / provenance detail: [see below](#supply-chain-compromise-of-the-worker-image). |
| **Cross-Job Code Contamination** | High | Enforce absolute 1-Job-Per-Pod isolation. Avoid reusing volumes or host paths between worker pods. Use ephemeral, `emptyDir` volumes for workspace storage. |
| **A Runner Credential Outliving Its Worker** (scale-set JIT-config Secret) | Medium | Each scale-set worker mounts a per-job Secret holding its runner's JIT config. Once the pod exists it becomes the Secret's only owner, so the garbage collector deletes the Secret whenever the pod goes: reaped, drained, or deleted by hand (Q1154). Before that the RunnerSet owned it, and a job completion, the only other reclaim, reads the Secret's name off a pod that may already be gone. The handover is best-effort: if it fails, the RunnerSet keeps ownership, and the Secret is reclaimed by the job's completion when it can find the worker, and otherwise only when the RunnerSet is deleted. |
| **A Job Using Its Own Runner Credential** (scale-set JIT config) | Medium | A worker's job can read the JIT config the per-job Secret mounts, and every other credential the pod holds; the full list is in [secure-multi-tenant-oss-ci.md § Credentials a job can read](../plan/secure-multi-tenant-oss-ci.md#credentials-a-job-can-read). The JIT config is the only one the AGC issues. It belongs to one ephemeral runner in the `RunnerSet`'s own scale set, and the pod holds no registration token or App token, so it cannot register another runner. A class drawn per `RunnerSet` already bounds it, and GAG's `generatejitconfig` request carries no scope that could be narrowed for an untrusted class. Accepted. Whether the credential can open a second session or take a second job while its own runs is unmeasured ([Q1329](../queue/Q1329.md)). |
| **AGC Token Compromise** | High | The AGC never saves plaintext keys to disk. GitHub App private keys are mounted as read-only volumes with restrictive file permissions (0400). |
| **Token Exchange over a Plaintext Channel** | High | Minting a GitHub App installation access token POSTs an App-JWT (signed with the tenant's RSA/Ed25519 private key) to the token-exchange endpoint and receives a short-lived installation token in the response — both are credential material that a non-HTTPS channel would expose to any on-path observer. The endpoint host is `GITHUB_API_BASE_URL`, which the GMC derives from the gateway's `spec.gitHubURL` and injects on the AGC `Deployment` (Q506); the AGC's own default when it is unset is `https://api.github.com`. Because `gitHubURL` is validated `^https://` at admission, the derived base is always HTTPS. Historically *any* value was accepted, including a plaintext `http://` URL. The token provider now **rejects a non-HTTPS `GITHUB_API_BASE_URL` by default** (validated at AGC/probe startup, so a misconfiguration fails fast rather than leaking on first mint) — TLS for this leg is secure-by-default, not opt-in. The legitimate dev/test case (the e2e suite points the AGC at an in-cluster `fakegithub` over plaintext) is preserved via an **explicit opt-in**: the AGC permits a plaintext base URL only when the stub env (`STUB_AUTH_URL`) is set — a signal a production AGC never carries (it reaches a GMC-provisioned AGC only via `AGC_EXTRA_*` under the testing-only `--allow-agc-extra-env` flag) — and logs the relaxation at startup. The probe and the live egress-IP test pass no opt-in, so they always require HTTPS. The error names the offending URL but never any token/JWT material. See [security-operations.md § GitHub API base URL must be HTTPS](../operations/security-operations.md#github-api-base-url-must-be-https). |
| **GitHub-App-Key Exfiltration via AGC apiserver Egress** | Medium | The AGC apiserver egress rule allows ports 443/6443 with **no `to:` restriction** because the post-DNAT apiserver IP is unpredictable — any-destination is the secure default. Blast radius is bounded (read-only 0440 key mount, no worker apiserver egress, digest-pinned non-root AGC); operators with a stable apiserver CIDR can opt into `--apiserver-cidrs` scoping. Rationale, per-cloud guidance, and the auto-narrowing verdict: [see below](#github-app-key-exfiltration-via-agc-apiserver-egress). |
| **Credential Leak via Logged Error Bodies** | Medium | The AGC, broker client, and probe interpolate upstream GitHub HTTP response bodies into errors that callers log. Some of these bodies carry credential material — the runner-token endpoint's 200 body holds an access token, and `generate-jitconfig`'s body holds the runner JIT registration credential plus RSA key. Before any upstream body is placed into an error, log line or Event it passes through a single shared redactor (`githubapp.SanitizeBody`) that strips credential-shaped substrings (GitHub `gh*_`/`github_pat_` tokens, JWTs, `access_token`/`encoded_jit_config`/`private_key`/`secret` JSON values, and long opaque base64 blobs) and caps the result. Redaction runs before capping so a secret straddling the cap boundary cannot survive in the truncated tail. That includes the provisioner's run-status, re-run and force-cancel errors, whose text also reaches a tenant-namespace Event (Q1327, `TestRESTErrors_UpstreamBodyIsSanitized`). No secret is ever logged directly; this control hardens the indirect path. |
| **Eviction-Retry API Misuse** | Medium | The AGC calls `POST /repos/{owner}/{repo}/actions/runs/{run_id}/rerun-failed-jobs`, or `POST /repos/{owner}/{repo}/actions/jobs/{job_id}/rerun` for one job killed for memory, using the tenant's installation access token when a worker pod is evicted or its runner is killed, and `POST .../actions/runs/{run_id}/force-cancel` when a job is abandoned before its worker started. Both require the App's **`Actions: write`** permission, which the gateway holds only for this automatic recovery: everything else it does on the Actions permission is a read, and runner registration needs write on a separate permission (`Self-hosted runners` for an organization, `Administration` for a repository). An operator may withhold `Actions: write` and set `maxEvictionRetries: 0`, giving up automatic recovery ([tenant-onboarding § Running with `Actions: Read-only`](../operations/tenant-onboarding.md#0a-create-the-app-web-ui)). The blast radius is bounded: the installation token is scoped to the GitHub App's installation on a specific organization or repository, so the AGC cannot re-run jobs belonging to other tenants or organizations. The `run_id` originates with GitHub in both acquisition tiers — from the job payload delivered by the broker (classic), or from the `workflowRunId` on the scale-set assignment message, which the provisioner records on the worker pod at creation and reads back on eviction (scale-set, Q417). A job ID is never stored: it is read from GitHub's own job list for the run, matched on the killed worker's runner name. The AGC never fabricates a run ID, and an absent or malformed identity is refused rather than defaulted (no re-run is attempted, and `actions_gateway_eviction_recovery_identity_unknown_total` increments). Out-of-memory recovery acts on the identity a worker's job start recorded, not the one its pod was created with, except on a pod that names no runner for a start to match (Q1389). It does not authenticate a stored one either: the identity is kept in worker pod annotations and the set's `scaleset-*` ConfigMaps in the tenant namespace and trusted on read, so whoever can patch pods or update ConfigMaps there can point a re-run or force-cancel at another run, an accepted residual [bounded below](#recovery-state-in-the-tenant-namespace-is-trusted-on-read). To prevent abuse of the retry path by the AGC itself (e.g. a compromised AGC looping re-runs), `maxEvictionRetries` caps the number of automatic retries per run — keyed by run ID alone, so the cap is shared across both tiers rather than doubled — and is enforced before the API call is made. The scale-set path additionally claims each evicted pod under an optimistic lock before calling GitHub, so a re-run is attempted at most once per evicted pod even across AGC replicas. Operators should monitor `actions_gateway_eviction_retries_exhausted_total` to detect abnormal eviction patterns. |
| **A Forged Out-of-Memory Condition** (Q1403) | Low | A failed job's record and Event repeat what a pod condition of type `oom.actions-gateway.com/<container>` says ran out, and anyone who can write `pods/status` in the namespace can write one: no Kubernetes `edit` or `admin` role, but GKE's `roles/container.developer` (its role reference, 2026-11-24), and a job that has escaped onto its node for that node's pods. A worker's own job cannot write one, having no service-account token, but an unsandboxed `privileged-dind` job can cause a false one on another tenant's pod. A taken-over reporter can cause them too, its agent for its node's pods and its controller for any ([who could forge the answer](../plan/q1403-oom-kill-reporter.md#who-could-forge-the-answer-r9)). So the condition changes an action only where it cannot be forged by any of those but the reporter itself: `ActionsGateway.spec.oomRetryPolicy`'s default, `Auto`, acts on it only in a namespace the reporter chart's guard binding selects, whose policy denies a write of the condition by anyone but its controller, the kubelet and a cluster administrator included. Set by hand where no guard applies, `UseReportedLimit` lets a forged reason above the container withhold a raise and a re-run the job would have had, and get it none it would not ([04 §4.2](04-operational-flows.md#acting-on-the-limit-a-pod-condition-names-q1406)). Reading the guard needs the GMC to get, list and watch ValidatingAdmissionPolicies and their bindings cluster-wide, which it does not write. In the record it qualifies only a kill the pod's status shows, which the same writer could write before, and is repeated in the AGC's words, attributed to a pod condition, with its message never copied ([04 §4.2](04-operational-flows.md#the-limit-a-pod-condition-names-q1403)). The raw type and reason of every condition stay in the record's JSON, as before. |
| **A Taken-Over Kernel Log Reader** (Q1407) | Low | Only where the oom-reporter chart's `kernelLog.enabled` is set, which is off by default. The reader is a container in each node agent's pod: the node's uid 0 in the agent's group, every capability dropped but `CAP_SYSLOG`, no privilege escalation, a read-only root filesystem, `RuntimeDefault` seccomp, no service-account token (the pod automounts none, and the agent's is projected into the agent's container alone), no `hostPath` and no device. Taken over, it reads the node's whole kernel log, any tenant's process names and sizes in each kill's dump among it; it can clear that log for later `syslog(2)` readers, take lines from a `/proc/kmsg` reader, and, where `kptr_restrict` is 0 or 1, read the kernel's addresses from `/proc/kallsyms`, which eases writing a kernel exploit. As the host's uid 0, a runtime or kernel escape leaves it root on the node, where the agent is not. It hands the agent 57 bytes per kill over a socket in a shared memory-backed `emptyDir`: a pod UID, a container ID, a level and a time, never text, so a taken-over reader can put false lines in its own node's report and take nothing out of it. A job can name its own cgroups so that the kernel prints keys of its choosing in its kill's line; the reader takes only the full form the kernel prints and refuses the rest ([the refusals](../plan/q1403-oom-kill-reporter.md#the-kernel-log-as-an-option)), which leaves a false line about the job's own pod. The controller writes a line's limit only where the counters name none, as a `Log` reason that replaces nothing but `Unknown` and that the AGC repeats in the failed job's record and never acts on, so a false line can change what a condition and an Event on its node's pods say, and no action. |
| **DNS Exfiltration Side-Channel** (Unattributed Egress) | Medium | All three per-tenant NetworkPolicies confine port-53 egress to **cluster DNS only** — three OR'd peers (kube-dns, node-local-dns, and the `169.254.0.0/16` link-local block) — closing direct access to any resolver while preserving legitimate resolution. It confines the resolver, not the names: cluster DNS still recurses arbitrary names upstream, an accepted residual. Enforced only by a policy-aware CNI. Full peer breakdown and Q229 verification: [see below](#dns-exfiltration-side-channel-containment). |
| **Proxy as Traffic Interception Point** | Medium | The proxy only handles CONNECT tunneling and does not terminate TLS. It cannot inspect or modify the encrypted payload between the AGC/worker and GitHub. Proxy pods run with a read-only root filesystem and no elevated capabilities. |
| **Worker Exfiltration via an Allowlisted Non-GitHub Destination** (deliberate, bounded relaxation — Q242 G.1) | Medium | Exists **only** when a platform admin opts in to non-GitHub worker egress; the tenant-authorable destinations are gated by a **platform-owned** allowlist (both empty = deny-all-non-GitHub) enforced by webhook plus dual-surface NetworkPolicy/CONNECT gates, with per-tenant attribution and the port-53 confinement preserved. Full trade-off record: [see below](#worker-exfiltration-via-an-allowlisted-non-github-destination). |
| **Worker Exfiltration to Azure-Hosted Endpoints inside GitHub's Published Ranges** (default posture, accepted residual, Q1253) | High | Not mitigated by default. In direct and CIDR mode, GitHub's `/meta` `actions` key is admitted on 443 and covers at least 97% of Azure's public IPv4 space in 14 regions, so a compromised worker can reach an endpoint any Azure customer rents there; FQDN mode admits only the storage accounts GitHub publishes, unless the platform sets `githubBlobEgress: Wildcard`, but those accounts share addresses with other customers'. Read from public data on 2026-11-12, not probed from a cluster. Bound and what narrows it: [see below](#worker-exfiltration-to-azure-hosted-endpoints-inside-githubs-published-ranges). |
| **Cross-Tenant Proxy CA Trust** | Medium | The egress proxy's TLS cert is a self-signed, non-CA leaf the GMC issues for the proxy Service's in-cluster DNS names and stores in the `<proxy>-proxy-tls` Secret beside it. The AGC pins this CA explicitly (via its trust pool) rather than trusting the cluster's root store, and worker pods install the same CA into a combined `SSL_CERT_FILE` bundle so Runner.Worker's .NET HttpClient accepts the proxy handshake. The cert (`tls.crt`) is projected into both AGC and worker pods via an `Items: [tls.crt]` Secret volume; the private key (`tls.key`) is mounted *only* into the proxy pod itself, so a runner compromise does not yield the ability to forge a proxy cert. Trust is tenant-scoped: each tenant's CA is independent, so a compromised CA in one namespace cannot mint a cert trusted by another tenant's AGC or workers. A shared pool is the one place the cert crosses a namespace boundary, so the GMC re-issues a Secret holding anything but the shape it issues (a second certificate, a CA, another SAN, or a cert not paired with `tls.key`) and projects only that one re-encoded leaf into consumer namespaces: whoever can write the provider's Secret cannot hand a consumer a root that signs for a GitHub host (Q1324). The proxy's CONNECT listener pins a **TLS 1.2 minimum** explicitly (matching the metrics listener) rather than inheriting the Go default — the worker→proxy leg carries every tenant's GitHub-bound traffic, so its TLS floor is a tenant-isolation boundary and is stated in code, not left implicit (Q127). A gateway may **add** one more root — the private CA fronting a GHES appliance, via `spec.githubCABundleRef` (Q536) — and only ever add: the pool is seeded from the system roots and extended, never replaced, so no supplied bundle can narrow what the AGC will validate. That widening is tenant-scoped in the same way as the proxy CA (it reaches that gateway's own AGC pod and worker pods and nothing else), and it is authored by the same party that already chose `githubURL`, which is the endpoint the trust applies to. |
| **Per-Tenant Metrics Scrape Interception / Unauthorized Read** | Low | The per-tenant AGC and proxy serve `/metrics` over **mutual TLS** on `:8443` (Q69): the listener requires a client certificate signed by that tenant's metrics CA, and there is no bearer-token or `insecureSkipVerify` fallback. The GMC generates a per-tenant metrics PKI (CA → server leaf with the proxy/AGC Service DNS names as SANs, client leaf for the scraper) and writes two Secrets — the server bundle (`actions-gateway-metrics-tls`, mounted into the AGC/proxy pods) and the scraper client bundle (`actions-gateway-metrics-client`, published for the monitoring stack, never mounted into the workload pods so a runner compromise cannot read it). Each tenant's CA is independent, so a client cert from one tenant cannot scrape another's endpoints, and an in-cluster attacker without the client cert cannot read a tenant's metrics or impersonate the endpoint. The metrics port is reachable on ingress only from namespaces labelled `metrics: enabled` (the per-tenant NetworkPolicy metrics-scrape rule, L-8). Scrape wiring is **opt-in** (`metrics.serviceMonitor.enabled`, default off): when on, the GMC creates a per-tenant `ServiceMonitor` for the proxy and AGC presenting the client bundle and verifying the server cert via `serverName` + `ca` — no `insecureSkipVerify`. The metrics Services exist regardless of the toggle; only the scrape config is gated. See [observability.md § Scraping per-tenant AGC and proxy metrics (mTLS)](../operations/observability-metrics-access.md#scraping-per-tenant-agc-and-proxy-metrics-mtls). |
| **Egress IP Change Mid-Session** | Low–Unknown | GitHub's broker protocol is token-based, not IP-bound. Session IDs and bearer tokens carry no IP affinity, so rotating across proxy pods mid-job is expected to work. The Twirp log stream is naturally sticky (long-lived HTTP/2 connection stays on one proxy pod once open). Impact is unknown because GitHub's abuse detection heuristics are undocumented. **Early mitigation: the [Milestone 1](06-implementation-phases.md#milestone-1-wire-protocol-probe-days-14) wire protocol probe explicitly tests broker API calls routed through a multi-pod proxy pool to confirm GitHub does not reject or flag IP variance across `CreateSession → GetMessage → AcquireJob`.** If the probe surfaces a problem, `ClientIP` session affinity on the proxy Service is the low-effort fallback; explicit per-goroutine proxy assignment is the higher-fidelity option if needed. |
| **Proxy Pool Exhaustion** (DoS via proxy saturation) | Medium | HPA `minReplicas` ensures a floor of available capacity. The `PodDisruptionBudget` prevents draining all replicas simultaneously. The platform-owned namespace `ResourceQuota` caps proxy pod count so a misconfigured `maxReplicas` cannot consume cluster CPU. The GMC also surfaces two non-blocking status conditions (Q82): **`ProxyQuotaPressure`** (warning — the pool cannot scale to `maxReplicas` within the quota's remaining headroom) and **`ProxyQuotaExceeded`** (error — replica creates are being rejected by the quota now). They turn a silent ceiling (the HPA wedging at `FailedCreate` under load) into operator-visible signals — each also exported as a gauge for alerting — without rejecting the config (the quota stays the enforcement point). |
| **Denial of Service via Resource Exhaustion** | Medium | The namespace `ResourceQuota` is **platform-owned** — the platform admin sets it on the tenant namespace and GAG operates within it without ever creating or mutating it (Q130). It is the hard cap: a tenant-authored quota was removed pre-1.0 because the tenant could simply raise it. CPU/Memory limits are also defined in the `RunnerGroup` CRD spec. Rogue workflows cannot exceed the tenant quota. Both the GMC and the AGC hold **read-only** (`get`/`list`/`watch`) access to `resourcequotas` so they can compute the proxy and worker quota conditions respectively (Q82); both deliberately hold **no** quota-write verb, keeping least privilege intact (partially subsumes Q122) — they observe the quota but can never create or relax it. The AGC additionally surfaces **`WorkerQuotaPressure`** (warning — workers can't scale to `maxWorkers` within headroom) and **`WorkerQuotaExceeded`** (error — the quota can't admit another worker pod) on each `RunnerGroup`, complementing Q59's configured-ceiling admission gate. The worker footprint behind both conditions — and behind the pre-claim quota gate and the scale-set capacity integer, which share one calculation — matches Kubernetes' own effective-request arithmetic: regular containers and **native sidecars** summed, plain init containers as a `max()` floor, plus `RuntimeClass` pod overhead (Q450). Counting containers alone under-counted a DinD or Kata worker by its sidecar's entire ask, so the gate admitted jobs whose pods the quota then rejected. The footprint also spans the **storage** keys Kubernetes charges through its PVC evaluator (Q453) — `ephemeral-storage`, and the `persistentvolumeclaims` / `requests.storage` (plus per-`StorageClass`) charge of every generic ephemeral volume. Those fail *later* than compute keys, since the PVC is created after the pod is admitted: an uncounted one left a Kata worker `Pending` on an unbound volume holding an already-claimed job. A shape with no such volumes is charged nothing on those keys, so an unrelated `persistentvolumeclaims` ceiling cannot starve it. |
| **Cross-Tenant Pod Preemption via PriorityClass** | High | `priorityClassName` stamps a **cluster-scoped** `PriorityClass`, so the platform owns which classes a tenant may reference: the GMC webhook rejects any name not on `--allowed-priority-classes` (empty = forbid all, the secure default; optional additive, fail-safe ConfigMap source). Both tenant-reachable routes are gated on every tenant-authored kind — `priorityTiers[]` (v1 `ActionsGateway`, v2 `RunnerSet`) and `podTemplate.spec` (v1 `ActionsGateway`, v2 `RunnerTemplate`) — the latter otherwise admitting `system-cluster-critical` from any namespace. Platform should create allowlisted classes `preemptionPolicy: Never` unless cross-tenant preemption is intended. Infra pods (`EgressProxy`/`ActionsGateway` `spec.scheduling.priorityClassName`) are gated by a **separate, disjoint** allowlist `--allowed-infra-priority-classes` (Q284), which takes the same watched-CR augmentation (Q298) behind a four-point disjointness check. Every AGC and proxy pod that names no class gets the GMC's `--control-plane-priority-class` (chart-created, `preemptionPolicy: Never`), and the GMC refuses to start, or to apply an allowlist edit, while any class a worker can reach (each worker allowlist entry and the `globalDefault` class) is not below every control-plane class, so no worker can preempt a controller (Q1351). **Closed (Q132 v1 tiers, Q289 podTemplate + v2 RunnerSet tiers; Q284 infra allowlist; Q1351 value order); watched-CR source Q188/Q492, infra parity Q298.** Full detail: [see below](#cross-tenant-pod-preemption-via-priorityclass). |
| **Cross-Tenant Job Acquisition via a Shared Scale-Set Name** | High | A `ScaleSet` set's first `runnerLabel` is its scale-set *name*, and the AGC adopts a scale set by that name against the Actions service its gateway's `githubURL` reaches, so the name is unique per GitHub org/enterprise/repo and **not** per namespace. Two `RunnerSet`s under one org sharing a first label are two AGCs driving one scale set, each acquiring the other tenant's jobs into its own namespace, quota, and egress IPs. The uniqueness guard was namespace-scoped and could not see it; it is now keyed on the gateway's GitHub binding and enforced cluster-wide, from **both** admission paths (the label is on the `RunnerSet`, the scope on its gateway, so either object can complete the pair, the same shape as the Q322 `noProxyCIDRs` guard). Unverifiable reads fail closed, scope comparison is lossy toward rejecting, and a cross-tenant conflict is withheld from the rejection message (logged for the admin) so it cannot be used to enumerate other tenants. `Classic` sets register no scale set and are unaffected. Admission only fires on a write, so the GMC's gateway reconciler re-checks the same inventory every reconcile and reports a pair that predates the guard on the advisory `ScaleSetNameCollision` condition, a Warning Event, and the `actions_gateway_scale_set_name_collision` gauge (Q849). A `RunnerSet` and its gateway created at the same moment can both be admitted: an accepted residual, since the webhook refuses the update the GMC passes a raced gateway through before provisioning it, whether or not it arrived carrying the finalizer, and the established one reports it (Q1325, Q1358). A renamed or deleted set's name stays reserved while the AGC runs the jobs left on its scale set and deletes it at GitHub (Q1344). A name released any other way, at the deadline above all, can still pass its queued jobs to the next tenant that claims it, which the operator step covers. **Closed (Q791 admission, Q849 reconcile).** Full detail: [see below](#cross-tenant-job-acquisition-via-a-shared-scale-set-name). |
| **Cross-Tenant Deletion of a Runner Record by First-Label Overlap** | Medium | A runner is named `<scale set>-<job UUID>`, so a set labelled `ci-linux` has records that also start with `ci-`. The start-up sweep used to delete by that prefix, which let a tenant naming `ci` delete another tenant's offline record, and cost that tenant a job with no visible failure. The sweep now deletes only a name whose remainder is a job UUID and an optional attempt, which covers a pair already running. Tested against the fake GitHub server only. Full detail: [see below](#cross-tenant-deletion-of-a-runner-record-by-first-label-overlap). |
| **Cross-Tenant Collision on a `RunnerSet` Name** | None | No longer a threat. The classic agent pool derived an agent Secret and a GitHub runner name from the CR name, and two pools on one name deregistered each other's runners, so admission refused the pair (Q1011). That pool is gone (Q264), and with it the guard (Q1273): what GitHub sees is the first `runnerLabel`, which the [scale-set name guard](#cross-tenant-job-acquisition-via-a-shared-scale-set-name) keeps unique per scope, and everything else a set's name reaches is scoped by its namespace. Tested against the fake GitHub server only. Full detail: [see below](#cross-tenant-collision-on-a-runnerset-name). |

### Recovery state in the tenant namespace is trusted on read

The re-run and force-cancel calls take their target from state the AGC wrote earlier: the run ID and repository annotations on a worker pod, and the parked re-runs, budgets and [unfinished claims](04-operational-flows.md#a-recovery-its-process-did-not-finish) in the set's `scaleset-failures-<set>`, `scaleset-guards-<set>` and `scaleset-recovery-claims-<set>` ConfigMaps.
Validation is syntactic only, and nothing ties a stored identity to an assignment the scale-set session delivered, so the AGC acts on whatever a writer of that state names.
Measured (Q1327, `TestPendingRerun_ActsOnTheRunTheLedgerNames`): a parked entry naming a run in another repository was re-run there, past a budget stored beside it as spent.

**Who can write it.** In source, three parties: the AGC's own ServiceAccount; the GMC, whose `gmc-tenant-resource-guard` admits any ConfigMap write in a marked tenant namespace; and whatever tenant RBAC the operator grants.
Worker pods run without a ServiceAccount token, so job code cannot.

**What bounds it.** The call carries the tenant's own installation token, so it reaches only repositories that tenant's GitHub App installation covers, never another tenant's.
The budget is no bound against such a writer, because it is stored in the same ConfigMap.
Where every principal with ConfigMap update or pod patch in the namespace can also read the App key Secret or create a pod under the AGC ServiceAccount, the writer could mint the token itself and nothing is crossed.

**Accepted residual.** A principal holding ConfigMap update or pod patch in a tenant namespace and not the App key can re-run or force-cancel any run that tenant's installation reaches.
Grant those verbs as you would the App key.

### What the AGC's namespaced grants are for

Every grant in `agc-tenant-role` is confined to the tenant namespace by its `RoleBinding`, and several are narrower than the reconciler's work would suggest.
The reason for each narrow one:

| Kind | Verbs | Why it is that narrow |
|---|---|---|
| `secrets` | `get`, `create`, `patch`, `delete` | The provisioner stages each job's JIT config in a Secret, hands it to its worker pod with a `patch` of the owner reference, and deletes it when the job is over. `get` also serves the worker-image pull-secret read and the proxy client-certificate read. `list` and `watch` are withheld, so a compromised AGC cannot enumerate the namespace's Secrets, though it can still read one whose name it knows, by `get`, by an empty `patch`, whose response returns the Secret, or by a `delete`, whose response can (with foreground propagation, for one; measured on envtest, Kubernetes v1.35.0, 2026-12-27) ([§5.1](#gmc-privilege-escalation-blast-radius-and-compensating-controls)). `update` is withheld because nothing calls it; `patch` can still change a Secret's data, so that removes an unused verb and not the ability to write. |
| `serviceaccounts` | `get` | The worker-image registry read presents the worker ServiceAccount's `imagePullSecrets` when the pod template names none ([below](#the-registry-read-behind-runnerversiontooold)). |
| `configmaps` | `get`, `create`, `update` | The per-`RunnerSet` guard ConfigMap that persists a scale-set listener's concluded-job state across a hard kill. Reads are uncached, with no informer, so there is no `list` or `watch`; the ConfigMap is owner-referenced to its `RunnerSet`, so deletion is the garbage collector's. |
| `pods` | `get`, `list`, `watch`, `create`, `patch`, `delete`; `pods/status` `get` | `patch` writes metadata-only annotation stamps: the reaper's deletion-reason mark, the scale-set eviction-recovery claim, and the job-completed-at reap deadline. Never a spec or status write. |
| `events`, core group | `get`, `list`, `create`, `patch` | `create` and `patch` are needed in both groups, because the recorder writes `events.k8s.io/v1` Events, which a core-only grant leaves silently 403'd. `get` and `list` serve the capacity gate's elastic-cluster path, which reads a stuck worker pod's own Events to learn whether the cluster autoscaler declined to add a node for it; without them that path fails open, never gating, rather than erroring. They are core-only because the two groups serve one underlying store. `watch` is withheld, because the reads are field-selected to one pod at a time, uncached, with no Event informer. |
| `events` (`events.k8s.io`) | `create`, `patch` | As above. |
| `resourcequotas` | `get`, `list`, `watch` | Read to compute the `WorkerQuotaPressure` and `WorkerQuotaExceeded` conditions, against the worker pool's footprint. The quota is platform-owned, and the AGC never creates or mutates it. |
| `pods` (`metrics.k8s.io`) | `get`, `list` | The worker usage sampler lists `PodMetrics` for per-`RunnerSet` CPU and memory peaks for right-sizing. `PodMetrics` are namespaced, so the binding scopes this to the tenant namespace, and the sampler degrades gracefully when metrics-server is absent. |

The two cluster-scoped kinds are the next section's.

### The AGC's cluster-scoped read surface

The AGC's cache and RBAC are namespace-scoped by design: the GMC binds the `agc-tenant-role` `ClusterRole` with a per-tenant **`RoleBinding`**, so every grant in it is confined to the tenant namespace.
Two kinds the AGC genuinely depends on are cluster-scoped, and a `RoleBinding` cannot authorize those — they are bound separately, and cluster-wide, by the per-gateway `agc-clusterrunnertemplate-reader` `ClusterRoleBinding`:

| Kind | Verbs | Why it cannot be namespaced |
|---|---|---|
| `clusterrunnertemplates` (`actions-gateway.com`) | `get`/`list`/`watch` | The platform-authored worker template a tenant `RunnerSet` resolves through `templateRef`. |
| `runtimeclasses` (`node.k8s.io`) | `get`/`list`/`watch` | A worker pod's `ResourceQuota` charge includes its `RuntimeClass` `overhead.podFixed` (`250m`/`160Mi` on the reference Kata shape), and that value exists only on the cluster-scoped object — not on the pod template (Q450). Without it the quota conditions, the pre-claim gate, and the scale-set capacity integer all under-count a Kata worker. |

This list is the whole of the AGC's cluster-wide authority, and the bar for adding to it is high.
Three properties keep the surface acceptable:

- **Read-only, always.** Neither kind carries a write verb.
  The AGC cannot create, mutate, or delete a `ClusterRunnerTemplate` or a `RuntimeClass`; both are platform-owned (a `RuntimeClass` is typically installed by the runtime's own operator, e.g. kata-deploy).
- **Neither kind carries tenant data.** A `RuntimeClass` holds a handler name, pod overhead, and a scheduling `nodeSelector` — cluster topology, not secrets and not another tenant's configuration.
  A compromised AGC reading them learns which sandbox runtimes the cluster offers, which it can already infer from the templates it is entitled to resolve.
- **Every read fails open.** An AGC whose `ClusterRoleBinding` is absent or stale (an image upgraded ahead of its chart) degrades rather than breaking: the overhead term is omitted from the worker footprint and the quota conditions behave as they did before Q450.
  The grant buys accuracy, so losing it costs accuracy — never availability.

**Only a gateway-scoped AGC holds this binding, and only it needs one.** The `ClusterRoleBinding` is per-gateway, created by the v2 `ActionsGateway` reconciler for the AGC it provisions.
The v1 singleton AGC gets no such binding, and gets by without one because it does not reconcile `RunnerSet`s at all: a `RunnerSet` is served by the AGC of the gateway its `gatewayRef` names, which is the one carrying `GATEWAY_NAME`.

During a v1→v2 migration the tenant namespace holds both AGCs, and an unscoped v1 AGC that reconciled the migrated set anyway would resolve its `templateRef` — reaching for a cluster-scoped kind it holds no grant for, and error-looping on `clusterrunnertemplates … is forbidden` for the whole coexistence window, as measured live on the dogfood cluster (Q466).
The fix was to stop the read, not to widen the grant: declining work that belongs to another controller is what keeps this table as short as it is, and it also stops the two AGCs from running competing listener pools for one `RunnerSet`.

**The partition runs both ways.** A gateway-scoped AGC likewise declines `RunnerGroup`s: a `RunnerGroup` names no gateway — v1 is a namespace singleton — so the AGC that serves it is the one the v1 GMC provisioned, which stamps no `GATEWAY_NAME`.
While that reconciler was registered on every AGC, the migrated gateway's AGC ran a second listener on the v1 group at the *same* `agentIndex` as the v1 AGC's, which means the same agent Secret and the same GitHub runner name — the hazard the disjoint-naming fix above cannot reach, because it separates kinds and not controllers.

Measured live: 409 on every `CreateSession` (153 in ~2.5 minutes, no backoff) and both reconcilers writing the same `RunnerGroup` status (Q535).
Nothing can scope a `RunnerGroup` informer the way `spec.gatewayRef.name` scopes the `RunnerSet` one, so declining the kind is the whole fix.
Net effect: **each AGC process serves exactly one API**, and the two never contend for an object.

The table above is enforced, not just documented.
The shipped rules (`charts/actions-gateway/files/agc-clusterrunnertemplate-reader-rules.yaml`) and the `+kubebuilder:rbac` markers that declare the AGC's needs (`cmd/agc/internal/controller/doc.go`) are hand-synced, and a unit test (`rbac_chart_drift_test.go`, Q454) fails on any divergence: a cluster-wide rule the markers never asked for, a marker verb the chart does not grant, and — the read-only property above — any write verb at all.
A second case asserts the reverse direction for both AGC roles, so a marker added without its chart rule fails the build instead of 403-ing in a real install.

The corresponding operator-visible consequence — a `WorkerQuotaPressure` that can newly trip on a Kata tenant, and how to confirm the grant landed — is in [resourcequota-sizing.md](../operations/resourcequota-sizing.md#pod-overhead-needs-a-cluster-scoped-read) and the [upgrade note](../operations/upgrade.md#worker-quota-accounting-now-counts-native-sidecars-runtimeclass-overhead-and-storage).

### Supply-chain compromise of the worker image

`WorkerImage` SHOULD reference an immutable digest, not a floating tag (see [§3.1](03-api-contracts.md#31-kubernetes-crd-schemas)).
Digest pinning eliminates the "update the tag, get a different binary" attack class.
Operators are expected to restrict the set of permitted registries via cluster admission policy (e.g.
Kyverno, OPA Gatekeeper) — the GMC does not enforce this itself because registry policy is a cluster-wide concern.

#### CI scans every image on every PR

The gateway's own CI runs two supply-chain gates on every PR (`security-scan.yml`): `govulncheck` across all Go modules and `trivy` image scans of the eight published images, the `fakegithub` test fixture, and `docker-tools`, which holds only the Docker binaries `build-runner` adds — see [testing.md § Security scanning](../development/testing.md#security-scanning).
The six images built from a minimal/distroless or scratch base, and `docker-tools`, block on fixable HIGH/CRITICAL findings; a `docker-tools` finding that no Docker release has fixed yet is excused per CVE, with an expiry date.
The three built `FROM` the upstream actions-runner (the default worker image, `build-runner` and `cache-runner`) are scanned report-only, because their CVEs live in upstream components that cannot be fixed without forking the runner.
That report-only posture assumes the base is kept current: the dependabot `docker` ecosystem bumps every base digest in the root `Dockerfile` weekly, and the release [vulnerability policy](../operations/release.md#the-vulnerability-policy) refuses a tag whose runner base is not the newest stable release.
Tenants supplying their own `WorkerImage` are still expected to scan it themselves.
`imagePullPolicy: IfNotPresent` (digest) or `Always` (tag) ensures the kubelet does not serve a stale, possibly tampered local copy.

#### First-party digests are enforced at chart render time

For the four first-party images the chart resolves (`gmc`, and the `AGC_IMAGE`/`PROXY_IMAGE`/`WRAPPER_IMAGE` refs the GMC injects), digest pinning is *enforced*, not advisory, and it is enforced at **chart render time**: the Helm chart fails to render — naming the offending image — while any of the four digests is empty (the `allowFloatingImageTags` value is the shared dev/test opt-out), and the CI `manifest-validate` gate asserts each image's render is rejected, so the check cannot regress to fail-open (Q307).

Render-time enforcement is the primary layer because the GMC's own image has no runtime guard at all (nothing validates the image the GMC runs from), and because catching an unpinned AGC/proxy/wrapper ref at render surfaces it as one clear error rather than a later GMC crash-loop.
The AGC/proxy/wrapper images are *additionally* re-checked by the GMC at startup — it rejects any injected reference not in `image@sha256:<digest>` form (the same `--allow-floating-image-tags` opt-out) — a second layer that also covers deployments that bypass the chart.

**A published chart arrives already pinned, and the check stays.** `publish.yml` writes the digest each image job pushed into the chart before packaging and signing it, taking each from the job that built the image and never from a tag, which could have moved.
So the chart's signature also covers which four images it runs, and an operator copies no digest by hand.
The check still fails closed where it has to: `values.yaml` in the source tree keeps all four empty, so a chart rendered from a checkout does not render unpinned, and a release that lost a digest stops before the chart is pushed.

**What baking does not cover: a digest in the operator's own values outranks the chart's.** Helm stores one that was passed and replays it on later upgrades, so an operator who upgrades from a release older than `v2.3.0` without [clearing the stored digests](../operations/upgrade.md#action-required-if-your-helm-release-stores-image-digests-clear-them-once) runs the old release's images under the new chart.
Those images are still immutable and signed, so this is a stale version, not an unpinned one.
The chart warns and does not refuse: each baked image is also listed in a file inside the signed chart, and the notes Helm prints name every image whose repository is still the chart's and whose digest is not.
An image from another repository is an operator's own build or mirror, which the chart cannot tell apart, so a stale mirrored image draws no warning.
Refusing would stop an upgrade that replays stored digests, and an operator who runs a custom image or holds one back on purpose.
A GitOps controller shows no notes, so there the upgrade note is the only prompt.

**The dev/test opt-out keeps its meaning.** With `allowFloatingImageTags=true`, the chart's own digest gives way to a `tag` or `repository` the operator set, since that digest names no image there; a digest the operator set still wins.

The oom-reporter chart carries its one image's digest, and warns, in the same way.

#### Released images are signed, SBOM'd, and provenance-attested

All eight first-party images additionally carry `org.opencontainers.image.*` provenance labels (`source`/`revision`/`version`/`title`/`description`, with `revision`/`version` stamped from the build's git SHA via `docker-bake.hcl`) so SBOM scanners can trace an image back to its commit, and their Go binaries are compiled with `-trimpath -ldflags=-buildid=` for path-free, reproducible output (a reproducible-build input).

On a `v*` release tag, `publish.yml` pushes those eight images to GHCR as **multi-arch OCI indexes** (`linux/amd64` + `linux/arm64`; the Go builder stages cross-compile on `$BUILDPLATFORM`, and the digest operators pin is the index digest) and **signs each one keyless with `cosign`** (sigstore/Fulcio via GitHub Actions OIDC — no long-lived signing key, no stored secret), recursively over the index and every per-arch manifest, and attaches an SPDX-JSON SBOM **per architecture** as a cosign attestation on that architecture's manifest, so a downstream operator can `cosign verify` the publish-workflow identity before deploying and enforce it cluster-wide via an admission policy.

Each image also carries a signed **SLSA build-provenance attestation** (`actions/attest-build-provenance`, Q103) on the index digest via the same keyless Fulcio/Rekor path — authenticated provenance recording the workflow, repo, commit, and trigger (**SLSA Build L2**; buildx's unsigned default provenance is disabled in favour of it, and full Build L3 would require an isolated reusable-workflow builder).
The PR-time `security-scan.yml` already generates each SBOM as a build artifact so that path can't silently break.

#### The publish pipeline itself is hardened

The publish pipeline itself is hardened against upstream-tag hijack: every `uses:` across `.github/workflows/` is pinned to a full commit SHA (the `publish` job holds `id-token: write`, so a mutable action tag repointed at malicious code could otherwise keyless-sign images as the release identity), runtime tool downloads are version-pinned (`cosign` via `cosign-installer`, `syft` via `syft-version`), and Dependabot's `github-actions` ecosystem bumps the SHA pins so they don't rot (Q123).

The keyless signing identity is **tags-only**: `publish.yml` refuses to run from a non-tag ref and `make verify-release` anchors the cosign `--certificate-identity-regexp` to `…/publish.yml@refs/tags/v.*$`, so a signature minted from a branch (e.g. a `workflow_dispatch` from a scratch branch overwriting a released tag) is both prevented and rejected (Q124).
See [security-operations.md § Image provenance](../operations/security-operations.md#image-provenance-signature--sbom-verification) for the operator verification runbook and [release.md § Supply-chain integrity of the pipeline](../operations/release.md#supply-chain-integrity-of-the-pipeline-itself) for the SHA-pin / signing-identity policy.

#### Who can start a release is held by a headcount, not a control

Four release leads from the November 2026 audit (Q1326, [plan](../plan/security-audit-2026-11.md#release-and-ci-leads)) need a principal who can create a `v*` tag or dispatch `publish.yml` or `pages.yml` without being able to land the same change on `main`.
They are the dispatch `tag` input left unbound to the dispatch ref, a signing identity that accepts any `v*` tag for any version, the ungated `publish.yml` copies at older tags, and `pages.yml` deploying dispatch-chosen content.
**Accepted residual, bounded by who holds write.** Read on 2026-11-11 with `gh api`: the repository has one collaborator and the organisation one member, the same admin account, so for a person all four are same-principal.
Nothing else holds them closed.
Both rulesets target only the default branch and none targets tags, and `publish.yml` runs under no deployment environment.
Two events reopen them:

- **A second account gets write access.** Before that, add a tag ruleset restricting `v*` creation and update to administrators, and put `publish.yml` behind an environment with required reviewers.
  Both are repository settings, so neither is applied from source.
- **An automated writer can reach them.** The default workflow token is read-only, so the reach is through a job that asks for more.
  The Dependabot writers below are the two such jobs today.

**The Dependabot writers do not run the build tools a bump brings in.** `dependabot-go-sync.yml` and `dependabot-rebase-stale.yml` both hold `contents: write` in the job that syncs the branch, and a full `make deps-sync` builds and runs controller-gen and crd-ref-docs from `tools/vendor`.
Both therefore sync through [`dependabot-deps-sync.sh`](../../scripts/ci/dependabot-deps-sync.sh), which drops to `make vendor-sync` when the branch changes `tools/`.
That resolves and copies module source without executing it, so a malicious release in the tools graph is not run beside the token.
A branch that leaves `tools/` alone gets the full sync, with the tools `main` already carries.
The token matters because it could create a `v*` tag as far as the rulesets go; it cannot dispatch `publish.yml`, since neither job holds `actions: write`.
The tag ruleset above is still worth adding, because it closes that path for a person too.

**A fork pull request can name a dogfood scale-set label in `runs-on`.** The label is text in a workflow file the pull request edits, and the dogfood scale sets are repository-scoped on a public repository, so no runner group sits in front of them.
Since Q1330 every `RunnerSet` refuses fork jobs unless it sets `spec.forkPullRequests: Accept` ([the control](#fork-pull-request-jobs-choose-their-own-runner-set)), so the lead closes on the AGC side once the dogfood cluster runs a release carrying it, with no dogfood set accepting forks.
Until that deploy, GitHub's fork approval setting holds it; it read `first_time_contributors` on 2026-11-11, so a fork author GitHub no longer counts as a first-time contributor runs with no maintainer approval, and `all_external_contributors` is a cheap tightening that still exempts organization and repository members.
The operator half is in [security-operations.md](../operations/security-operations.md#fork-pull-requests-choose-their-own-runner-label).

### GitHub-App-key exfiltration via AGC apiserver egress

The AGC pod holds the tenant's GitHub App private key, and its NetworkPolicy (`buildAGCNetworkPolicy`) admits egress on the Kubernetes API server ports (443 and 6443) with **no `to:` destination restriction** — so a compromised AGC could in principle exfiltrate the key over port 443 to an arbitrary external HTTPS endpoint, not just the apiserver.

This breadth is the **default**, not an oversight: the `kubernetes` Service ClusterIP is DNAT'd by kube-proxy to provider-specific node/apiserver IPs *before* NetworkPolicy is evaluated, so a precise `ipBlock` is not portable and a wrong one silently severs the AGC's apiserver access (the post-DNAT trap that bit the proxy NP in PR #59) — so any-destination must stay the secure default where the post-DNAT apiserver IP is unpredictable.

The blast radius is bounded by compensating controls: the App key is file-mounted read-only at 0440 (never an env var), worker pods carry **no** apiserver egress at all (only DNS + proxy), the AGC image is digest-pinned and the pod runs non-root with a read-only root filesystem, and all *GitHub-bound* AGC traffic still routes through the per-tenant proxy (the apiserver egress rule is scoped to apiserver ports, not GitHub).

**Operators whose platform exposes a stable apiserver endpoint CIDR can now close this residual with a first-class opt-in** (Q145): set the GMC's `--apiserver-cidrs` flag (Helm value `apiServerCIDRs`) to that CIDR set and the AGC NetworkPolicy's 443/6443 rule is scoped to those CIDRs via `ipBlock` — a strict tightening, validated as CIDRs at GMC startup, ports unchanged.
Leaving it empty preserves the any-destination default for clusters where the apiserver IP is unpredictable.

**Why this stays an opt-in and not an auto-tightened default (Q183 feasibility verdict):** the GMC could in principle read the `kubernetes` Service endpoints and scope the rule itself, but those post-DNAT IPs rotate on managed control planes without notice — a snapshot goes stale and breaks the AGC; keeping it live needs an endpoint watch with an unavoidable race window during which the AGC (and the GMC, on the same path) can be locked out of the apiserver it needs to repair the policy; and some CNIs rewrite the target again.
So automatic default-on tightening is not safe or portable, and narrowing stays operator-confirmed and per-cluster.
See [security-operations.md § Tightening AGC apiserver egress](../operations/security-operations.md#tightening-agc-apiserver-egress-the-apiserver-cidrs-allowlist) for per-cloud (EKS/GKE/AKS/kubeadm/kind) guidance and the full verdict, and [appendix-g §G.10](appendix-g-future-enhancements.md#g10-controller-discovered-apiserver-cidr-auto-narrowing) for the deferred auto-narrowing enhancement.

### DNS exfiltration side-channel containment

The per-tenant egress-IP attribution that isolates tenants rests on *all* real egress traversing the tenant proxy, whose source IPs are attributable.
An unrestricted port-53 egress rule (`to: []` ≡ any resolver) would defeat that: any pod — including untrusted worker job code — could smuggle data out by encoding it into DNS queries aimed at an attacker-controlled authoritative server, an unattributed side-channel that never touches the proxy.

All three per-tenant NetworkPolicies (workload, AGC, proxy) therefore confine port-53 egress to **cluster DNS only**, via three OR'd peers:

1. The `kube-dns` / `CoreDNS` Service in `kube-system` (matched by `namespaceSelector` on `kubernetes.io/metadata.name: kube-system` plus `podSelector` on `k8s-app: kube-dns`).
2. The NodeLocal DNSCache pods `k8s-app: node-local-dns` in `kube-system` (same namespace+pod AND-selector), the **redirect backend** on CNIs that rewrite the kube-dns ClusterIP to a per-node cache pod.
   GKE Dataplane V2 (Cilium) does this via a `RedirectService` / Cilium Local Redirect, and enforces egress against that backend's identity (`node-local-dns`, not `kube-dns`), so without this peer DNS is silently dropped and the tenant's AGC crash-loops on its first GitHub token fetch (Q229).
3. For clusters running NodeLocal DNSCache in the classic link-local mode, where pods send DNS to a per-node `hostNetwork` cache at a link-local address no selector can match, the link-local block `169.254.0.0/16` (`ipBlock`, Q136).

No peer reaches an arbitrary external resolver: each is port-53 cluster DNS, and `169.254.0.0/16` is **non-routable and node-scoped** (Q105/Q136/Q229).
`kube-dns`/`node-local-dns` recurse upstream on the pod's behalf, so legitimate resolution, including the proxy's GitHub-hostname lookups, is unaffected.

**Residual: the rule confines the resolver, not the names (Q1328).** A NetworkPolicy matches addresses and ports, so a query for `<data>.attacker.example` sent to cluster DNS is forwarded upstream like any other and reaches the attacker's authoritative server.
That recursion is required rather than incidental: the proxy, and direct-mode workers, resolve GitHub names through the same rule.
What the confinement does remove is a pod choosing its resolver, so the attacker's server sees the cluster's upstream resolver and never a tenant proxy address.
The channel carries at most a 253-character name per query, at whatever rate cluster DNS answers, and is closed only on the resolver side, which this project does not ship: a CoreDNS `acl`/`view` or a response-policy zone scoped to tenant pod CIDRs, or a DNS firewall upstream.

Like the other egress negatives, this is enforced only by a policy-aware CNI; the reliable CI guard is the authoring-level test `TestBuildNetworkPolicy_DNSEgressRestrictedToKubeDNS`, which asserts every policy's DNS rule selects kube-dns, node-local-dns, **and** the link-local block and is never open.
The node-local-dns peer's runtime effect was verified end-to-end on a live GKE Dataplane V2 cluster (Q229).

### Worker exfiltration via an allowlisted non-GitHub destination

By default no operator-chosen destination is admitted, so this risk does not exist; the default set is itself wider than GitHub by address, which is [the next section](#worker-exfiltration-to-azure-hosted-endpoints-inside-githubs-published-ranges).
This one appears **only** when a platform admin opts in to widening worker egress to specific non-GitHub destinations (`EgressProxy.spec.destinationFQDNs` / `destinationCIDRs`).
The residual is honestly stated: a compromised worker (malicious dependency, job RCE) can exfiltrate to any **allowlisted** destination — the allowlist bounds the hole, it does not eliminate it; this is the core trade the feature accepts.

**It is never tenant-openable:** the `EgressProxy` is tenant-authorable, so the destinations are gated by a **platform-owned** allowlist (GMC `--allowed-egress-fqdns` suffix match / `--allowed-egress-cidrs` subnet containment, set from Helm values) enforced by a validating webhook that rejects any off-allowlist entry — **both empty = deny-all-non-GitHub**, the secure default (mirrors `--allowed-priority-classes`, Q132/Q188).

The properties the cheap alternatives throw away are **preserved**: traffic still exits the per-tenant proxy IPs (attribution intact) and DNS still resolves through cluster DNS (the allowlist opens no new resolver).
Enforcement is dual-surface from one source of truth — CIDR `ipBlock` / FQDN `toFQDNs` on the pod-egress policy (the hard gate; fail-closed if the CNI can't enforce an FQDN rule, same as Q208) **and** the proxy CONNECT allowlist as defense-in-depth (with resolve-and-dial-the-validated-IP closing the DNS-rebinding window on the CIDR path; denials counted on `actions_gateway_proxy_connect_denied_total`).

The admin footgun (a too-broad suffix/CIDR — `*.googleapis.com`, a CDN, the IMDS endpoint) is bounded by guidance, not code: the docs **lead with an in-cluster caching mirror** as the recommended path and reserve the allowlist for what a mirror genuinely can't proxy.
See [network-architecture.md § Worker egress to allowlisted non-GitHub destinations](network-architecture.md#worker-egress-to-allowlisted-non-github-destinations-opt-in-q242-g1), [security-operations.md § Worker egress destinations](../operations/security-operations.md#worker-egress-destinations-the-egress-allowlist), and the [Q242 plan](../plan/archive/q242-g1-proxy-destination-allowlist.md) for the full trade-off record.

### Worker exfiltration to Azure-hosted endpoints inside GitHub's published ranges

GitHub serves Actions from Azure, and the ranges it publishes for Actions are Azure's, not addresses only GitHub answers on.
Direct mode and the CIDR-mode proxy admit them, so there a compromised worker (malicious dependency, job RCE) can send data on 443 to an endpoint its attacker rents on Azure, and the GitHub-only description of the default posture holds for hostnames, not for addresses.
The FQDN backends admit GitHub's own storage accounts by name, which narrows the residual to other customers' accounts on the same storage clusters.

The bound, read from GitHub's `/meta` and Microsoft's published service tags on 2026-11-12 ([Q1253 plan](../plan/archive/q1253-azure-egress-residual.md#what-public-data-settles)), IPv4 only:

- The `actions` key holds 28.6 million IPv4 addresses, 99.95% of them inside Azure's `AzureCloud` tag, and about 44% of that tag.
- In 14 regions, East US, East US 2, Central US, West US 2 and West Europe among them, at least 97% of the region's public address space is admitted in direct and CIDR mode, so anything rented there is reachable.
- Storage accounts GitHub does not operate resolve inside it: two of Microsoft's open-dataset accounts answered addresses in admitted East US ranges.

Not measured: a request from a cluster worker to an endpoint outside GitHub's accounts.
The plan carries the probe, which needs no Azure account, and run 41371432425 already showed GitHub's own accounts answering from a Kata worker.

Blob storage and the `actions` ranges cannot simply be dropped, because the runner reaches GitHub's broker, results service and storage accounts through them.
Direct mode and the CIDR-mode proxy cannot be narrowed by address without job failures as those addresses change, since a storage cluster's addresses serve every account on it.

**The hostname allowlists carry GitHub's published accounts, not the wildcard.** The GMC reads the `<account>.blob.core.windows.net` names under `domains.actions` in the `/meta` response it already fetches every 24 hours (140 names on 2026-11-12 and again on 2026-12-25).
One list feeds both hostname layers, the FQDN-mode policy and the proxy's CONNECT allowlist, so they cannot disagree.
The CONNECT allowlist exists on any pool with extra destinations, so a `CIDR`-mode pool that sets `destinationCIDRs` is narrowed there too.

- **It fails closed.** A response with no names keeps the last known list, and a GMC that has never loaded one admits only the platform's additional names.
  Neither falls back to the wildcard; the pool reports `EgressRulesStale=True` instead.
- **Every entry is one exact account.** A wildcard in GitHub's response, in the persisted copy or in `additionalGithubBlobHosts` is dropped or refused, so `githubBlobEgress: Wildcard` is the only setting that restores `*.blob.core.windows.net` as GitHub's own.
  A platform admin can still allowlist the suffix for a tenant's `destinationFQDNs`, like any other destination.
- **It is a platform setting, not a tenant field.** Whether the list is complete is a fact about GitHub, the same for every tenant, and widening it relaxes a security control.
- **The cost is refresh lag.** A job that uploads to an account GitHub added since the last refresh fails until the next one, or until the platform names the account.

**What remains in FQDN mode.** A CNI FQDN policy admits the addresses a name resolves to, and those storage clusters serve other customers' accounts.
On 2026-12-25 the 140 names resolved to 48 distinct IPv4 addresses, so a worker that connects to one of those addresses directly passes the policy whichever account it asks for.
On a pool with the CONNECT allowlist, the proxy refuses a CONNECT to such an address or to another account's name; it cannot see the account named inside TLS.

Not measured: how often GitHub adds an account, and whether any runner feature writes to an account outside the list.
The list resolves to more addresses than the 50 GKE documents for one `FQDNNetworkPolicy`; GKE 1.36.6 did not enforce that limit ([measured](../plan/q245-fqdn-intent-backend-split.md#the-50-address-limit-measured-2026-12-25)).
An [in-cluster mirror](network-architecture.md#worker-egress-to-allowlisted-non-github-destinations-opt-in-q242-g1) shrinks the residual further, by covering what jobs fetch.

### The registry read behind `RunnerVersionTooOld`

The AGC reads the worker image out of its registry to learn the runner version it ships (Q988): a manifest GET, an index GET for a multi-arch reference, and a streamed blob GET per layer scanned, topmost first, until `bin/Runner.Listener.deps.json` turns up.
It reads that file, the one the wrapper reads, because it is the only version record the image carries: the config blob's `org.opencontainers.image.version` label is the Ubuntu base's (`24.04` on `ghcr.io/actions/actions-runner:2.335.1`, measured 2026-09-07), and the image history names no tarball, since the runner arrives by `COPY` from a build stage.
The client speaks the OCI distribution API with the Go standard library alone, the token exchange for a challenging registry included, which keeps a vendored registry library out of the tree.
It is the attestable counterpart of the wrapper's self-report (`observedRunnerVersion`, Q792), and the trust argument is the one the tag already rests on: both are tenant-authored, and the registry copy is the stronger, because it is immutable once addressed by digest and nothing running inside the container can rewrite it.
That is what lets the reading move the condition where the self-report deliberately does not.

Three properties bound what the read can cost or leak:

- **No new egress breadth.** The read uses the AGC's existing policy, which admits 443 and 6443 to any destination by default (the exfiltration section above) and no other port, so it opens nothing and a registry on another port is out of reach; an install that scopes egress with `apiServerCIDRs` closes the registry too, and the verdict falls back to the tag with the failure in the message.
  A scoped policy carries no registry allowance, which is the decision recorded below.
- **No new credential surface.** The only login the AGC presents is a `kubernetes.io/dockerconfigjson` Secret the pod template's `imagePullSecrets` names, or the worker ServiceAccount's when the template names none, read through the `get` on Secrets the tenant Role already grants; it is the set ServiceAccount admission puts on the worker pod, so the credential kubelet reads for the same pull.
  Reading the ServiceAccount takes a `get` on `serviceaccounts` in the tenant namespace (Q1066), with no `list`, `watch` or write: the AGC can read one named ServiceAccount's Secret references and can neither enumerate ServiceAccounts nor change which Secrets one carries, and every Secret it could reach that way it could already `get` by name.
  The password is never logged or reported; the username reaches the condition message and the warning log when a read fails, so an operator can tell which login was refused.
  A Bearer challenge's realm must be `https`, since the login rides on that exchange.
  Node-identity registries are out of reach by construction ([Q1066](../queue/Q1066.md)).
- **A tenant-named destination, off the proxy (accepted residual, Q1327).** The registry host is whatever the template's `workerImage` names, and the read follows redirects, as it must for registries that serve blobs from a CDN.
  A host matching the AGC's `NO_PROXY` set (`svc.cluster.local`, `kubernetes.default.svc`, the API server ClusterIP) is dialled directly, so a template author can aim GETs at in-cluster endpoints on 443 and 6443 and read the outcome back from the `RunnerVersionTooOld` message.
  The bound: GETs only, with no Kubernetes or GitHub credential attached; the pull secret travels only to the registry's own hostname, on any port, and its subdomains, and is dropped on a redirect anywhere else (`net/http`; the other-host and other-port cases measured on go1.27.3 and go1.27.4, the subdomain case on go1.27.4); and the message carries the HTTP status, a dial error, or a TLS name mismatch listing the certificate's names, never a response body (`TestInspectFollowsRedirectOffRegistry`, `TestInspectNamesTheCertificatesHostsOnAMismatch`).
  Refusing cluster-internal hosts would break in-cluster registries, so the residual is a reachability and status-code oracle for whoever writes `RunnerTemplate`s.
- **Bounded by the AGC, not the image.** A tenant image is untrusted input to the scan, so the stream is capped at 2 GiB of compressed layer bytes, the manifest read at 4 MiB, the dependency file at 4 MiB, and one inspection at fifteen minutes; inspections run one at a time and never touch disk.
  The official image costs about 114 MB per digest per AGC process (measured 2026-09-07): a digest-addressed reference is never re-read, and a tag-addressed one has its manifest re-fetched hourly and its layers streamed again only when the digest moved.
  What reaches the condition message is capped at the resolver boundary, so a hostile image or registry cannot push a status write past the 32 KiB a condition message admits.
  The manifest digest is computed from the bytes served and checked against a digest reference; the layers are not digest-verified, which the tenant-authored trust argument above covers.
  Retries and the hourly re-check run on the set's next reconcile rather than on a timer, so a set with nothing else due reads its registry on the reconcile cadence.

#### A scoped AGC egress policy carries no registry allowance

The default policy admits 443 with no `to:` restriction, so the read works out of the box.
An install that narrows egress with `apiServerCIDRs` closes the registry along with everything else that rule reached, and an FQDN-mode allowlist does not reopen it either, because `githubEgressFQDNs` lists no registry host and so would not admit `ghcr.io` even for the default worker image.
In both cases the read fails, the verdict falls back to the tag, and the failure reaches the condition message.
That is the designed fallback rather than a defect, which is what makes doing nothing a real option here.

**The decision is to leave it closed.** Scoping the AGC's egress is the operator choosing to shrink what a compromised AGC can reach, and a registry allowance widens exactly that, in the one direction the scoping exists to narrow.
The capability bought is a sharper `RunnerVersionTooOld` verdict on an install that has deliberately cut the AGC off from the internet; the capability lost by leaving it closed is that same sharpening, and the tag-based verdict still stands.
Trading reach for a better diagnostic is the wrong way round for a default, so the secure option stays the default and no rule is written.

**If an install ever needs it, the shape is the part to decide then, not now.** Three candidates, each widening reach differently:

| Shape | What it admits | The cost |
|---|---|---|
| The default image's registry alone | `ghcr.io` | Smallest, and useless to any tenant running its own `workerImage` |
| The hosts of every `workerImage` the gateway's sets name | A set the tenants control | The allowance moves whenever a tenant edits a set, so the operator no longer decides what the AGC can reach |
| An operator-listed set on the `ActionsGateway` | Exactly what was listed | The operator keeps the decision, at the cost of a field to maintain and drift when a tenant moves image |

The middle one is the shape to be most careful with: it reads as the convenient default and is the only one that hands the reach decision to the party the scoping is meant to contain.
Whichever is chosen, it is an explicit opt-in on a policy that is otherwise closed, never a relaxation of the default.

### Proxy egress audit record

The proxy's per-connection record (`EgressProxy.spec.auditLogging: Connections`, Q564 / [appendix G.3](appendix-g-future-enhancements.md#g3-proxy-side-audit-logging)) is the one place the platform deliberately writes down where a tenant's workers went.
That makes both halves of it a security decision: whether it runs at all, and what a line is allowed to carry.

**It is not the per-tenant audit attribution claimed elsewhere in this design.** That property is a source-IP one at GitHub's end: GitHub's own audit log groups by source IP, and a per-tenant egress IP is what keeps a tenant's activity separable there ([q243 reference architecture](../plan/q243-egress-ip-reference-arch.md)).
This record is a line on the pool's own stdout, keyed on `msg == "egress audit"`, and it is off unless enabled.
The two are easy to conflate because a shared pool breaks both, for unrelated reasons: one because every consumer leaves from the same addresses, the other because a CONNECT carries no namespace.

**It is off by default, and that is a requirement rather than a convenience.** A record naming the destination a tenant reached and when is data the platform must choose to retain, for a period it has decided on and in a pipeline it has sized, so it is opted into per pool.
The default holds at two independent points: the CRD defaults the field to `Off` and the GMC injects no audit environment for an `Off` (or unset) pool, and the proxy binary treats an absent, empty, or unrecognized `PROXY_AUDIT_LOGGING` as `Off`.
Neither relies on the other, so a GMC newer than the proxy image, which is the shape a rolling upgrade produces, can only under-record.

**What a line carries is bounded by construction, not by redaction.** The record is built from the CONNECT authority and two byte counters, so there is nothing to redact:

| In the record | Why it is safe to write down |
|---|---|
| Pool namespace | From the downward API, never the request, so a worker cannot forge its own attribution. It is the consuming tenant's namespace only on an unshared pool (see the sharing caveat below) |
| Destination host and port | The CONNECT authority; already the hard gate's input, and the whole point of the record. Capped at the longest legal DNS name (see the amplifier note below) |
| Bytes to and from the destination | Counts taken from the relay, never content |
| Tunnel duration | A number |
| Client source address, under `ConnectionsWithSource` only | Read off the accepted connection, never a request header, so a worker cannot forge it. The proxy refuses a CONNECT whose dial lands on one of its own listening ports at a local address, which would otherwise let a worker re-enter it from the proxy's own address and on another namespace's attributed port (Q1324). See the attribution section below for why it is a separate value rather than a widening of `Connections` |

Not in it, and unreachable from the code path that writes it: **any request header** (`Proxy-Authorization` above all), the tunneled bytes, and anything from the TLS session inside the tunnel, which the proxy never terminates or inspects.
The client's source IP is omitted under `Connections`, deliberately: on an unshared pool it is a pod IP that adds no attribution the namespace does not already carry, and including it would turn an egress record into a per-worker movement log.
The record is written at **info**, so it never depends on raising a pool to `debug`, and raising a pool to `debug` never adds a field to it.

**The authority is capped wherever it is logged, not only in the record.** It is tenant-controlled text and `http.Server` admits a request line up to `MaxHeaderBytes` (1 MiB by default), so an uncapped log site is a volume amplifier a worker drives on demand: measured at 400,167 bytes written for one 200,000-byte authority, because the dial-failure path logged it twice (the `host` attribute, and the dial error, which embeds the address).
The GMC-built configuration is where that bites.
`matchesHostSuffix` is a bare suffix test with no length bound, so junk ending in an allowlisted suffix **passes** the allowlist and reaches the dial, where the line is at error level.
All four sites in `handleConnect` that log the authority are therefore bounded: the denial, the dial failure, and the response-write failure log it whole and share one cap; the record splits it first and caps each half.
Splitting is why the record needs both: a cap on the host alone leaves the port unbounded, and Go's port parser ignores leading zeros without saturating, so a zero-padded port dials the real port and carries arbitrary length into the line.
The dial error is bounded separately too, since capping only the `host` attribute would leave half that volume in place.
One policy for one field, so a reader here does not have to work out which log line it covers.

**A shared pool attributes per pool, not per tenant under `Connections`.** `spec.sharing.allowedNamespaces` lets one pool serve consumers in other namespaces, and a CONNECT carries no namespace, so the downward-API value names the pool rather than whoever sent the request.
The record is still un-forgeable and still says which destination was reached; what it cannot do under that value is say by whom.
Closing it is `ConnectionsWithSource` plus the consuming gateway's own opt-in, below.
A pool left on `Connections` and shared has an audit trail that cannot name the tenant, and should not be shared.

**Attribution is two opted-in records, not one wider one (Q986).** The source address is what ties a connection to a consumer and to a job, and it is what turns an egress record into a per-worker movement log, so it is a further retention decision rather than a wider view of the one `Connections` already made.
That is why it is a separate enum value rather than a field added to the record everyone on `Connections` already gets: an image upgrade must not start recording where a tenant's individual workers went.

The address alone still resolves to nothing.
A worker pod is **deleted when its job ends** and its address returns to the CNI's pool, so nothing can look up afterwards which pod held it.
The binding has to be written down while the pod exists, which is `ActionsGateway.spec.auditLogging: WorkerAddresses`: the AGC writes one record when a worker's address becomes live and one when the pod goes away, each carrying the pod's namespace and the run ID and repository of its job, and **no destination at all**.

Neither record is a movement log by itself.
The proxy's says where a pool went; the AGC's says which job held an address.
So each half is opted into on its own object and both default `Off`.
Two switches rather than one is also what keeps an `EgressProxy` edit from rolling every gateway that references it across namespaces.
An operator can enable half, which records addresses nothing names or bindings nothing asks about; that degrades to no attribution rather than to anything false.

The join rests on the proxy seeing the worker's own address, which holds because pod-to-ClusterIP traffic is not source-NAT'd on the in-cluster path.
A CNI that SNATs it breaks attribution, which is why the operator docs say to check.
The gateway's own control-plane egress shares the pool and is bound by nothing, so an auditor separates it from a job's by finding no binding for its address.

The AGC record is written at **info** for the same reason the proxy's is, and it does not resolve anything the AGC does not already hold: the run ID and repository are annotations it stamps on every worker pod at creation, and the shared pod informer already watches every worker pod on both acquisition tiers.
Notably the **proxy** resolves nothing.
It has no Kubernetes client at all, and it is the one component untrusted worker code talks to directly, so giving it cross-namespace pod read to save a join the log pipeline is already doing was rejected.

Only **accepted** CONNECTs produce a record.
A refusal and a failed dial already have their warn/error line and their counter (`actions_gateway_proxy_connect_denied_total`, `actions_gateway_proxy_dial_errors_total`); recording them here would double-count a connection that carried no egress.

See [observability-logging.md § Proxy egress audit record](../operations/observability-logging.md#proxy-egress-audit-record) for the shape, and [tenant-onboarding.md § Per-pool egress audit record](../operations/tenant-onboarding.md#per-pool-egress-audit-record) for turning it on.

### Proxy failure attribution

Classified retry ([Q555 plan](../plan/q555-flaky-job-retry.md#the-egress-proxy-as-a-failure-sensor)) needs to know which job a proxy failure came from.
An upstream dial failure is a retry class, and a policy denial makes a retry futile and is worth an Event naming the blocked host.
That is new use of per-job egress data, so it is designed here before it is built (Q1184).
The proxy's half is built (`cmd/proxy/attribution.go`), and so is the GMC's (`cmd/gmc/internal/controller/egressproxy_attribution.go`), which moves an opted-in namespace's workers onto their port.
So is the AGC's reader (`cmd/agc/internal/proxyattribution`), which joins each record to its own worker pods ([plan](../plan/archive/q1184-proxy-failure-attribution.md)), and reports each attributed denial as an Event (Q1210, below); no retry decision uses the result.

**It is off by default, behind two switches, for the audit record's reasons.** One on the `EgressProxy` makes the pool able to keep failures and serve them.
One on a consuming `ActionsGateway` opts that gateway's namespace in.
Either alone attributes nothing.
They are `EgressProxy.spec.failureAttribution: PerConsumerPort` and `ActionsGateway.spec.proxyFailureAttribution: PerJob`, each `Disabled` by default.

**A namespace is attributed only when it has opted in itself.** The pool's existing port stays an unattributed port that records nothing, and every namespace starts on it, the pool's own included.
The switch is per gateway and the port is per namespace, so a namespace is opted in once any of its gateways is.
When the pool has attribution on and a namespace is opted in, the GMC gives the namespace a port of its own and, once every pool replica listens on it, projects that port into the namespace; the AGC then sets it in the `HTTPS_PROXY` of every new worker of every gateway there that uses the pool.
It withdraws the projection when either side turns off, and new workers go back to the shared port.
A tenant can set the projection's labels on objects of its own, so a withdrawal acts only on a ConfigMap at one of the projection's [two names](appendix-h-v2-api-decomposition.md#what-implementing-it-settled), and a Secret the apiserver refuses to blank (an immutable one, say) is left as it is rather than retried: neither can stall another tenant's pool (Q1324).
A projection the GMC cannot write, such as an immutable Secret the consumer created at the projection's name, fails that namespace alone: the pool's own resources and every other namespace's projection still apply, and the pool reports `Degraded` naming the namespace until a reconcile writes it (Q1335).
That is the only consumer-side change: it restarts nothing in the consumer's namespace, and the AGC's own traffic stays on the shared port, since its failures are not a job's.
So a pool edit can move workers in another namespace, but only in a namespace that opted in: one that opted in before the pool did moves when the pool enables attribution, and moves back when the pool disables it.
A namespace where no gateway has opted in is never moved by a pool edit.
A departing namespace that the pool still admits keeps its port, listening and admitted for its workers alone, until its longest worker lifetime has passed, so its running jobs are not refused mid-run; its failures on the port are recorded until then, readable only with a client certificate its AGC already loaded, since the projected copy is blanked at once.
The port is not reallocated while held, which keeps a joiner's failures out of the leaver's partition.
A namespace whose grant is withdrawn is refused on every port at once and is not held.
Within an opted-in namespace, a gateway that did not opt in moves with the rest, so one gateway's opt-in moves its siblings' workers; that is one tenant's own decision.
The rule also keeps a namespace that has not opted in from having its failures recorded under someone else's: its traffic arrives on the unattributed port, and nothing reads that.
Each AGC joins only its own gateway's pods (below), so an opted-in gateway is served its siblings' failures and discards them, which is one tenant seeing its own records rather than a cross-tenant read.

**The proxy keeps failures only, in memory, and bounded.**

| Kept | Why it is safe to keep |
|---|---|
| Consumer namespace | From the port the connection arrived on (below), never the request |
| Client source address | Read off the accepted connection, so a worker cannot forge it |
| Time | The proxy's clock |
| Outcome | `denied` or `dial-failed`, and for a dial failure a class (timeout, refused, DNS, other) rather than the error text, which embeds the address |
| Destination host and port | Capped as at every other site that logs the authority (see the amplifier note above) |

Not kept: accepted connections, byte counts, any request header, anything from inside the tunnel.
Records live for minutes in memory and are lost on restart; the feature writes nothing to disk or to the log.
Untrusted job code decides what goes into the buffer, since a job can produce denials at will, so the buffer is partitioned by consumer namespace and capped per source address within each partition.
The per-namespace partition keeps one tenant's workers from evicting another tenant's records, which a single shared cap would allow however small the per-source cap.
The per-source cap keeps one job from evicting the other jobs' records in its own namespace to hide their failures.
The total is the per-namespace cap times the number of attributed namespaces, which the `allowedNamespaces` cap below bounds.

**The proxy learns the consumer from the port, not the address.** A CONNECT carries no namespace and the proxy has no Kubernetes client, which this design keeps (see the audit record above).
Each attributed namespace's port is a port on the pool's one Service, targeting a numbered container port.
One Service rather than one per consumer keeps the proxy's serving certificate unchanged as grants come and go, since it lists a single Service's DNS names.
The provider's ingress NetworkPolicy admits each namespace on its own port only, so a worker that dials another tenant's port is refused before the proxy sees the connection.
NetworkPolicy matches the pod's port after Service translation, so each rule names the container port, and by number: a named port resolves against the pod's declared `containerPorts`, which would put the grant list into the pool's pod template and roll the pool on every grant.
`allowedNamespaces` has no maximum otherwise, so while attribution is on the CRD caps it at 32.

**Where the CNI does not enforce that ingress, NetworkPolicy is not the only defence, and eviction is what is left.** A worker in one namespace can then dial another's port.
Its records land in that namespace's partition carrying its own pod address, and that namespace's AGC discards them, because the address is no pod of its own in the window it held it.
So a forged record is never attributed, and what crosses is the dialing job's own failures, sent there by its own code.
What it can still do is fill the other namespace's partition and push its records out, which degrades that tenant to unclassified failures.
The kindnet CNI is one such: its enforcer does not drop the NetworkPolicy negatives, and the e2e specs that assert enforcement skip themselves on it ([testing.md](../development/testing.md), *Egress-enforcing CNI profile*).
Cross-namespace sharing already rests on the same ingress policy, so a shared pool on a non-enforcing CNI has no tenant boundary to attribute across in the first place.
Enforcement of per-port ingress has to be measured on the Calico lane before this ships.

The same port would also tell the audit record which consumer a connection came from, closing the shared-pool gap above.
That is a separate change and not part of this design.

**The AGC reads only its own namespace's records.** The endpoint is its own listener with its own per-`EgressProxy` CA, not the metrics port.
The metrics port admits only `metrics=enabled` namespaces so tenant pods cannot read traffic metrics, and a monitoring certificate must not read per-job data any more than an AGC certificate may read metrics.
The GMC mints each opted-in gateway's AGC a client certificate naming its namespace, and projects it into that namespace as a Secret.
Every namespace's client key is also held in the pool's own namespace, in `<ep>-attribution-clients`, because the bundle is generated whole; whoever can read Secrets there already administers the pool, which sees every connection.
The proxy returns only records from the port mapped to the namespace the certificate names.
It checks that name against its current port map on every request, so removing a grant ends access at the next configuration reload rather than at certificate expiry.
The listener's ingress rule admits AGC pods of attributed namespaces only, with both selectors in one peer as the sharing rules require; workers never reach it.

**The AGC joins on the pod's lifetime, not the address alone.** A worker's address returns to the CNI's pool when its job ends, so within the buffer's window one address can belong to two jobs.
The AGC attributes a record to a worker only when the worker is one of its own gateway's pods and the record's time falls inside the window that pod held the address, read from its own pod informer, and it discards a record near either edge rather than guess.
A discarded record degrades to an unclassified failure, never to a wrong one.

**Residual: the denial Event surfaces the host.** The AGC records an `EgressDestinationDenied` Warning Event for each denial it attributes, naming the pool and the blocked host, in the job's own namespace (Q1210).
It is on the worker's `RunnerSet` with the pod as related, because the pod is deleted when its job ends, which can be before the record is read up to one 30-second poll later.
A job decides how many denials it produces, so the AGC records one Event per job and destination, for at most eight destinations a job, and forgets a job once it has been quiet for the ten minutes it keeps its records; a discarded record and a dial failure record none.
Anyone who can read Events there sees what the job tried to reach, and the cluster's event pipeline keeps it for as long as it keeps Events.
It is the tenant's own job in the tenant's own namespace and the host is capped, but it is the one place this feature's data outlives the buffer, which is why the gateway carries its own switch.

### Cross-tenant pod preemption via PriorityClass

A **cluster-scoped** `PriorityClass` carries a priority value and a `preemptionPolicy` (Kubernetes default `PreemptLowerPriority`), so an unvalidated tenant-chosen class would let a tenant name a high-priority, preempting class and have the scheduler **evict other tenants' running worker pods** — and their egress proxies — to schedule its own, defeating per-tenant isolation.

A tenant can reach a worker pod's `priorityClassName` by **two** routes, and the allowlist gates both — on every tenant-authored kind that carries them:

| Route | Kind | Gated by |
|---|---|---|
| `priorityTiers[].priorityClassName` | v1 `ActionsGateway` / `RunnerGroup` (Q132); v2 `RunnerSet` (Q289) | v1 `ActionsGateway` webhook; v2 `RunnerSet` webhook |
| `podTemplate.spec.priorityClassName` | v1 `ActionsGateway.runnerGroups[]`, v2 `RunnerTemplate` (Q289) | v1 `ActionsGateway` webhook; v2 `RunnerTemplate` webhook |

The `podTemplate` route existed because it is a full `corev1.PodTemplateSpec` that the AGC copies verbatim into the worker pod, overriding `priorityClassName` only when a `priorityTiers` tier matches.
Gating only the v1 tiers therefore left the guarantee unenforced: Kubernetes ships `system-cluster-critical` (value `2000000000`, `preemptionPolicy: PreemptLowerPriority`) in **every** cluster and does **not** restrict it to `kube-system` — verified against a real apiserver — so a tenant could preempt every other tenant with no setup at all.
The same applied to the v2 `RunnerSet`'s own `priorityTiers`: the `RunnerSet` is tenant-authored (it is the v2 front door) and its matched tier is stamped over the template, so its tiers are gated in the `RunnerSet` webhook exactly as the v1 tiers are in the `ActionsGateway` webhook.
All routes are now rejected at admission unless the class is on the platform allowlist.

#### The platform owns the allowlist, and an empty one forbids every class

The platform owns *which* classes a tenant may reference: the platform admin pre-creates the `PriorityClass` objects (the GMC never creates cluster-scoped objects — consistent with the Q121/Q122/Q130 platform-ownership model) and lists their names in the GMC `--allowed-priority-classes` flag; the GMC validating webhook rejects any `priorityClassName` not on the allowlist.

The allowlist is **additionally** sourced from a watched cluster-scoped `PriorityClassAllowlist` CR (`--priority-class-allowlist-name`, Q188; a ConfigMap until Q492) so an admin can add a class without a flag edit + restart — the CR is **additive** to the flag and **fail-safe** (a missing/malformed object falls back to the static flag allowlist and never silently widens it), so the guardrail is preserved.
Every GMC replica keeps its own copy of the CR's lists, and updates it for as long as it serves admission, including the seconds a terminating pod [keeps serving](../development/kubernetes-conventions.md#graceful-shutdown-sigterm).
A copy frozen at SIGTERM would let that pod admit a class the admin had just revoked; for the infra list no `ValidatingAdmissionPolicy` stands behind the webhook to catch it.
The dynamic half of these two allowlists is the only thing the webhooks decide from that is kept current in the background: their other cluster reads go straight to the API server, and the rest comes from flags fixed for the pod's lifetime.
An **empty allowlist forbids every named class** (secure default), so out of the box no tenant can set a `PriorityClass` at all; an *unset* `podTemplate.spec.priorityClassName` stays admissible, since the secure default must not forbid ordinary unprioritized workers.

The cluster-scoped `ClusterRunnerTemplate` is exempt: a tenant cannot create cluster-scoped objects, so gating it would only bind the platform against itself — the same reasoning that lets it declare privileged containers (§H.4/§H.6).

Because `PriorityClass` is global, the platform should create allowlisted classes with `preemptionPolicy: Never` unless cross-tenant preemption is genuinely intended for that tier — see [security-operations.md § Priority classes](../operations/security-operations.md).
The dead tenant-settable per-tier `preemptionPolicy` field was removed pre-1.0 (it was never wired to pods and was a tenant-controlled preemption lever the platform must own).
**Closed (Q132 v1 tiers, Q289 podTemplate + v2 `RunnerSet` tiers); watched-object source added Q188.**

#### A ValidatingAdmissionPolicy closes the webhook residual

The webhook residual — `RunnerGroup` has no webhook of its own, so direct `runnergroups` RBAC bypassed the allowlist, and webhooks never re-validate stored objects — is closed by the `priorityclass-allowlist-guard` `ValidatingAdmissionPolicy` ([G.7](appendix-g-future-enhancements.md#g7-validatingadmissionpolicy-for-direct-runnergroup-priorityclass-enforcement), Q289): it gates every `runnergroups` write from any principal against a `paramKind` allowlist object and re-validates existing objects on update.

The policy also matches the v2 carriers of the same two routes — `runnersets` (`priorityTiers`) and `runnertemplates` (`podTemplate.spec.priorityClassName`), at `v2` (Q323): those kinds have `failurePolicy: Fail` webhooks, so for them the policy is the webhook-outage/bypass backstop plus stored-object re-validation, restoring the defense-in-depth v1 had (`ClusterRunnerTemplate` stays exempt as platform-authored, matching its webhook exemptions).
What remains outside any admission gate is a stored off-allowlist object that is never written again — the [upgrade sweep](../operations/security-operations.md#upgrading-previously-ungated-priorityclassname-fields-are-now-gated) finds those.

#### The policy's `paramKind` must be a CRD, never a core type

The `paramKind` that makes the allowlist readable at admission time is a **CRD** — the cluster-scoped `PriorityClassAllowlist`, which is also the object the GMC watches — and that choice is a security property, not a convenience.
With a *core*-type `paramKind` (a ConfigMap, as shipped before **Q492**) param resolution could stop working permanently: every matched write was then denied with `no params found for policy binding` even though the ConfigMap was present at the referenced name (**Q444**; observed on Kubernetes 1.35.5 and 1.36.1).

Because `parameterNotFoundAction: Deny` resolves params before per-object matching, that denied *every* matched write cluster-wide, recoverable only by a kube-apiserver restart — unavailable on a managed control plane.
It could also fail **open**, silently enforcing a stale allowlist from the torn-down informer's frozen cache, which is the more dangerous half.
The trigger is deleting the policy's *binding* (what `helm uninstall` does): the apiserver keys one shared param informer per `paramKind`, tears it down once no binding names that kind, and never restarts it.

A CRD `paramKind` gets a fresh dynamic informer per context and survives the same transition — measured against a ConfigMap on one apiserver by [`scripts/e2e/vap-param-informer-check.sh`](../../scripts/e2e/vap-param-informer-check.sh), and guarded end to end by `scripts/e2e/chart-reinstall-check.sh` in CI.
Mechanism: [`../plan/archive/q444-vap-param-resolution.md`](../plan/archive/q444-vap-param-resolution.md).

#### Deletion-only updates are exempt from re-validation (Q518)

Stored-object re-validation has one legitimate write it must not deny: the teardown write.
Once a class is removed from the allowlist while stored objects still name it, *every* later write to those objects is denied — including the AGC's finalizer-removal update — so a tenant deleted in that state wedged permanently: the finalizer could never clear and the namespace hung in `Terminating` (Q499).
Both admission layers therefore exempt **deletion-only updates**: the guard policy via the `exclude-deletion-only-updates` `matchCondition`, and every GMC webhook's `ValidateUpdate` via the shared `validation.DeletionOnlyUpdate` helper (`cmd/gmc/internal/webhook/validation`), so the layers cannot disagree.

The exemption is deliberately **narrower than "the object is being deleted"**.
A write is exempt only when *both* hold:

- **`metadata.deletionTimestamp` is set.** It is written only by the API server in response to a delete, is immutable once set, and cannot be smuggled in by a client (a client-supplied value on create/update is ignored), so "deleting" is not a state a tenant can enter to dodge validation — and it is a one-way state: the object can only proceed to removal.
- **The incoming spec is identical to the stored spec** (CEL `object.spec == oldObject.spec`; `apiequality.Semantic.DeepEqual` in the webhooks).
  This is what makes the exemption provably unable to widen anything: the admitted object can reference exactly what the already-stored object references, nothing more.
  Two fields are excepted on a `RunnerSet`, `scaleSetDrainTimeout` and `scaleSetDrainTimeoutAction`: they name nothing either layer judges, and an operator must be able to change them while a delete waits for its drain (Q1344).
  The policy admits them only with `priorityTiers` unchanged, and the webhook only with every other field unchanged.
  Any other *spec change on a deleting object* stays fully validated, so even a deleting object can never acquire a new class name (or any other newly-forbidden spec state) through the exemption — no reasoning about controller behavior on deleting objects is needed.

The simple `deletionTimestamp`-only form was considered and rejected: it would admit spec changes on deleting objects, whose safety rests on the claim that no controller provisions from a deleting object — true of ours today, but a behavioral invariant rather than an admission invariant, and the narrow form costs one extra CEL disjunct.
The exemption applies uniformly at the top of each `ValidateUpdate` (not just to the PriorityClass check): with an unchanged spec, every spec-derived check reproduces its stored verdict, and the checks that consult *external* state — an allowlist, an eligibility label, a sibling list — are exactly the ones that can wedge teardown the same way.
**Closed (Q518).** Operator-facing detail: [security-operations.md § Narrowing the allowlist](../operations/security-operations.md#narrowing-the-allowlist-drain-stored-references-first).

#### The two PriorityClass allowlists must stay disjoint (worker vs. infra, Q284)

`priorityClassName` is reachable from a **second** family of surfaces: `spec.scheduling.priorityClassName` on the tenant-authorable `EgressProxy` and v2 `ActionsGateway`, which prioritizes the **infra** pods (the per-tenant egress proxy pool and the AGC control plane).
This is gated too — but by a **separate** allowlist, `--allowed-infra-priority-classes`, and the separation is a durable governance invariant, not an implementation detail:

- **The two allowlists must be disjoint, and disjointness is enforced wherever an overlap can be introduced.** Reusing the worker allowlist is the non-obvious trap.
  Infra pods must sit *above* workers — that is the point of prioritizing them — so an operator would add a high, preempting class to let an `EgressProxy` name it.
  An allowlist has one namespace of meaning, so that class would immediately be nameable from a **worker** pod (`RunnerTemplate.podTemplate.spec.priorityClassName`) as well.
  Any tenant could then lift its *workers* to infra priority and preempt *other tenants'* proxy pods: the gate meant to protect the proxy becomes the mechanism for evicting it, and the priority ordering inverts.
  Two disjoint allowlists make an infra class unreachable from any worker surface by construction.
- **`priorityClassName` is the one `PodScheduling` field behind a gate**, and the asymmetry is principled.
  The rest of the block (`nodeSelector`/`tolerations`/`affinity`/`topologySpreadConstraints`) is tenant-settable and ungated because it is a choice about the tenant's *own* traffic — it weakens *attribution* (two tenants may egress via one IP), not *isolation*, and cannot preempt another tenant.
  Priority is a cluster-wide, cross-tenant preemption lever: distinct in kind, so gated where placement is not.
  And because `system-*` classes are nameable from any namespace (above), an ungated infra `priorityClassName` would be the same cluster-wide preemption escape the worker gate closes — reopened on a new path.
  **Any future `PodTemplateSpec`/priority passthrough on a tenant-writable CR must be audited for this.**

- **A boot-time check is not sufficient once either set is editable at runtime.** Both allowlists take an additive, fail-safe dynamic half from the watched `PriorityClassAllowlist` CR (Q188 worker, Q298 infra), so an edit is a route to an overlap the startup check never sees.
  Disjointness therefore holds at four points, each covering what the others structurally cannot: the **startup check** on the two flags; a **CRD CEL rule** rejecting a write that puts one class on both of the object's lists; the **GMC reconciler**, which refuses a CR whose list collides with the *other surface's flag* — invisible to CEL, which cannot read a controller flag — by dropping **both** dynamic sets back to the flags rather than applying half a pair; and the **admission read path**, where the two allowlist instances are paired so a name reaching both is admitted on neither surface.
  The last is the backstop that makes the invariant structural rather than procedural: no ordering window or future second writer of the dynamic sets can convert an overlap into an admitted pod.
- **Wholesale refusal is the point, not collateral damage.** A partially applied pair is exactly how the overlap becomes real, so a bad CR withholds both lists — the observable cost is that recently self-serviced classes stop being accepted together, never that an unintended class becomes allowed.

The infra webhook carries the same residual as the worker one (G.7): direct RBAC on the underlying resource bypasses the webhook, and stored objects are never re-validated.
A `ValidatingAdmissionPolicy` backstop for the infra allowlist, following the G.7 `paramKind` pattern, is the planned closure; the worker-facing `priorityclass-allowlist-guard` policy reads only `allowedPriorityClasses`, since the kind it exists for (`runnergroups`, which has no webhook) carries no infra scheduling block.
**Closed (Q284): flag, disjointness check, and both webhooks (`EgressProxy` extended; a new v2 `ActionsGateway` webhook stood up, since none existed).
Dynamic augmentation Q298.**

### Unbounded job intake via the installation's default runner group

Every other control in this section bounds what a tenant's worker may *do* once it is running.
This one bounds *who may cause it to run at all*, and it is the only control in the threat model that lives at GitHub rather than in the cluster: no NetworkPolicy, PSA label, admission policy, or `ResourceQuota` can reach it.

A GitHub **runner group** carries a repository-access policy.
A scale set registered into the installation's *default* group is targetable by every repository that group admits, which in a typical organization is all of them.
The consequence on a shared cluster: a repository outside the tenant puts the tenant's runner label in `runs-on`, and GitHub assigns the job to the tenant's scale set.
The AGC provisions a worker in the tenant's namespace, against the tenant's `ResourceQuota`, egressing from the tenant's proxy IPs.

Nothing about pod-level isolation fails here, which is what makes it easy to miss.
The worker still runs under the namespace's PSA level, its own `NetworkPolicy`, and the tenant's quota.
What is unbounded is *intake*: whose workflow content executes there, whose logs and job metadata land in the tenant's namespace, and whose traffic leaves on the IPs an allowlist elsewhere may trust as that tenant's.

`RunnerSet.spec.runnerGroup`, inheriting `ActionsGateway.spec.defaultRunnerGroup`, binds the set to a named group instead (Q712, §H.4).
Three properties make it a boundary rather than a hint:

- **Unresolvable fails closed.** A name the installation has no group for leaves the set `Ready=False`/`RunnerGroupNotFound` and registers no scale set.
  The obvious alternative, falling back to the default group, is a silent *widening* triggered by a typo, which is the worst possible direction for a security default.
- **An adopted scale set is reconciled, not left.** A set registered by an earlier run keeps the group it was created in unless the declared group moves it, so the field means the same thing on an existing set as on a new one.
- **The apiserver has to still know the field exists.** A structural schema prunes an undeclared field on write with no error, so a cluster serving a CRD older than the controller accepts `runnerGroup` and stores nothing, and the empty value the AGC then reads is GitHub's installation-default group: the widening the first property refuses to do on a typo.
  The v2 CRDs are the exposed ones because they are applied out-of-band, so `helm upgrade` never carries a schema change into them (Q852).
  The GMC probes the installed schema at startup and refuses to start on a missing boundary field rather than provisioning tenants against one that is not there; [troubleshooting.md](../operations/troubleshooting.md#gmc-exits-at-startup-an-installed-crd-schema-is-older-than-the-gmc) has the operator's half.
  The check is curated rather than derived, because which fields fail *open* is a property of the code that reads them: a field whose absence disables a feature or narrows what is permitted is not one of them.

**What stays outside GAG's control, and must stay documented.** GAG never creates a runner group and never edits which repositories one admits; both are the platform admin's, at GitHub.
So the guarantee is exactly "the tenant's runners live in the group you named" and never "only your repositories can reach them" — a named group whose access policy is *All repositories* is the default group with extra steps.
See [tenant onboarding](../operations/tenant-onboarding.md#bind-a-runner-set-to-a-github-runner-group).

The field is tenant-authored, and the [whose-fact](../development/api-review.md#ask-whose-fact-it-is) question resolves benignly: a tenant naming a group that is not theirs volunteers *its own* runners to that group's repositories.
It costs the tenant that lied and escalates nothing across tenants, which is why it is not gated by a platform allowlist the way `priorityClassName` is.
**Closed (Q712).**

### Fork pull request jobs choose their own runner set

A `pull_request` run executes the pull request's merge commit, whose workflow file carries the fork's edits, so a fork can name any label the repository's runner group admits, a trusted set's included.
The runner group cannot stop it: it scopes by repository, and a fork's job belongs to the base repository.
GitHub's approval setting keys on the contributor rather than the fork, and exempts organization and repository members.
So nothing at GitHub refuses a job because its head is a fork (Q1220).

`RunnerSet.spec.forkPullRequests` is that refusal, on by default (Q1330).
Before a runner is minted, the AGC reads the run of every `pull_request`, `pull_request_review` and `pull_request_review_comment` job, the three events that run the merge commit, and refuses the job when the run's head repository is not the job's own, compared by name and case-insensitively.
The job message carries the event but no head repository, so the run read is the only source.
The run's `fork` flag is not used: it is true for every pull request on a repository that is itself a fork, so it would refuse a repository's own pull requests there.
An empty head repository, which a deleted fork leaves, is refused.
`pull_request_target` runs the base repository's workflow, so a fork cannot retarget it, and it is never refused.

**It fails closed at every step.** A run read that fails holds the job and retries rather than admitting it, so a GitHub API outage delays pull request jobs on a refusing set instead of letting them through.
A message naming no event is read like a pull request job, an unreadable `RunnerSet` reads as `Refuse`, and a stale CRD that prunes the field stores nothing, which also reads as `Refuse`.

**A refusal ends the whole run.** The AGC cannot fail a single job without a runner: the broker refuses a `failed` completion, and every completion value it accepts concludes the run `success` (Q645), a false green.
So the run is force-cancelled, which ends its other jobs too.
A cancelled run shows no reason, so the AGC writes a failed check run on the pull request's head commit naming the set and the field, where the GitHub App holds `Checks: Read and write`; the permission is optional, and without it the refusal still holds.

**What stays outside it.** A set that sets `Accept` runs fork code by design, and its isolation is the template's (the Kata posture).
Secrets a workflow grants to `pull_request_target` are the repository's decision.
The refusal reads GitHub's own account of the run, so it is only as sound as that record.
**Closed (Q1330).**

### Cross-tenant job acquisition via a shared scale-set name

The second GitHub-side namespace, and the one where the whose-fact question does *not* resolve benignly.
A `ScaleSet` set's first `runnerLabel` is its scale-set name, and the AGC adopts a scale set **by name** against the Actions service its gateway's `githubURL` reaches, creating one only when the name is free.
That name is unique per GitHub org, enterprise, or repo; the Kubernetes namespace is invisible to it.

Two `RunnerSet`s in different namespaces whose gateways name one org and one first label are therefore two AGCs driving a **single** scale set.
Both drive it: each tenant can acquire jobs belonging to the other, executing another organization's workflow content in its own namespace, against its own quota, egressing from its own attributed IPs.
How GitHub splits them is unmeasured: the AGC treats a second session on one scale set as refused (a 409, `SessionConflictError`), which the fake server models, and no run has shown whether github.com refuses it, replaces the first session, or serves both (Q1325).
It is the runner-group threat's mirror image.
That one lets an outside repository reach *in* to a tenant's runners; this one lets a tenant reach *out* and take another tenant's jobs, and unlike the runner group it costs the *other* tenant rather than the one that misconfigured.

The uniqueness guard predated this and was **namespace-scoped**, so it did not see the case at all.
It is now scoped to the GitHub binding and enforced cluster-wide, from both admission paths (Q791, §H.4): the label lives on the `RunnerSet` and the scope on its gateway, so exactly like the `noProxyCIDRs` bypass pair (Q322), either object can complete the collision and each is checked from its own side.
The gateway half is load-bearing rather than defensive: a `RunnerSet` applied before its gateway has no resolvable scope and is admitted (§H.7), so a RunnerSet-only guard would be bypassable by apply order alone.

Two properties matter for the guard being a boundary:

- **Unverifiable fails closed.** If the cluster-wide read errors, the write is rejected rather than admitted on faith, and the scope comparison is deliberately lossy in the *rejecting* direction (case-insensitive host and path, port and trailing dot dropped, `www.github.com` and `api.github.com` read as `github.com`), so a near-miss encoding of one org cannot slip between two keys.
  The alias fold follows what the AGC addresses: `githubapp.DeriveAPIBaseURL` sends those three hosts to one API, and a test holds the two lists together (Q1322).
  One exemption keeps the fold from locking out stored objects: an update that leaves a set's first label and gateway alone, or a gateway's `githubURL` alone, is compared without it, because such a write cannot create a collision and both guards re-run on every update.
  Without the exemption a tenant holding the alias spelling would block the other tenant's unrelated edits; the reconciler reports the stored pair instead.
  A new gateway cannot take an alias spelling at all: `ValidateCreate` rejects it, so the fold and its exemption serve only gateways stored before `v2.0.0`.
- **The rejection does not enumerate tenants.** A conflicting set in the applying tenant's own namespace is named; a cross-tenant one is withheld from the API error and written to the GMC log instead.
  The `RunnerSet` is tenant-authored, so a message naming the holder would let anyone able to create one in their own namespace probe another tenant's namespaces and label usage.

**Admission cannot see a pair that already exists, so the reconciler reports one (Q849).** A validating webhook fires on a write, and both halves of the guard catch a colliding pair applied in either order, one object after the other, which leaves the exposure to states no single check saw.
Three ways in: an upgrade from a release before Q791, where the colliding pair is already stored and nothing re-validates it, a window with the webhook uninstalled, and a `RunnerSet` and its gateway created at the same moment.
In both, two AGCs drive one scale set and each tenant acquires the other's jobs until somebody happens to re-apply an object.

The GMC's `ActionsGateway` reconciler reads the same cluster-wide claim inventory each reconcile and reports what it finds on the gateway:

- the advisory **`ScaleSetNameCollision`** condition (`ScaleSetNameShared` / `ScaleSetNamesUnique`),
- a Warning **Event** on the transition into it, including the absent→`True` first observation, which is the upgrade case,
- the `actions_gateway_scale_set_name_collision` gauge, so it is alertable ([observability](../operations/observability-metrics.md#full-metrics-reference)).

It reports rather than enforces, and does not gate `Ready`.
GAG cannot pick which of two tenants loses the name, and refusing to provision the AGC would take down both tenants rather than the one that is misconfigured, so the operator gets the signal and makes the call ([troubleshooting](../operations/troubleshooting.md#actionsgateway-reports-scalesetnamecollision)).
Both boundary properties carry over: the condition names only the applying gateway's own `RunnerSet`s (a cross-namespace holder goes to the GMC log, since the gateway's status is tenant-readable), and an unreadable inventory leaves the last verdict standing rather than writing `False` from a read that did not happen.
The reconciler's read is cached, unlike admission's: it reports a persisted state rather than arbitrating a write, so the stale-cache race the webhook guards against does not apply.

**Accepted residual: a pair created concurrently can be admitted (Q1325).** Each webhook reads what is already stored, with no reservation between the two objects, so a `RunnerSet` and its `ActionsGateway` created together can each find the other missing.
Both are then admitted onto a first label another tenant holds in the same scope, in 25 of 50 attempts in the envtest suite (measured 2026-11-11).
Admission cannot reserve a name across two objects, so the bound comes from what follows the admission:

- **The raced gateway is held unprovisioned.** Before the GMC provisions a gateway it has never written status for, it passes one update through the gateway webhook: the one that adds its finalizer, or an unchanged update when the gateway arrived carrying it.
  The webhook refuses that update while the pair collides.
  None of the 25 raced gateways in the same run received the finalizer, so none had an AGC to open a session with, and the test requires the refusal for every raced gateway.
  It is not guaranteed: a GMC reconcile landing between the two creates would add the finalizer before the second object is stored, which no run has caught.
  A gateway created with the finalizer already set, or restored by a tool that keeps finalizers (Velero does), gets the same update, since status cannot be set on create (Velero's opt-in status restore is a separate write through the status subresource, made by the restoring operator).
  Before Q1358 the GMC skipped it for such a gateway: of 15 raced gateways created that way, 10 had reconciled through to `ReconcileSucceeded` within 10 seconds (measured 2026-11-17).
  `TestV2_ScaleSetNameGuard_PresetFinalizerIsHeld` pins it.
- **The established tenant's gateway reports it.** Its status is written through the status subresource, which the webhook does not intercept, so the next reconcile sets `ScaleSetNameCollision` (`TestV2_ScaleSetNameGuard_ConcurrentPairIsReported`).
- **Taking jobs needs credentials for the scope.** The raced gateway's AGC has to authenticate to the shared scope to open a session.
  Whether such credentials can open a session on any of that scope's scale sets at GitHub directly, with no admission in the way, is unmeasured; if they can, this residual adds nothing for the credential holder.

The refusal is keyed on that status, so it does not also freeze the established tenant (Q1342).
An update that keeps `githubURL` and whose stored gateway has GMC-written status (`status.observedGeneration` set) skips the scope check: it binds no new scope, and refusing it cannot undo a provisioned pair.
The GMC's handshake update has a stored object with no status, so it is still judged, which keeps the raced side refused; `TestV2_ScaleSetNameGuard_HeldGatewayStaysEditable` pins the held side's edit.
The key cuts both ways for a gateway whose every reconcile so far failed before writing status (a credential or proxy read error other than NotFound): it is judged like a new one, so a raced pair can hold it unprovisioned too, which the finalizer key would not have; that case is reasoned from source, not measured.
Owner check, not run here: on two gateways bound to one org, create a second tenant's `RunnerSet` and gateway together, then read whether the second gateway gets an AGC and which namespace a job sent to the shared label lands in; and whether the second tenant's App installation token, used directly, can open a session on the first tenant's scale set.

**A renamed set leaves its old scale set (Q1325).** The AGC compares the name its listener registered with the spec on every reconcile and restarts the listener on a change, the way it does for the runner group (Q712), so the old scale set's session is deleted and the new name registered on the next reconcile.
Before this the listener kept its session on the old name until the AGC restarted, while another tenant could claim that name (`TestV2_RunnerSet_ScaleSet_FirstLabelChangeMovesTheSession`).

**A name given up is drained, deleted and only then released (Q1344).** The AGC records each scale-set name in `RunnerSet.status.scaleSets` before it registers it, and admission counts an entry as a taken name.
So neither a rename nor a delete of the `RunnerSet` frees the old name, whether or not an AGC is running at that moment.
The AGC marks the old entry with a deadline (`scaleSetDrainTimeout`, 24 hours by default), keeps running the jobs on the old scale set, deletes it at GitHub once no job is left, and then removes the entry.
At the deadline it deletes the scale set anyway.
With `scaleSetDrainTimeoutAction: Cancel` it first force-cancels the runs of the jobs that have not started, so that none is left for the next tenant.
That is not the default, because a cancel cannot be undone and ends the whole run, jobs on other runner sets included.
It cancels only a run it was given by a session it holds on the recorded `id`, and cancels nothing while the gateway reports `ScaleSetNameCollision`.

Three rules bound what an entry can do ([full reasoning](../plan/q1344-scaleset-retirement.md)):

- **An entry counts only while it has held the name without a break.** It names the `RunnerSet` object and the gateway object it was written for, by UID.
  A re-created gateway or a restored set does not revive one, because the name was free in between.
- **Losing an entry frees the name and does nothing else.** Nothing at GitHub names a scale set's owner, so an erased entry cannot be rebuilt and the AGC does not try.
  A drain reads its entry past the cache before each poll, each worker and the delete, and stops without deleting once the entry is gone.
  An AGC from before 2.3 erases the list on its first status write.
- **Only the set's own AGC can add or change an entry.** The webhook does not see status writes, so the `scaleset-record-guard` `ValidatingAdmissionPolicy` enforces this on `runnersets/status`, and refuses an entry for any name but the set's current first label.
  Anyone else who can write the status can remove an entry or bring its deadline forward, which exposes only that set's own queued jobs.
  It knows the AGC by its ServiceAccount, `<gateway>-agc`, so whoever can run a pod as that account gets past it; they already hold the AGC's GitHub credentials.
  With `admissionPolicy.enabled: false` a status writer can reserve any name in any organization.

**The AGC deletes only a scale set whose session it holds.** It finds the scale set by the recorded `id`, checks that the name still matches, and confirms its session just before the delete.
GitHub gives a scale set one session and refuses a second with a 409, so an open session shows that no other client is serving it.
A 409 never leads to a delete, and neither does a gateway that reports `ScaleSetNameCollision`.

**What says the queue is empty.** GitHub publishes no usable count of queued jobs: `totalAvailableJobs` read 0 with a job queued on every call measured (2026-12-28).
So the AGC asks for one.
The assigned and running counts read zero, a poll that offers a slot then delivers nothing, and the counts read zero again at least 60 seconds after the first time.
A job waiting in the AGC to be re-run counts as queued, and once a name is released no job of it is re-run.
There are two exceptions:

- **A re-run already waiting when the AGC was upgraded to `v2.3.0`.** Its entry may not say which runner had the job.
- **A run that used two labels of one gateway.** When a killed job's label is still held, the jobs GitHub cancelled beside it are re-run with it, including one that ran on a label released since.

Deleting without draining would not protect the queued jobs, measured by [Investigation J](../plan/q1344-scaleset-delete.md) against github.com on 2026-11-22: GitHub accepts the delete, but the job stays queued, and the next scale set created under that name receives it.

**Residual: some names are still released with jobs or a scale set behind them.** The next tenant to claim such a name in the same GitHub scope gets the jobs still queued on it.
If the old scale set still exists, that tenant's AGC adopts it by exact name, with its runner group unless the adopting set declares one (`resolveRunnerGroup` leaves an existing scale set where it is, because an operator may have moved it into a narrower group).

- **The deadline passed first.** The scale set is deleted with its queue not shown empty, under `Release`, or under `Cancel` when GitHub refused a cancel or eight minutes were not enough.
- **The AGC could not delete it**: the session was refused, the gateway reports a name collision, the set moved to another organization, GitHub never confirmed the delete, or the AGC never learned the scale set's `id`.
  Each records a `ScaleSetNotDeleted` Warning Event naming the reason.
- **The gateway or the namespace was deleted.** The live names are free at once and nothing is drained; the AGC tries one delete for each set that is being deleted too.
- **The name was given up before the upgrade to 2.3**, or by an AGC that was rolled back.
- **A queued job the test cannot see**: one its runner group does not admit, or one queued between the last reading and the delete.
- **A name given up twice in a few minutes.** A job that was assigned when its scale set was deleted went back to the queue and was delivered to the re-created scale set 300 seconds later (one reading, 2026-12-28).
  A name that is deleted under an assigned job, taken again and given up again inside that window can read empty while the job is on its way.

GitHub Enterprise Server is unmeasured for all of this.
The operator step for these cases is in [security operations](../operations/security-operations.md#retire-a-scale-set-when-its-runner-set-is-renamed-or-deleted), and binding every set to a runner group keeps one tenant's group from reaching another in any of them.
A job queued after the name changes hands is not part of this residual: it targets a label, so it reaches whichever scale set holds the name in a runner group that admits its repository.

**The AGC adopts only a scale set whose name is its own (Q1325).** The by-name lookup is the Actions service's filter, and whether that filter is exact and case-sensitive is unmeasured.
The client compares the names itself: a looser match is ignored, a set differing only by case is refused rather than adopted or shadowed, and two sets of one name are refused, so the start fails visibly instead of driving another controller's scale set.
Admission still compares first labels exactly, so `ci` and `CI` are two claims: the AGC cannot adopt one as the other, and which a case-insensitive `runs-on` reaches is the runner group's question, as for any overlapping label.
Owner check, not run here: whether the filter returns names differing by case, prefix or substring, and whether GitHub refuses `CI` beside an existing `ci`.

**What stays outside GAG's control.** A scale set registered at GitHub by something *other* than GAG (ARC, or a hand-registered set) is not in the cluster and cannot be seen at admission or at reconcile.
The AGC adopts such a set by name rather than failing, which is the intended behaviour for migration ([migrating from ARC](../operations/migration-from-arc.md)) and the reason ARC and GAG must not run one scale-set name concurrently.
**Closed (Q791 admission, Q849 reconcile).**

### Cross-Tenant Collision on a `RunnerSet` Name

Two `RunnerSet`s may share a name across namespaces under one GitHub org.
Admission refused that pair from `v1.8.0` (Q1011), because the classic agent pool built an agent Secret and a GitHub runner name from the CR name; `v2.0.0` has no such pool, so the guard was removed (Q1273).

| What a set's name reaches | Why two namespaces do not collide |
|---|---|
| Worker pods, their Secrets, and the `scaleset-*` ConfigMaps | Namespaced objects |
| Metric series | Carry `namespace` beside `runner_set` |
| AGC in-process state | Each AGC's cache is restricted to its own namespace |
| Scale-set session owner | Sent as `<namespace>/<name>` |

GitHub's two unique names are not derived from the set's name at all.
The scale-set name is the first `runnerLabel`, which [the scale-set name guard](#cross-tenant-job-acquisition-via-a-shared-scale-set-name) keeps unique per scope, and a runner is named `<scale set>-<job UUID>`.

The end-to-end suite pins the pair against the fake GitHub server: `E2E_V2_SameNameAcrossNamespaces` has each job land in its own namespace, and deleting one set leaves the other serving.
No run has tested it against github.com or GitHub Enterprise Server.

### Cross-Tenant Deletion of a Runner Record by First-Label Overlap

The name guard compares first labels as exact strings, so `ci` and `ci-linux` are both admitted under one org, and their runner names share a prefix.
Before `v2.0.0`, the start-up sweep for `ci` deleted every record named `ci-*` that was offline, not busy and unclaimed.
Its claim set reads only `ci`'s own worker pods, so a `ci-linux` record whose worker had not connected yet looked stale.

The shorter label does the deleting: a tenant reaches an existing `ci-linux` by naming `ci`, and `ci-linux`'s sweep never touches `ci`'s records.
It does not matter whether the two sets share a namespace.
Each hit needs the shorter set's listener to start while the other set's record is offline.

**The worker does not visibly fail.** With a token answer of `invalid_client`, the real worker image (runner 2.338.2) prints that the registration was deleted and exits 0, in 2 s on the current flow and 30 s on the older one, so its pod reads `Completed` with the job never run.
A `server_error` answer left it still running at 90 s.
On kind, a worker that exited 0 without a job drew no re-run, new Event or condition change within the 45 s observed.

**The fix is in the sweep, not in admission.** Refusing the pair at admission would not reach a pair already running, because nothing re-validates a stored object, and it would refuse first labels that are safe once the sweep checks ownership.
The sweep now requires the name after `<scale set>-` to be exactly what the listener mints: a job UUID and an optional attempt number.
A UUID's fixed shape makes that unambiguous, since another set's name always leaves its own label text in front of the UUID.
A record that fails the test is left alone and counted in the log line.

**The format is measured on github.com, and the isolation depends on it.** All 56 self-hosted job runner names in 149 recent CI runs of this repository, read 2026-11-06 from October and November 2026 across two scale sets, were `<scale set>-<UUID>`.
A backend minting another format leaves a set's own records unswept, so they wait for the per-name reclaim or the [manual cleanup](../operations/troubleshooting.md#scale-set-job-stranded-by-a-stale-runner-record-runner-name-409).
Another format can still cross sets, whenever a job ID completes the pattern after a label's text: with all-digit job IDs, a set labelled `ci-<UUID>` mints `ci-<UUID>-123`, which the `ci` sweep reads as a job UUID and an attempt.
No backend with non-UUID job IDs has been measured, and [Q1296](../queue/Q1296.md) holds the fix for when one is.

`TestListener_SweepLeavesAnExtendingSetsRecords` and `E2E_AGC_ScaleSetSweep` pin this, the second with a seeded stale record that proves the sweep ran.

**The reaper applies the same test (Q1325).** Reaping a scale-set worker pod deregisters the runner its `actions-gateway.com/runner-name` annotation names, and that annotation is a pod field anyone who can patch the pod can rewrite.
The REST lookup behind the delete spans every runner in the org or repository, so before this a rewritten annotation sent a credentialed delete at another scale set's runner or a persistent one.
The reaper now deregisters only a name the set's own listener mints, and leaves the rest to log (`TestRunnerSetReaper_LeavesRunnerRecordsItDidNotMint`).
Whether GitHub deletes an idle online runner, or only an offline one, was not measured, and the test no longer depends on it.
Neither reaches GitHub.
No run has shown how github.com answers a runner whose never-connected record was deleted, what it does with that runner's assigned job, or whether an owner's listing returns another tenant's records whatever their runner group.
GitHub Enterprise Server's job ID format is unmeasured.
**Closed (Q1290).**

---

## 5.3. Security Profiles and the Privileged Opt-In

Worker pod security is defense-in-depth: PSA enforcement at the API server, AGC-enforced invariants on the PodSpec, and an optional sandbox runtime layer.
The default posture is secure; tenants opt into looser policy explicitly.

### The three profiles

`ActionsGateway.spec.securityProfile` is one of three values; the GMC stamps the corresponding label on the tenant namespace.

| Profile | PSA label | Container escape risk | Typical use |
|---|---|---|---|
| `baseline` *(default)* | `pod-security.kubernetes.io/enforce: baseline` | Low — privileged/host namespaces/hostPath/dangerous caps all blocked | Normal CI: builds, tests, integration runs |
| `restricted` | `pod-security.kubernetes.io/enforce: restricted` | Very low — adds runAsNonRoot, drop ALL caps, seccomp RuntimeDefault | High-isolation tenants; compliance workloads |
| `privileged` | `pod-security.kubernetes.io/enforce: privileged` | High — admission imposes no restrictions | DinD, Buildah-without-sandbox, kernel-module workflows |

The default is `baseline`.
A tenant must explicitly set `securityProfile: privileged` on the `ActionsGateway` to allow privileged worker pods — there is no silent path to it.
And setting it is necessary but **not sufficient**: `privileged` is only *eligible* in a namespace a platform administrator has opted in — see [Privileged eligibility is a platform decision](#privileged-eligibility-is-a-platform-decision) below.

In-runner image builds (`docker build`, the most common heavyweight runner workload) are where this profile choice bites hardest.
The [In-runner image builds](../operations/in-runner-image-builds.md) operator guide maps each build approach — BuildKit-rootless, Sysbox, and privileged Docker-in-Docker (DinD) — to the profile it needs, so most builds land on `baseline` rather than `privileged`.

**Rootless BuildKit at `baseline` still widens what a build can reach in the kernel.** Its builder container names a seccomp and an AppArmor profile that allow user namespaces and mounts, which the defaults block.
Kernel code reachable only that way has had privilege-escalation bugs, so a build that exploits one reaches the node.
Three things bound it: the profiles exist only on nodes where a cluster admin [installs them](../../deploy/node-profiles/rootless-buildkit/README.md), only the builder container uses them, and they otherwise follow containerd's defaults.
Two of AppArmor's other rules come out weaker, and [the profiles' README](../../deploy/node-profiles/rootless-buildkit/README.md#what-the-profiles-loosen) says which.
The shape is opt-in, and for untrusted pull requests `kata-dind` remains the stronger choice.

**Rootless Docker at `baseline` widens it further, behind a user namespace.** `rootless-dind` runs a Docker daemon under profiles looser than rootless BuildKit's, and mounts `/proc` unmasked.
What makes that acceptable is `hostUsers: false`: every user in the pod, root included, is unprivileged on the node, so the kernel refuses writes to node-wide settings by ownership and not by a profile.
Pod Security applies the same reasoning, allowing an unmasked `/proc` at `baseline` only for such a pod, from Kubernetes 1.35.
Removing that one field from the template would leave its loosened profiles with nothing behind them.
[The node setup's README](../../deploy/node-profiles/rootless-dind/README.md#what-this-loosens) lists each change.

### Privileged eligibility is a platform decision

The tenant owns the `ActionsGateway` CR, so a tenant can *self-select* `securityProfile: privileged` at create — only *downgrades* of an existing CR are otherwise gated (see [No silent profile downgrades](#no-silent-profile-downgrades) below).
That left a self-granted-escalation gap: `privileged` makes the GMC stamp the namespace PSA to `privileged`, the cluster's least-restrictive pod-security posture, so a tenant who could create an `ActionsGateway` could grant their own namespace that posture at will (Q133).

Whether a namespace may run privileged workers is a **platform** decision, not a tenant one.
The GMC validating webhook therefore rejects any `ActionsGateway` requesting `securityProfile: privileged` — at **create or update** — unless its namespace carries the label

```
actions-gateway.com/privileged-profile: allowed
```

applied by a platform administrator.
This is the same trust model as the `actions-gateway.com/tenant` marker (see [Constraining the GMC's PSA-stamping privilege](#constraining-the-gmcs-psa-stamping-privilege)): a label on the *namespace*, an object the tenant does not own and cannot edit, set by a trusted identity.
The GMC never sets it itself.

The granting value is the enum keyword `allowed`, **not** `true`, deliberately: a boolean-looking label value invites the YAML coercion footgun (`privileged-profile: true` parses as a boolean, which a string label value then rejects or mishandles — and YAML 1.1 coerces `yes`/`no`/`on`/`off` too), so a non-boolean keyword is both safer to author and self-documenting.
The value is matched exactly.
This is the project-wide convention for new operator-set labels and annotations — see [Kubernetes API conventions](../development/kubernetes-conventions.md#label--annotation-value-conventions).

The gate is **fail-closed**: an absent label, any value other than `allowed`, or a namespace the webhook cannot read all leave privileged **ineligible** and the request is rejected.
Non-privileged profiles (`baseline`, `restricted`, and the empty default) never consult the label and are unaffected.

The two privileged gates are independent and both must pass: the namespace must be labelled eligible (this check), *and* on an update the rank-downgrade guard still requires the `actions-gateway.com/allow-profile-downgrade: allowed` annotation (anything → `privileged` is a downgrade in rank).
The label is the platform's eligibility decision; the annotation is the tenant's deliberate, auditable act of relaxing their own profile.

This is a webhook check rather than a CRD CEL `XValidation` rule because the decision depends on a label of a *different* object (the namespace), which a spec-scoped CEL rule cannot read.
The webhook reads the namespace's current label through the uncached API reader, so a tenant cannot smuggle eligibility in through the CR.
Operators grant eligibility per [Tenant Onboarding](../operations/tenant-onboarding.md); a tenant who hits the rejection is pointed at [troubleshooting: privileged profile rejected](../operations/troubleshooting.md#privileged-security-profile-rejected-namespace-not-eligible).

### Constraining the GMC's PSA-stamping privilege

Stamping a PSA label on a namespace requires `patch` on `namespaces`, which is cluster-scoped — RBAC cannot express "only namespaces the GMC manages".
Left unconstrained, a compromised GMC pod could relabel `kube-system` (or any namespace) to `privileged`.
Two controls confine the grant:

- **A trusted marker label.** A namespace is eligible for GMC management only if an administrator has labelled it `actions-gateway.com/tenant: managed`.
  This is a tenant onboarding pre-condition (see [Tenant Onboarding](../operations/tenant-onboarding.md)).
  The GMC never sets this label itself — doing so would defeat the control.
- **The `namespace-psa-guard` ValidatingAdmissionPolicy.** Scoped to the GMC ServiceAccount only, it denies any namespace `UPDATE` unless the *existing* namespace already carries the marker (read from `oldObject`, which the requester cannot forge), and denies any change to a namespace label other than the six `pod-security.kubernetes.io/*` keys or to any annotation.
  It also pins their values (Q1328): each mode label carries the profile derived from the namespace's `actions-gateway.com/security-profile` label (`baseline` when absent), at version `latest`, none may be dropped, and `privileged` needs `actions-gateway.com/privileged-profile=allowed`.
  Before that pin envtest admitted the GMC setting `enforce=privileged` on a `restricted` namespace with no eligibility label.
  It ships in the Helm chart (`charts/actions-gateway/templates/namespace-psa-guard.yaml`, gated on `admissionPolicy.enabled`).

The policy does **not** ban writing `privileged` outright, because `securityProfile: privileged` is a supported per-tenant opt-in and the GMC legitimately stamps it on those tenants' namespaces.
It admits `privileged` only where the namespace's own labels already select it and the platform has made it eligible, so the GMC's grant adds no route to it beyond the platform's.

### No silent profile downgrades

Separately from the GMC's stamping privilege, the `namespace-security-profile-guard` ValidatingAdmissionPolicy prevents a tenant namespace's profile from being *silently* weakened.
It acts on the namespace's `actions-gateway.com/security-profile` label, on namespaces labelled `actions-gateway.com/tenant: managed`, and it constrains whoever edits that label rather than only the GMC.
The profiles are ranked `privileged(0) < baseline(1) < restricted(2)`; on update the policy compares the old and new rank:

- An **upgrade** (`baseline → restricted`) — hardening — is always allowed.
  So is a no-op change.
- A **downgrade** (`restricted → baseline`, or anything → `privileged`) is **rejected** unless the namespace carries the annotation `actions-gateway.com/allow-profile-downgrade: allowed`.
  The value is matched exactly, so the v1 spelling `"true"` permits nothing.
- Setting the label when the namespace is **created** is not a downgrade and is not checked by this rule, because there is no old rank to compare against.

This closes the accidental path without trapping operators.
A stray `kubectl apply` of an older namespace manifest — or one that *drops* the label — does not carry the annotation, so it is refused rather than quietly relaxing isolation (an absent label ranks as its `baseline` default, so dropping it from `restricted` is a downgrade too).
But a *deliberate* relaxation — for example rolling back a `baseline → restricted` hardening attempt that turned out to break the tenant's pods at admission — needs only a two-field edit on the namespace (set the annotation, set the label), not a recreate.
Requiring the explicit annotation keeps the relaxation auditable while keeping the safe direction (hardening) cheap and the unsafe direction (relaxing) intentional.

The check is a ValidatingAdmissionPolicy because the label and the annotation it reads both live on the namespace being admitted, so `object` and `oldObject` hold everything it needs.
A policy runs in the API server, so there is no webhook pod whose availability the check depends on.
It ships in the Helm chart (`charts/actions-gateway/templates/namespace-security-profile-guard.yaml`, gated on `admissionPolicy.enabled`).
(`gitHubAppRef.name` is deliberately left mutable: changing it is the supported credential-rotation mechanism — see §3.2.)

This is a guard against *accidental/silent* downgrade, not an absolute boundary: anyone who can write the namespace's labels and annotations is trusted to relax the profile on purpose, and one with direct namespace `patch` rights could edit the PSA labels regardless.
A *compromised GMC* relabelling namespaces is a separate threat, constrained by the `namespace-psa-guard` ValidatingAdmissionPolicy above, not by this rule.

### Mixing privileged and non-privileged workloads

PSA enforcement is namespace-scoped: every pod in a namespace is evaluated against the same profile.
A tenant that needs both privileged and non-privileged workloads deploys **two `ActionsGateway` CRs in two namespaces** — for example, `myteam-builds` with `securityProfile: privileged` for DinD jobs and `myteam-tests` with the default `baseline` for everything else.
Workflows route to the appropriate gateway via `runs-on:` labels matching RunnerGroups in each.

This is the same separation operators already use to assign different quotas, priority tiers, and node selectors to different workload classes — the security profile rides on the existing namespace boundary rather than introducing a new sub-namespace concept.

If finer granularity (per-RunnerGroup profile within one `ActionsGateway`) becomes necessary, the path forward is documented in [Appendix G](appendix-g-future-enhancements.md) as a future enhancement.

### Pairing `privileged` with a sandbox runtime

Selecting `privileged` removes the API-server-side admission guard but does not remove the option of sandbox-based isolation.
For tenants who need privileged *semantics* (a real Docker daemon, full syscall surface), the recommended pattern is a sandbox runtime, whoever wrote the workload code.
Trust in the author is not a kernel control: a trusted repository still runs third-party actions and dependencies, and a workflow pushed with a stolen token runs as its author.
The pattern:

```yaml
apiVersion: actions-gateway.github.com/v1alpha1
kind: ActionsGateway
metadata:
  name: builds
  namespace: myteam-builds
spec:
  securityProfile: privileged
  runnerGroups:
    - runnerLabels: [self-hosted, dind]
      podTemplate:
        spec:
          runtimeClassName: kata-containers   # or gvisor
          containers:
            - name: runner
              securityContext:
                privileged: true
```

`runtimeClassName: kata-containers` runs the worker pod inside a lightweight VM.
Privileged-inside-Kata grants the workload full control of a microVM kernel, not the host kernel — a container escape lands in a throwaway guest kernel rather than on the node.
See [Appendix B](appendix-b-worker-isolation.md) for the full tradeoff between `runc`, `gvisor`, and `kata-containers`.
(The `RuntimeClass` name is whatever the platform admin registered; the Q226 reference architecture registers `kata` → handler `kata-qemu`.)

Where no sandbox runtime is possible (GPU builds, machine families without nested virtualisation), [`rootless-dind`](../operations/runner-template-library.md#rootless-dind) runs most Docker jobs without a privileged container.
Where that is not enough either, a privileged worker's escape lands on the node, and fork refusal and egress limits lower its likelihood without containing it.
The operator then limits what the node holds: [Running `privileged-dind`: assume the node is lost](../operations/runner-template-library.md#running-privileged-dind-assume-the-node-is-lost) lists the node identity, Workload Identity, and taint requirements.

**Kata bounds the kernel, not the pod network.** A micro-VM does not isolate the cloud metadata server: Q226 measured the node's GCE service-account token endpoint returning `HTTP 200` from *inside* a Kata guest on GKE.
Escaping the container is no longer a path to the node, but minting node credentials over the pod network still is.
Kata must therefore be paired with a metadata control (GKE Workload Identity, AWS IMDSv2 hop-limit 1, or a NetworkPolicy denying `169.254.169.254/32`) and `automountServiceAccountToken: false` — which the AGC already sets unconditionally on worker pods.

On a cluster with a policy-enforcing CNI, the tenant policies this system generates already supply that NetworkPolicy leg, though not in the shape the sentence above implies.
NetworkPolicy is allowlist-only and has no deny primitive, so nothing here names the metadata address.
The address falls inside the link-local block `169.254.0.0/16` that the DNS rule admits for NodeLocal DNSCache (§H.5), and what keeps the metadata server out is that this rule is scoped to port 53, which the metadata service does not serve.
Widening that rule's ports, or adding any egress rule with an empty `to`, hands a worker pod the node's cloud credentials.
Both halves are now tested: `TestBuildNetworkPolicy_DeniesCloudMetadataServer` pins the authored policy on every PR, and `E2E_V2_DirectEgress_MetadataServerBlocked` proves a real CNI honours the port scoping on the Calico lane (Q716).
Kata is one layer, not a posture; the capabilities a DinD workload still needs inside the guest approach `privileged`, so the whole guarantee rests on the VM boundary.
See [Running DinD workloads under Kata § What Kata does not buy you](../operations/kata-dind-workloads.md#what-kata-does-not-buy-you).

**The platform can enforce this pairing, and no longer only recommend it.** `runtimeClassName` lives in the `PodTemplate`, but in v2 the `PodTemplate` need not be tenant-owned: a cluster-scoped `ClusterRunnerTemplate` is platform-authored, and the Q172 resolution ladder (`templateRef` → `ActionsGateway.spec.defaultTemplateRef` → the annotated cluster-default `ClusterRunnerTemplate`, then fail closed) means a `RunnerSet` that names no template of its own resolves to one the platform wrote.
Marking a sandbox-runtime template as the cluster default makes the pairing the outcome a tenant gets by default rather than one they have to choose.
GAG ships the pod shape for this as `kata-plain`, or `kata-dind` for jobs that need a Docker daemon, in the [runner template library](../operations/runner-template-library.md), which deliberately does **not** ship marked as a default: which template a cluster defaults to is the platform team's decision to make, not the project's.

What remains tenant-owned is a `RunnerSet` that authors its own namespaced `RunnerTemplate` and names it explicitly.
The GMC webhook holds that template to the Pod Security Standards `baseline` level on every profile, and to the volume types the `restricted` level allows (Q1322), so the escape hatch it offers is a weaker pod shape, not a more privileged one.
The webhook runs the upstream checks (`k8s.io/pod-security-admission/policy`), not a list of its own, at a pinned Pod Security Standards version (1.37).
Pinning keeps a dependency update from tightening admission between releases; raising the pin is an API change.

The `baseline` rule is what makes platform ownership pin the pod shape in a `privileged`-profile namespace.
Pod Security Admission imposes nothing there, and before `v2.0.0` the webhook refused only `securityContext.privileged: true`, so a tenant could author `hostPath`, added capabilities or an `Unconfined` seccomp profile and reach the node without a privileged container.
A shape past `baseline` now exists only as a `ClusterRunnerTemplate`, unless the platform has turned the rule off as described below.

The volume-type rule covers the gap `baseline` leaves on every profile but `restricted`.
`baseline` forbids `hostPath` alone, so it admits `nfs` and `iscsi` (pinned by `TestUpstream_PodSecurity_BaselineAdmitsNetworkVolumes`), and the node mounts those from a server the tenant names: traffic the workload NetworkPolicy and the egress proxy never see.
The types left are node-local, pulled like an image, or provisioned through a platform-controlled `PersistentVolume`, `StorageClass` or `CSIDriver`.
Whether a node could have completed such a mount depends on its image and firewall and was never observed.

A template stored before these rules is not re-checked until its `podTemplate` changes, so they bind new and edited templates, and Pod Security Admission remains the only runtime check on a stored one.

Both rules can be turned off install-wide with the GMC flag `--allow-unchecked-runner-template-pod-shape` (chart value `allowUncheckedRunnerTemplatePodShape`), default off.
Admission is conjunctive: a platform's `ValidatingAdmissionPolicy` or policy engine can refuse more than this webhook but cannot admit what it refuses, so a built-in rule with no opt-out would take the pod-shape decision away from a platform that already makes it finer-grained, for example by permitting `hostPath` under one directory.
With the flag set, that policy is the only thing between a tenant in a `privileged`-profile namespace and a host-reaching pod, and the only thing between a tenant on any profile but `restricted` and an `nfs` or `iscsi` volume the node mounts from a server the tenant names.
Both are the state before `v2.0.0`, and the second reaches the default `baseline` profile, which is why the default is to enforce.
A template admitted while the flag was set is a stored template once it is cleared, and is not re-checked until its `podTemplate` changes.
The flag does not reach the privileged-container rule, the PriorityClass allowlist or the API-credential rule below.

### Privileged worker containers are admitted only under the privileged profile

The GMC validating webhook (`validateRunnerGroups`) rejects a `securityContext.privileged: true` container or init-container in any RunnerGroup's `PodTemplate` — **except** when the `ActionsGateway` has explicitly set `securityProfile: privileged`.
Under `baseline` (the default) and `restricted`, a privileged container is refused at admission, secure by default with no silent opt-in.
The check is keyed on the *effective* profile, so an omitted/empty `securityProfile` is treated as `baseline` and still rejects.

This makes the webhook coherent with the rest of the profile model: the `privileged` profile stamps the namespace PSA to `privileged` so the pod is actually admittable, and the documented Kata/DinD pattern above (a `privileged: true` runner under `securityProfile: privileged`) is now accepted end to end rather than being blocked by the webhook while PSA would have allowed it.
The webhook covers only the GMC-managed `ActionsGateway` path; a directly-applied `RunnerGroup` CR bypasses the webhook entirely, so **Pod Security Admission — stamped per the namespace's profile — is the real enforcement backstop for both paths**.
Operators who hit the rejection are pointed at [troubleshooting: privileged worker container rejected](../operations/troubleshooting.md#privileged-worker-container-rejected-by-admission).

### Floor invariants apply at every profile

The AGC enforces the following on every worker pod regardless of profile, by overwriting the merged PodSpec before submission:

- `Spec.HostPID = false`
- `Spec.HostNetwork = false`
- `Spec.HostIPC = false`
- `Spec.AutomountServiceAccountToken = false`
- `Spec.ServiceAccountName = <worker SA>` (no K8s API credentials projected)
- Every `serviceAccountToken` source is removed from the template's `projected` volumes (Q1322).
  The automount field does not cover one: the apiserver stores a source the pod declares itself (`TestUpstream_ProjectedServiceAccountTokenSurvivesAutomountFalse`), and minting it is the kubelet's documented behaviour, not observed here.
  Admission also refuses the source on both template kinds, so the removal matters only for a template stored before `v2.0.0`.
- Every `podCertificate` source addressed to a signer under `kubernetes.io` is removed and refused the same way (Q1322).
  Kubernetes reserves that prefix and documents `kubernetes.io/kube-apiserver-client-pod` as issuing apiserver client certificates; the signer is unimplemented at `k8s.io/api` v0.37.2, so the route is closed before it exists.
  Not covered: a certificate from another signer whose CA the cluster administrator has configured the apiserver to trust, and a token a mutating admission webhook injects at pod creation (cloud workload identity), which the AGC never sees.
- Reserved env vars (`HTTP_PROXY`, `HTTPS_PROXY`, `NO_PROXY`, the payload mount path) are stamped by the controller

A tenant who sets `securityProfile: privileged` still cannot enable host namespace sharing or expose Kubernetes API credentials inside the worker pod.
These invariants are non-negotiable across all profiles.

### Secure-by-default pod SecurityContext and resources

Floor invariants above are non-negotiable.
*On top of them*, the AGC stamps a secure-by-default `SecurityContext` and resource requests/limits onto every worker pod.
These defaults **gap-fill only** — an explicit value in the tenant `PodTemplate` always wins, so a tenant can opt out of any individual default (e.g.
`runAsNonRoot: false` for a root-based image) without escalating to the `privileged` profile.

The hardening scales to the namespace's PSA profile (propagated to the AGC via the `SECURITY_PROFILE` env var the GMC sets on the AGC Deployment):

| Profile | SecurityContext defaults stamped |
|---|---|
| `baseline` *(default)* | Pod-level `runAsNonRoot: true` + `runAsUser: 1001` + `seccompProfile: RuntimeDefault`. Deliberately **not** `allowPrivilegeEscalation: false` or capability drop — `baseline` PSA permits in-job privilege escalation (`sudo`) and many CI jobs rely on it. |
| `restricted` | The above, plus the per-container PSA-restricted floor: `allowPrivilegeEscalation: false` and `capabilities.drop: [ALL]`. Without these the namespace's PodSecurity admission would reject the pod, so the AGC stamps them to make the profile usable rather than self-blocking. |
| `privileged` | None — this profile exists precisely so DinD / host-capability workloads can opt in via their own `PodTemplate`. |

**Under a Kata `runtimeClassName` the seccomp stamp satisfies admission and filters nothing by default.** Kata ships `disable_guest_seccomp = true`, so the guest's processes run with seccomp off (`Seccomp: 0` in `/proc/self/status`, against `2` for the same pod on `runc`; Kata 3.32.0).
The syscall surface they meet is the whole guest kernel and the VM is the boundary.
The non-root user, the capability drop and `no_new_privs` do apply inside the guest.

**Why `runAsUser: 1001` accompanies `runAsNonRoot: true`.** kubelet's `runAsNonRoot` enforcement can only *prove* a container is non-root against a **numeric** UID.
The default worker image (`ghcr.io/actions/actions-runner`, and the `cmd/worker` image built from it) declares its user **by name** — `USER runner` — which kubelet cannot resolve to a UID at admission.
With `runAsNonRoot: true` but no numeric UID, kubelet rejects the pod outright (`CreateContainerConfigError: container has runAsNonRoot and image has non-numeric user`), so an unmodified RunnerGroup would fail *every* job.
The AGC therefore gap-fills the runner image's own UID (1001) whenever non-root is being enforced, letting kubelet verify non-root without changing which user the runner actually runs as.
The gap-fill is skipped when a tenant sets `runAsNonRoot: false` (a root-based image), so it never contradicts an explicit opt-out, and an explicit `runAsUser` always wins.
(Q115)

`readOnlyRootFilesystem` is **not** defaulted on any profile: the GitHub Actions runner writes to its work, diagnostics, and home directories at runtime, so a read-only root would break essentially every job, and it is not part of the PSA `restricted` floor.
Tenants who can run with a read-only root may set it (plus the writable `emptyDir` mounts the runner needs) explicitly in their `PodTemplate`.

Resource requests **and** limits default to `500m` CPU / `1Gi` memory on every profile when the tenant container declares neither.
This moves a worker pod off Best-Effort QoS — the first thing the kubelet evicts under node pressure, which otherwise burns the eviction-retry budget fast.
A single-container worker pod with the defaults is Guaranteed QoS.
The eviction-retry budget backs it up on both acquisition tiers as of Q417 ([§4](04-operational-flows.md#on-the-scale-set-tier-q417)), so the QoS default is a first line of defence rather than the only one — on either tier.

## 5.7. Workload identity: the no-PEM delegation model

A gateway authenticates to GitHub as a GitHub App by signing a short-lived App JWT and exchanging it for an installation token.
There are two trust models for *where the App private key lives*, expressed as the two members of the `spec.credentials` discriminated union ([appendix-h §H.15](appendix-h-v2-api-decomposition.md#h15-other-breaking-changes-worth-batching)):

- **`githubApp` — the possession model (default, Q196).** The App's RSA private key lives at rest in a namespace `Secret`, mounted into the AGC, which signs the JWT in-process.
  This is the secure-by-default option: the key is confined to the tenant namespace under the GMC's Secret-read controls, and admission/RBAC are unchanged from v1.
- **`workloadIdentity` — the delegation model (Q197).** **No App private key is ever in the cluster.** The AGC holds only the non-secret App identity (`appId`/`installationId`) and a reference to an *external signer*.
  It proves its own pod identity to that signer's trust anchor and the anchor signs the App JWT on its behalf.
  The AGC never reads, holds, mounts, or logs the App key — there is no `privateKey` field on this member by construction.

`workloadIdentity` is on the strict-upgrade direction of the secure-by-default principle (it *removes* a stored credential), so it is offered as an explicit opt-in member; the in-cluster-PEM `githubApp` stays the default.
Choosing `workloadIdentity` regresses no property: the GitHub token-exchange channel still requires HTTPS, the App JWT still carries a `jti` replay defense and a 10-minute expiry, and the union CEL still enforces exactly one credential member.

**MVP signer — HashiCorp Vault transit + Vault Kubernetes auth.** The first external signer is Vault transit, chosen because it is kind-validatable end to end without a cloud account.
The flow holds no long-lived secret in the cluster:

1. The AGC reads its **kubelet-projected ServiceAccount token** fresh from disk — a short-lived token minted by the kubelet, not a stored `Secret`.
2. It presents that token to **Vault Kubernetes auth** (`POST auth/<mount>/login` with `{role, jwt}`); Vault verifies it via the cluster `TokenReview` API and returns a short-lived Vault **client token**, cached only in memory and re-fetched on lease expiry.
3. It asks **Vault transit** (`POST <transit>/sign/<key>`) to sign the App JWT's `header.payload` with an RSA key Vault holds — RSASSA-PKCS1-v1_5 over SHA-256, i.e. JWS `RS256`.
   The private key never leaves Vault.

The signing material's location is abstracted behind a `githubapp.Signer` interface (`JWTAlg`/`Sign`), so cloud KMS/HSM signers (AWS/GCP/Azure) add as new implementations + new `signer.provider` union members without another breaking change.
**No code path logs, returns in an error, or env-passes the projected ServiceAccount token, the Vault client token, or the produced signature** — Vault error responses surface only operational messages (`permission denied`) and HTTP status.
The Vault address is HTTPS-by-default (the ServiceAccount token transits it at login); a plaintext address is permitted only under an explicit dev/test opt-in, mirroring the GitHub-API-base-URL rule above.

Operator configuration is in [tenant-onboarding.md § Workload-identity credentials](../operations/tenant-onboarding.md#workload-identity-credentials-external-signer).
The GMC provisions a workload-identity AGC end to end (Q201): it stamps the signer config env, projects a Vault-audience-scoped ServiceAccount token volume (mounted read-only; never an env var), and runs the AGC under its per-gateway ServiceAccount — the in-cluster identity the operator binds to a Vault Kubernetes-auth role out of band.
The AGC's `vaultsigner` provider then logs in to Vault with that projected token and delegates the App-JWT sign to Vault transit, so the gateway authenticates to GitHub with no App key in the cluster.
The live no-PEM round-trip is covered by an in-cluster (dev-mode) Vault kind e2e.

> **NetworkPolicy egress to Vault (Q202).** The per-tenant AGC NetworkPolicy default-denies egress except DNS + GitHub + the kube API.
> Vault's `address` is an opaque URL, not a selectable peer, so the GMC takes the peer from `signer.vault.networkPolicy`: a pod/namespace selector (in-cluster Vault) or a CIDR (external Vault).
> When set, the GMC adds a **scoped** AGC→Vault egress rule — that one peer on the Vault API port parsed from `address` — to the per-gateway AGC NetworkPolicy only (worker pods never get it).
> It is emitted **only** for `credentials.type: WorkloadIdentity` with a Vault signer; a possession-model (`githubApp`) gateway keeps strict default-deny.
> Leave `networkPolicy` unset on a non-enforcing CNI (kindnet) or to manage the rule out of band — the egress posture is unchanged in that case.
> As with every egress negative this is enforced only by a policy-aware CNI.
>
> `signer.vault.networkPolicy` is a shared `EgressPeer` (selector | CIDR + optional explicit `port`) — the one descriptor tenant-delegated egress holes reuse, so the v2 API freezes one consistent shape (Q204).
> For Vault the `port` is left unset and derived from `address`; the default is unchanged: no peer, and no rule.
>
> **What bounds the peer.** The gateway's author writes it, so it is tenant input on a policy the platform otherwise authors, and the rule is added beside the API-server rule, where `apiServerCIDRs` does not narrow it.
> Admission bounds the CIDR form.
> A `cidr` can be no broader than `/16` for IPv4 or `/48` for IPv6, cannot be link-local (`169.254.0.0/16`, `fe80::/10`), and cannot cover four addresses where a cloud serves instance metadata or platform services outside link-local space: `100.100.100.200` (Alibaba Cloud), `168.63.129.16` (Azure), `fd00:ec2::254` (AWS) and `fd20:ce::254` (Google Cloud).
> The floor is a policy number, chosen from what a single CIDR has to cover: `/16` is the largest AWS VPC, which is what a tenant names to reach a load balancer with one address per zone, and `/48` is one IPv6 site.
> The floor is also what refuses `0.0.0.0/1`, which overlaps no link-local range, and it makes the link-local test exact, because an admitted CIDR that touches a link-local block lies wholly inside it.
> The widest admitted peer is therefore 65,536 IPv4 addresses on one port, on the AGC-only policy, and never a link-local address or one of the four listed (`TestV2_EgressPeer_CIDRAdmission`).
> Four things stay open.
> The address list is the ones known on 2026-11-10, not every address that serves node credentials: a cloud that serves them elsewhere is not refused, and neither is an IPv6 form that embeds `169.254.169.254` for a translator, such as `64:ff9b::a9fe:a9fe`.
> A selector peer is not bounded, because its reach is set by labels the schema cannot see: an empty `namespaceSelector` reaches every pod in the cluster on that port, though no node address and nothing outside the cluster, and the destination's own ingress policy still applies.
> A peer stored before `v2.0.0` is not re-checked until its `cidr` changes, so a stored `0.0.0.0/0` keeps its rule until an operator [finds and narrows it](../operations/upgrade.md#action-required-if-a-networkpolicy-peer-names-a-broad-or-link-local-cidr-the-value-is-now-rejected).
> And no operator allowlist gates the peer: a platform that wants one can refuse the field with its own admission policy.
>
> **NetworkPolicy egress to a trace collector.** `spec.tracing.networkPolicy` is the second consumer: one peer the gateway's author names, bounded the same way, on the port parsed from `endpoint`, on the AGC-only policy.
> The GMC never derives a peer from `endpoint`, so a gateway with tracing on and no peer stays default-deny, and worker pods never gain the rule.
> `spec.tracing.caBundleRef` is scoped the same way: the bundle replaces the system roots for the export connection only, and joins neither the trust the AGC uses for GitHub nor any worker pod's.
> An unresolved bundle is advisory rather than fail-closed, because traces are telemetry and a lost bundle should not stop CI: the mount is optional, and with no file the exporter keeps verifying against the system roots, so the failure mode is no spans and never an unverified connection (`TestInit_UnusableCertificateFileKeepsVerifying`).
> A tenant can only ever point its own AGC's spans at a peer it names, which is why this is tenant-delegated rather than admin-governed.
> See [appendix-g §G.9](appendix-g-future-enhancements.md#g9-networkpolicy-egress-extensibility-signers-telemetry-job-dependencies).

---

← [Operational Flows](04-operational-flows.md) | [Back to index](README.md) | Next: [Implementation Phases →](06-implementation-phases.md)
