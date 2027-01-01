# 3. API & Data Contract Specifications

← [Core Architecture](02-architecture.md) | [Back to index](README.md) | Next: [Operational Flows →](04-operational-flows.md)

---

This chapter specifies the contracts the system is built against: the Kubernetes custom resources tenants and the GMC exchange, the Secret schema that carries GitHub App credentials, the GitHub broker endpoints the AGC re-implements, and the rate-limit budget those calls have to fit inside.

## Table of Contents

- [3.1. Kubernetes CRD Schemas](#31-kubernetes-crd-schemas)
- [3.2. GitHub App Credentials Secret Schema](#32-github-app-credentials-secret-schema)
- [3.3. Re-implemented Broker API Endpoints](#33-re-implemented-broker-api-endpoints)
- [3.4. Broker Payload Blueprints (Go Structs)](#34-broker-payload-blueprints-go-structs)
- [3.5. GitHub API Rate Limit Budget](#35-github-api-rate-limit-budget)

## 3.1. Kubernetes CRD Schemas

Two Custom Resource Definitions are introduced.
`ActionsGateway` is namespace-scoped and owned by the GMC.
`RunnerGroup` is namespace-scoped and owned by the AGC.
Both live in the tenant's namespace.
The GMC creates `RunnerGroup` resources as part of AGC bootstrapping.

> **v2 API (`v2`, group `actions-gateway.com`).** `v2.0.0` serves the decomposed v2 API alone: the five kinds (`ActionsGateway`, `RunnerSet`, `RunnerTemplate`, `ClusterRunnerTemplate`, `EgressProxy`) and their GMC/AGC reconcilers, multiple gateways per namespace, and the namespace-scoped security profile.
> This `v1alpha1` surface (`actions-gateway.github.com`), `v2alpha1`, `v2beta1` and the classic acquisition machinery were **removed at `v2.0.0`**, announced one release ahead in `v1.3.0`; see the [removal notice](../operations/v1alpha1-deprecation.md). v2 splits the `ActionsGateway` + `RunnerGroup` monolith into five kinds, renames the group to the project-owned domain, and freezes the field-naming/immutability decisions.
> The full v2 shape and rationale are the design source of truth in [Appendix H — v2 API Decomposition](appendix-h-v2-api-decomposition.md); the milestone sequencing is in the [v2 API plan](../plan/v2-api.md).
> The schemas below describe the 1.x `v1alpha1` API as it was served before that removal.

```go
// SecretReference is a pointer to a Kubernetes Secret, with an optional
// namespace override. Because ActionsGateway is namespace-scoped, Namespace
// defaults to the namespace of the ActionsGateway CR itself when omitted.
type SecretReference struct {
    // Name is the name of the Secret object.
    Name string `json:"name"`

    // Namespace is the namespace the Secret lives in.
    // Defaults to the namespace of the ActionsGateway CR when omitted,
    // so tenants can supply their own credentials without platform team
    // involvement. Override only if the Secret is managed centrally.
    // +optional
    Namespace string `json:"namespace,omitempty"`
}

// ProxyConfig configures the per-tenant egress proxy pool and its autoscaler.
type ProxyConfig struct {
    // MinReplicas is the minimum number of proxy pods the HPA will maintain.
    // Must be >= 1. Defaults to 2 to ensure availability across node failures.
    // +optional
    // +kubebuilder:default=2
    MinReplicas *int32 `json:"minReplicas,omitempty"`

    // MaxReplicas is the upper bound the HPA may scale the proxy pool to.
    // Should be sized to handle peak concurrent job egress. Defaults to 10.
    // +optional
    // +kubebuilder:default=10
    MaxReplicas *int32 `json:"maxReplicas,omitempty"`

    // TargetCPUUtilizationPercentage is the average CPU utilization across
    // proxy pods that the HPA targets when scaling. Defaults to 60.
    // +optional
    // +kubebuilder:default=60
    TargetCPUUtilizationPercentage *int32 `json:"targetCPUUtilizationPercentage,omitempty"`

    // Resources sets CPU and memory requests/limits for proxy pods.
    // Resource requests are required for the HPA to compute CPU utilization
    // percentages — without them the HPA metric shows as <unknown> and
    // autoscaling does not function.
    // Defaults: requests 10m CPU / 32Mi memory; limits 500m CPU / 64Mi memory.
    // +optional
    Resources corev1.ResourceRequirements `json:"resources,omitempty"`

    // NoProxyCIDRs is a list of destinations appended to the NO_PROXY environment
    // variable injected into the AGC and worker pods, excluding them from the
    // per-tenant egress proxy. Entries may be CIDR prefixes ("10.0.0.0/8"), bare
    // IPs, or NO_PROXY domain suffixes for internal destinations
    // ("svc.cluster.local", "internal.example.com"). The admission webhook rejects
    // any entry that would route the tenant's GitHub traffic around the proxy — a
    // hostname matching the configured gitHubURL host or the public GitHub domains
    // (github.com, githubusercontent.com, ghcr.io, …) — because that silently
    // defeats egress-IP attribution. Never list GitHub here. A CIDR/IP covering
    // GitHub's rotating ranges is not detected and stays the operator's
    // responsibility.
    // Cluster-internal destinations are appended automatically by the GMC:
    // svc.cluster.local, kubernetes.default.svc, localhost, 127.0.0.1, and this
    // cluster's API server ClusterIP (read from KUBERNETES_SERVICE_HOST). Neither
    // the API server nor the service CIDR needs to be named here on any
    // distribution; set this field only to exempt an additional internal
    // destination of your own.
    // NOTE: the API server exemption is derived, not hardcoded. It has to be — the
    // ClusterIP is 10.96.0.1 on kind/kubeadm, 172.20.0.1 on EKS, 10.0.0.1 on AKS and
    // provider-assigned on GKE, and client-go dials it by IP, so a fixed CIDR (or a
    // DNS-only exemption) sends the AGC's own API traffic through the tenant proxy
    // and crash-loops it (Q465).
    // +optional
    NoProxyCIDRs []string `json:"noProxyCIDRs,omitempty"`

    // ManagedNetworkPolicy controls whether the GMC automatically refreshes
    // proxy pod NetworkPolicy egress rules from api.github.com/meta every 24h.
    // Set to false when using FQDN-based egress policies (Cilium, Calico Enterprise).
    // Defaults to true.
    // +optional
    // +kubebuilder:default=true
    ManagedNetworkPolicy *bool `json:"managedNetworkPolicy,omitempty"`
}

// ActionsGateway is a namespace-scoped CRD managed by the GMC.
// Tenants create it in their own namespace to provision a gateway instance.
// One instance per namespace is supported.
type ActionsGatewaySpec struct {
    // GitHubAppRef points to a Secret containing the tenant's GitHub App
    // private key and App ID.
    //
    // The Secret always resolves in the ActionsGateway CR's own namespace, so
    // a tenant can create it alongside the CR and manage credential rotation
    // themselves. GitHubAppRef.Namespace is inert and must be left empty; the
    // admission webhook rejects any non-empty value.
    GitHubAppRef SecretReference `json:"gitHubAppRef"`

    // GitHubURL is the GitHub organization, enterprise, or repository URL this
    // gateway's runners register against — e.g. "https://github.com/my-org",
    // "https://github.com/my-org/my-repo", or, for GitHub Enterprise Server,
    // "https://ghes.example.com/my-org". It is REQUIRED: a gateway with no URL
    // has nothing to register against. The AGC reads it to derive its org-scoped
    // vs repo-scoped REST endpoints. It pairs with gitHubAppRef — the App
    // installation must cover the same org/enterprise.
    //
    // Structural validation (https
    // scheme, host present, an org/owner path segment) is performed by the GMC
    // validating webhook so the error can name the offending component; the CRD
    // carries a Pattern (^https://) as a cheap scheme guard.
    //
    // +kubebuilder:validation:MinLength=1
    // +kubebuilder:validation:MaxLength=2048
    // +kubebuilder:validation:Pattern=`^https://`
    GitHubURL string `json:"gitHubURL"`

    // Proxy configures the egress proxy pool deployed in front of the AGC
    // and worker pods. All GitHub traffic routes through this pool.
    // +optional
    Proxy ProxyConfig `json:"proxy,omitempty"`

    // RunnerGroups defines the initial set of RunnerGroup specs the GMC
    // bootstraps inside the tenant namespace on creation.
    RunnerGroups []RunnerGroupSpec `json:"runnerGroups,omitempty"`

    // There is deliberately no namespace-quota field. The namespace
    // ResourceQuota (and any LimitRange) is platform-owned: the platform admin
    // creates and manages it on the tenant namespace, and the gateway operates
    // within it without ever creating or mutating it. A tenant-authored quota
    // was removed pre-1.0 (Q130) because a tenant-set quota is no real cap — the
    // tenant could raise it — and it fought GitOps/platform ownership. See
    // §5 (Security) and operations/tenant-onboarding.md.

    // SecurityProfile selects the Pod Security Admission level the GMC
    // stamps on the tenant namespace at provisioning time. The chosen
    // level applies to every pod the AGC creates (workers, sidecars in
    // the PodTemplate) and is enforced by the in-tree PodSecurity
    // admission plugin built into the Kubernetes API server — no
    // external policy engine (Kyverno, OPA Gatekeeper) is required.
    //
    //   - baseline   (default) — blocks privileged containers, host
    //                  namespaces (PID/IPC/Network), hostPath volumes,
    //                  dangerous capabilities (SYS_ADMIN, NET_ADMIN,
    //                  etc.), hostPort, /proc mount manipulations.
    //                  Suitable for normal CI workloads.
    //   - restricted — all of baseline, plus requires runAsNonRoot,
    //                  drops ALL capabilities, requires seccompProfile
    //                  RuntimeDefault, forbids allowPrivilegeEscalation.
    //                  Use for tenants with strict isolation requirements.
    //   - privileged — no admission-level restrictions. Required for
    //                  workloads that need privileged containers, host
    //                  namespaces, or specific capabilities — most
    //                  commonly docker-in-docker (DinD), Buildah without
    //                  a sandbox runtime, or kernel-module workflows.
    //                  Tenants choosing this level SHOULD pair it with
    //                  runtimeClassName: kata-containers or gvisor on
    //                  the RunnerGroup PodTemplate to recover isolation
    //                  via sandboxed runtime (see Appendix B).
    //
    // Tenants needing both privileged and non-privileged workloads
    // deploy two ActionsGateway CRs in two namespaces and route
    // workflows to the appropriate one via runs-on: labels. Per-tenant
    // namespaces are the unit at which the profile is chosen.
    //
    // The GMC writes these labels on the tenant namespace:
    //   pod-security.kubernetes.io/enforce: <securityProfile>
    //   pod-security.kubernetes.io/enforce-version: latest
    //   pod-security.kubernetes.io/warn:    <securityProfile>
    //   pod-security.kubernetes.io/audit:   <securityProfile>
    //
    // The AGC continues to enforce its own invariants regardless of the
    // selected profile: hostPID/hostNetwork/hostIPC are forced to false
    // and automountServiceAccountToken to false on every worker pod.
    // PSA is the safety net; the AGC's invariants are the floor.
    //
    // securityProfile may be UPGRADED in place (e.g. baseline -> restricted)
    // freely. A DOWNGRADE (relaxing isolation, e.g. restricted -> baseline, or
    // anything -> privileged) is rejected by the GMC validating webhook unless
    // the object carries the annotation
    // actions-gateway.github.com/allow-profile-downgrade: "true". This keeps a
    // stray re-apply — or a manifest that drops the field and lets it
    // re-default to baseline — from silently weakening a tenant, while still
    // letting an operator roll back a failed hardening attempt with a two-field
    // edit rather than recreating the ActionsGateway. The webhook is used (not
    // a CRD CEL rule) because the decision reads metadata.annotations, which a
    // spec-scoped CEL XValidation rule cannot see. gitHubAppRef.name is left
    // mutable so credential rotation by Secret name keeps working — see the
    // Secret-rotation note later in this document.
    //
    // v2 note: the v2 (actions-gateway.com) API REMOVES this field. There,
    // the Pod Security level is selected by the namespace label
    // actions-gateway.com/security-profile (GMC-guarded), because PSA is
    // namespace-scoped and co-located v2 gateways share one posture. This v1
    // contract is unchanged and accurate for v1alpha1; see appendix-h §H.16 #7.
    //
    // +optional
    // +kubebuilder:default=baseline
    // +kubebuilder:validation:Enum=baseline;restricted;privileged
    SecurityProfile string `json:"securityProfile,omitempty"`

    // LogLevel sets the log verbosity of this tenant's AGC and egress proxy:
    // info (default) or debug. The GMC threads it to both workloads as the
    // LOG_LEVEL environment variable, exactly as securityProfile flows as
    // SECURITY_PROFILE. The proxy reads LOG_LEVEL directly; the AGC reads it to
    // set its zap level unless an explicit --zap-log-level flag is passed (the
    // GMC never stamps one). Changing it is a rolling restart of the AGC and
    // proxy Deployments — the value is part of their pod templates — not a hot
    // reload; the new level takes effect once the pods roll.
    //
    // debug surfaces the AGC's per-session/per-job/per-pod lifecycle lines (the
    // listener/multiplexer/provisioner traces with their correlation fields) and
    // the proxy's per-CONNECT detail. At thousands of concurrent sessions those
    // lines dominate log volume, so debug is a deliberate, temporary opt-in for a
    // bug repro. The default is info — never debug — so a CR that omits the field
    // never silently runs at debug verbosity (a verbosity/noise regression).
    // Unlike securityProfile there is no downgrade gate: lowering verbosity is not
    // a security relaxation, so info<->debug transitions are unconstrained.
    //
    // +optional
    // +kubebuilder:default=info
    // +kubebuilder:validation:Enum=info;debug
    LogLevel string `json:"logLevel,omitempty"`

    // OOMRetryPolicy selects how this tenant's AGC retries a runner killed for
    // memory. Every value repeats the reason an out-of-memory reporter writes on
    // the worker's pod in the failed job's record. Auto (the default)
    // is UseReportedLimit where the reporter chart's guard binding selects this
    // namespace and AssumeContainerLimit elsewhere, and status.oomRetryPolicy
    // records which. AssumeContainerLimit handles every kill as the runner's own
    // limit, which it raises. UseReportedLimit
    // waits up to 30 seconds after the pod ends for the runner's reason,
    // and withholds the raise and the re-run where it names the pod's limit or
    // one above the pod (04 §4.2, Q1406). The GMC threads UseReportedLimit alone, as
    // AGC_OOM_RETRY_POLICY, so a gateway that resolves to AssumeContainerLimit
    // keeps its pod template.
    // +optional
    // +kubebuilder:default=Auto
    // +kubebuilder:validation:Enum=Auto;AssumeContainerLimit;UseReportedLimit
    OOMRetryPolicy string `json:"oomRetryPolicy,omitempty"`

    // Tracing configures opt-in OpenTelemetry distributed tracing for this
    // tenant's AGC. The GMC translates these fields into the standard
    // OpenTelemetry OTEL_* environment variables on the AGC Deployment — the
    // AGC reads only those (cmd/agc/internal/tracing). Tracing stays off
    // unless tracing.endpoint is set, so an ActionsGateway with no tracing
    // block keeps the AGC's no-op tracer provider.
    //
    // There is deliberately no field for OTEL_EXPORTER_OTLP_HEADERS: those
    // can carry bearer tokens, and the project keeps secrets out of
    // environment variables. Authenticate the collector at the network layer
    // (in-cluster collector or a service mesh) instead.
    // +optional
    Tracing TracingConfig `json:"tracing,omitempty"`
}

// TracingConfig maps to the AGC's OpenTelemetry OTEL_* environment variables.
type TracingConfig struct {
    // Endpoint is the OTLP/gRPC collector address (e.g.
    // "https://otel-collector.observability.svc.cluster.local:4317"). Setting it enables
    // tracing; an empty Endpoint emits no OTEL_* env. Maps to
    // OTEL_EXPORTER_OTLP_TRACES_ENDPOINT. A value the exporter cannot parse as a URL is
    // rejected, by a rule that passes an unchanged value because ratcheting misses the
    // status subresource on Kubernetes 1.31 and 1.32.
    // +optional
    Endpoint string `json:"endpoint,omitempty"`

    // Insecure disables TLS for the OTLP/gRPC connection. Defaults to false
    // (TLS required). Maps to OTEL_EXPORTER_OTLP_TRACES_INSECURE. Rejected with an
    // https:// Endpoint, which contradicts it and which the exporter follows; an
    // unchanged stored pair still passes.
    // +optional
    Insecure *bool `json:"insecure,omitempty"`

    // CABundleRef names a ConfigMap in this namespace holding, under "ca.crt", the
    // PEM bundle the AGC verifies the collector against, replacing the system roots
    // for this connection alone. Needs an https:// Endpoint with Insecure unset or
    // false. An unresolved ref sets the advisory TracingCABundleUnresolved condition
    // and blocks nothing. Maps to OTEL_EXPORTER_OTLP_TRACES_CERTIFICATE.
    // +optional
    CABundleRef *LocalConfigMapReference `json:"caBundleRef,omitempty"`

    // NetworkPolicy names the collector as an egress peer. The GMC emits one
    // AGC-only rule on the port parsed from Endpoint, and never derives a peer from
    // Endpoint itself, so egress stays closed until this is set. Needs an Endpoint.
    // A CIDR peer is at most an IPv4 /16 or an IPv6 /48, and never link-local.
    // +optional
    NetworkPolicy *EgressPeer `json:"networkPolicy,omitempty"`

    // Sampler selects the trace sampler. Maps to OTEL_TRACES_SAMPLER.
    // +optional
    // +kubebuilder:validation:Enum=always_on;always_off;traceidratio;parentbased_always_on;parentbased_always_off;parentbased_traceidratio
    Sampler string `json:"sampler,omitempty"`

    // SamplerArg is the argument for the sampler (e.g. "0.1" for the
    // ratio-based samplers). Maps to OTEL_TRACES_SAMPLER_ARG.
    // +optional
    SamplerArg string `json:"samplerArg,omitempty"`

    // ResourceAttributes are merged onto every AGC span, rendered as a
    // sorted key=value list. Maps to OTEL_RESOURCE_ATTRIBUTES.
    // +optional
    ResourceAttributes map[string]string `json:"resourceAttributes,omitempty"`
}

// ActionsGatewayStatus uses standard Kubernetes Conditions for compatibility
// with kubectl wait, Argo CD health checks, and kstatus.
type ActionsGatewayStatus struct {
    // Conditions contains the current observed conditions of the gateway.
    // Known condition types: Ready, ProxyAvailable, AGCAvailable,
    // CredentialUnavailable, Degraded, ProxyQuotaPressure, ProxyQuotaExceeded,
    // RunnerGroupsDegraded, EgressRulesStale. The type and reason strings are
    // exported as consts from the GMC api package
    // (cmd/gmc/api/v1alpha1/conditions.go).
    Conditions []metav1.Condition `json:"conditions,omitempty"`

    // ProxyReadyReplicas is the number of proxy pods currently Ready.
    // +optional
    ProxyReadyReplicas int32 `json:"proxyReadyReplicas,omitempty"`

    // ActiveSessions is inert: the GMC never sets it. The live long-poll
    // session count is per-RunnerGroup, in RunnerGroupStatus.ActiveSessions.
    // It is removed with v1alpha1 at v2.0.0; v2's ActionsGatewayStatus omits it.
    // +optional
    ActiveSessions int32 `json:"activeSessions,omitempty"`

    // +optional
    ObservedGeneration int64 `json:"observedGeneration,omitempty"`
}

// Condition types for ActionsGateway:
//   Ready              — true when both proxy pool and AGC are healthy.
//   ProxyAvailable     — true when proxy pool has >= minReplicas pods Ready.
//   AGCAvailable       — true when the AGC Deployment has >= 1 pod Ready.
//   CredentialUnavailable — abnormal-is-true; the referenced GitHub App Secret is
//                        missing or unusable (Q156). Gates Ready=False.
//   Degraded           — abnormal-is-true (Q156); a reconcile could not provision
//                        the tenant's child resources. The failing step is named
//                        in the message (reason ProvisioningFailed). Set before
//                        the reconcile's early return so it is never stale; cleared
//                        (reason ReconcileSucceeded) on a fully successful
//                        reconcile. Gates Ready=False.
//   ProxyQuotaPressure — advisory WARNING (Q82); true when the proxy pool cannot
//                        scale to maxReplicas within the namespace ResourceQuota
//                        headroom (hard − used). Predictive and load-dependent.
//   ProxyQuotaExceeded — advisory ERROR (Q82); true when proxy replica creates
//                        are being rejected by the namespace ResourceQuota now
//                        (Deployment ReplicaFailure). Supersedes the warning.
//   RunnerGroupsDegraded — advisory (Q158); true when one or more owned
//                        RunnerGroups report an impairing condition (Credential-
//                        Unavailable / Degraded / RunnerVersionTooOld /
//                        WorkersUnschedulable — see
//                        agcv1alpha1.ImpairingConditionTypes). Rolls child health
//                        up to the gateway's single pane; the impaired groups are
//                        named in the message (reason RunnerGroupsImpaired). Does
//                        NOT gate Ready — the gateway infra can be healthy while a
//                        single tenant group is impaired. Exported as the gauge
//                        actions_gateway_runnergroups_degraded.
//   EgressRulesStale   — advisory (Q157); true when the GitHub egress IP-range
//                        allowlist has not been refreshed within the staleness
//                        window (just over two of the ~24h refresh cycles), so a
//                        stalled refresh loop may have let the proxy NetworkPolicy
//                        drift from GitHub's published ranges (reason
//                        RefreshStalled; RefreshNeverSucceeded while no ranges have
//                        loaded at all, so the NP carries no GitHub rule (Q1228),
//                        or no storage account names have, so a hostname allowlist
//                        denies uploads; RefreshCurrent clears it, RefreshPending
//                        where the allowlist carries neither). Does NOT gate Ready.
//                        Exported as the gauge actions_gateway_egress_rules_stale.
// ProxyQuota{Pressure,Exceeded} are mutually exclusive and do NOT gate Ready —
// the pool keeps serving at its current scale. See the two-tier convention in
// docs/development/kubernetes-conventions.md.

// PriorityTier maps a Kubernetes PriorityClass to a cumulative pod-count
// threshold. The AGC assigns the PriorityClass of the first tier whose
// threshold the current active-pod count has not yet reached.
//
// Thresholds are cumulative across the RunnerGroup, not per-tier slot counts.
// For example, given tiers with thresholds [5, 20, 30]:
//   - pods 1–5   → first tier's PriorityClass  (preempts lower-priority pods)
//   - pods 6–20  → second tier's PriorityClass (opportunistic, no preemption)
//   - pods 21–30 → third tier's PriorityClass  (best-effort, no preemption)
//   - pod 31+    → held; not created until count falls below 30
//
// The last tier's threshold is therefore the effective maxConcurrentJobs ceiling
// for this RunnerGroup. No separate maxConcurrentJobs field is required.
//
// PriorityClass objects are cluster-scoped and must be pre-created by the
// platform team before the RunnerGroup is applied — the GMC does not create
// them, as doing so would require a cluster-level write privilege expansion
// (the same platform-ownership model as the namespace ResourceQuota, Q130).
//
// The platform owns *which* PriorityClasses a tenant may reference (Q132). A
// PriorityClass carries a priority value and a preemptionPolicy (Kubernetes
// default PreemptLowerPriority); an unvalidated tenant-chosen class would let a
// tenant name a high-priority, preempting class and have the scheduler EVICT
// other tenants' running worker pods — breaking cross-tenant isolation. The GMC
// validating webhook therefore rejects any priorityClassName not on the platform
// allowlist (the --allowed-priority-classes flag; an empty allowlist forbids all
// references — secure default). Preemption behaviour is governed entirely by the
// platform-created PriorityClass object: the platform should set its
// preemptionPolicy to Never unless cross-tenant preemption is genuinely intended
// for that tier (PriorityClasses are global, so a PreemptLowerPriority class
// preempts across tenant boundaries). There is deliberately no tenant-settable
// per-tier preemptionPolicy field — it would be a tenant-controlled preemption
// lever the platform must own.
type PriorityTier struct {
    // PriorityClassName is the name of an existing cluster-scoped PriorityClass
    // to assign to worker pods when the active pod count is below Threshold. Must
    // reference a PriorityClass that already exists in the cluster AND appears on
    // the platform allowlist (--allowed-priority-classes); the GMC webhook
    // rejects any other name.
    PriorityClassName string `json:"priorityClassName"`

    // Threshold is the cumulative active-pod count at which this tier is
    // exhausted and the next tier (if any) takes over. Must be > 0 and
    // strictly greater than the previous tier's Threshold.
    // +kubebuilder:validation:Minimum=1
    Threshold int32 `json:"threshold"`
}

// RunnerGroup is a namespace-scoped CRD managed by the AGC.
// Each instance maps to an adaptive pool of listener goroutines backed by
// ephemeral worker pods. The GMC names RunnerGroup CRs as
// "{actionsgateway-name}-{runnergroup.name}".
//
// +kubebuilder:validation:XValidation:rule="!has(self.maxWorkers) || self.priorityTiers.size() == 0 || self.maxWorkers == self.priorityTiers[self.priorityTiers.size()-1].threshold",message="maxWorkers must equal the last priorityTiers threshold when both are set"
type RunnerGroupSpec struct {
    // Name is a stable identifier for this RunnerGroup within the ActionsGateway.
    // The GMC constructs the RunnerGroup CR name as "{actionsgateway-name}-{name}".
    // Must be unique within the ActionsGateway and must not change after creation.
    Name string `json:"name"`

    // MaxListeners is the maximum number of concurrent listener goroutines the AGC
    // will maintain for this RunnerGroup during a burst. The AGC always keeps at
    // least one listener goroutine running; additional goroutines are spawned as
    // jobs arrive (each spawning a replacement before handing off to a worker pod)
    // and shut themselves down once the queue is idle.
    //
    // This field caps burst job-acquisition concurrency, not the number of running
    // worker pods (which is bounded by PriorityTiers and the namespace
    // ResourceQuota). Steady-state rate-limit cost is one session per RunnerGroup
    // regardless of this value; peak cost is at most MaxListeners sessions.
    //
    // Set this to the maximum number of jobs expected to arrive simultaneously for
    // this RunnerGroup. For most RunnerGroups the default is sufficient; increase
    // it only if jobs are being lost during acquisition bursts.
    //
    // +kubebuilder:default=1
    // +kubebuilder:validation:Minimum=1
    MaxListeners int32 `json:"maxListeners,omitempty"`

    // MaxWorkers caps the number of worker pods this RunnerGroup may run
    // concurrently. When set without priorityTiers, the AGC enforces this
    // as a simple pod-count ceiling with no PriorityClass assignment —
    // no cluster-scoped PriorityClass objects are required, making this
    // the self-service option for teams that need a concurrency limit but
    // not scheduling priority control.
    //
    // When set alongside priorityTiers, MaxWorkers must equal the last
    // tier's Threshold (the effective concurrent-pod ceiling already
    // expressed by the tier list). Mismatches are rejected at admission
    // to prevent the two mechanisms from silently disagreeing about which
    // value the AGC enforces.
    //
    // When neither MaxWorkers nor PriorityTiers is set, the only active
    // ceiling is the namespace ResourceQuota — the RunnerGroup can consume
    // all available pod quota.
    //
    // +optional
    // +kubebuilder:validation:Minimum=1
    MaxWorkers *int32 `json:"maxWorkers,omitempty"`

    // RunnerLabels is the label set matched against workflow runs-on values.
    // At least one label is required (MinItems=1): an empty set would silently
    // match every workflow run. Each item must be non-empty, at most 256 chars,
    // and contain no whitespace or commas (comma is the runs-on list separator).
    //
    // +kubebuilder:validation:MinItems=1
    // +kubebuilder:validation:items:MaxLength=256
    // +kubebuilder:validation:items:Pattern=`^[^,\s]+$`
    RunnerLabels []string `json:"runnerLabels"`

    // PriorityTiers defines a list of PriorityClass assignments and their
    // cumulative pod-count thresholds. When a job is acquired, the AGC counts
    // the currently active and pending worker pods for this RunnerGroup and
    // assigns the PriorityClass of the first tier whose threshold has not yet
    // been reached. If the count equals or exceeds the last tier's threshold,
    // the pod is held and not created until capacity falls below that ceiling.
    //
    // This mechanism allows a RunnerGroup to guarantee a minimum number of
    // high-priority (preempting) slots while still permitting additional
    // opportunistic capacity at lower priority — without consuming dedicated
    // reserved resources when those slots are idle.
    //
    // Example — GPU runner with a hard floor of 5 preempting slots, up to 20
    // opportunistic, capped at 30 best-effort:
    //
    //   priorityTiers:
    //   - priorityClassName: runner-critical        # floor
    //     threshold: 5
    //   - priorityClassName: runner-standard        # burst
    //     threshold: 20
    //   - priorityClassName: runner-opportunistic   # best-effort
    //     threshold: 30
    //
    // PriorityClass objects must be pre-created by the platform team AND each
    // referenced name must appear on the GMC --allowed-priority-classes allowlist
    // (Q132); the GMC validating webhook rejects any other name so a tenant
    // cannot name a preempting class and evict other tenants' pods. Preemption
    // behaviour is set on the platform-owned PriorityClass object itself (the
    // platform should use preemptionPolicy: Never unless cross-tenant preemption
    // is intended). Tiers must be listed in strictly ascending threshold order.
    //
    // When PriorityTiers is empty the AGC stamps no PriorityClass of its own, and
    // the namespace ResourceQuota is the only active ceiling — but the worker pod
    // still inherits podTemplate.spec.priorityClassName if the template sets one
    // (itself allowlist-gated at admission, Q289).
    // +optional
    // +kubebuilder:validation:MaxItems=10
    PriorityTiers []PriorityTier `json:"priorityTiers,omitempty"`

    // PodTemplate is a standard Kubernetes PodTemplateSpec that controls the
    // ephemeral worker pod created for each acquired job. Tenants may use any
    // pod fields supported by the cluster — init containers, sidecars, volumes,
    // scheduling constraints, etc.
    //
    // The runner container must be named "runner". The AGC injects the runner
    // binary and job payload into this container; if no container named "runner"
    // is present the AGC prepends one using the WorkerImage below.
    //
    // Reserved fields (see WorkerPodTemplate for the full list) are rejected at
    // admission and overwritten by the AGC at pod-creation time.
    //
    // ARC alignment. ARC's AutoscalingRunnerSet exposes the runner container's
    // scheduling and resource knobs through its spec.template (a corev1.PodTemplateSpec).
    // The same surface is available here because PodTemplate embeds a
    // PodTemplateSpec — resources, nodeSelector, tolerations, affinity,
    // topologySpreadConstraints, runtimeClassName, securityContext, volumes,
    // and init/sidecar containers all map one-to-one with no translation. The
    // field is named "podTemplate" rather than ARC's "template" so the
    // underlying Kubernetes type is unambiguous at the spec level; tenants
    // copy-pasting from ARC manifests only need to rename the top-level key.
    PodTemplate  WorkerPodTemplate           `json:"podTemplate"`

    // WorkerImage is the fully-qualified container image for the runner container
    // when PodTemplate does not already define a container named "runner".
    // Production deployments SHOULD reference an immutable digest, e.g.
    // "ghcr.io/my-org/actions-runner-worker@sha256:abc...". Tag-only references
    // (e.g. ":2.334.0") are accepted but discouraged because they undermine the
    // upgrade-rollback semantics described in §2.6. Combine with
    // imagePullPolicy: IfNotPresent (digest pin) or Always (tag).
    //
    // GitHub enforces a minimum runner version at session creation time and
    // returns 400 Bad Request for versions below the threshold. Tenants are
    // responsible for keeping this image current; the AGC reads the runner
    // version off this reference each reconcile, then out of the image itself
    // in its registry (Q988), and reports it as the RunnerVersionTooOld
    // condition. Carrying a version tag alongside the digest
    // ("…:2.335.1@sha256:abc…") gives a verdict before the registry read lands
    // and wherever the registry is out of the AGC's reach.
    //
    // Omitting this field causes the AGC to use its operator-configured default.
    // The compile-time constant DefaultWorkerImage in
    // cmd/agc/internal/provisioner/provisioner.go supplies the baseline value
    // (currently the digest-pinned "ghcr.io/actions/actions-runner:2.339.1@sha256:…",
    // aligned with the ARC gha-runner-scale-set chart default). Its runner
    // version is the single source of truth in cmd/agc/names (RunnerVersion).
    // Operators override it via
    // the WORKER_IMAGE environment variable (set by the GMC on the AGC
    // Deployment); tenants can then override further per-RunnerGroup with this
    // field without affecting other groups.
    // +optional
    WorkerImage string `json:"workerImage,omitempty"`

    // MaxEvictionRetries is the maximum number of times the AGC will
    // automatically requeue a job after its worker pod is evicted (preemption
    // or OOM). On each eviction the AGC stops lock renewal — causing GitHub to
    // cancel the run — and then calls the GitHub rerun API to reschedule it.
    //
    // Set to 0 to disable automatic eviction retry entirely (useful for
    // GPU workloads where a failed job must be debugged before rerunning, or
    // for short CI jobs where a re-queue is cheaper to trigger manually).
    //
    // Retries are tracked per run ID and reset when the RunnerGroup is
    // reconciled. Once the budget is exhausted the eviction is logged and
    // the metric actions_gateway_eviction_retries_exhausted_total is
    // incremented but no further rerun attempt is made.
    //
    // Live on both acquisition tiers as of Q417. A RunnerGroup is always classic;
    // the same field on a ScaleSet-protocol RunnerSet is honored too, with the
    // eviction detected by the owning reconciler from the worker pod rather than
    // by a goroutine watching it. Each tier keeps its own budget per run, and a
    // RunnerSet keeps its in a ConfigMap that an AGC restart does not reset (Q1182).
    // See §4 Worker Pod Eviction and Auto-Retry.
    //
    // Defaults to 2 when omitted. This default is applied in-code by the AGC,
    // not via a CRD +kubebuilder:default marker.
    //
    // +optional
    // +kubebuilder:validation:Minimum=0
    // +kubebuilder:validation:Maximum=10
    MaxEvictionRetries *int32 `json:"maxEvictionRetries,omitempty"`

    // EvictionRetryDelay is how long the AGC waits after detecting a pod
    // eviction before calling the GitHub rerun API. A short delay avoids
    // hammering the API on thrashing workloads; the default of 5s is
    // sufficient for most cases.
    //
    // Accepts standard Go duration strings: "5s", "30s", "2m". Values below
    // "1s" are rejected at admission. Defaults to "5s" when omitted; this
    // default is applied in-code by the AGC, not via a CRD +kubebuilder:default
    // marker.
    //
    // +optional
    EvictionRetryDelay *metav1.Duration `json:"evictionRetryDelay,omitempty"`

    // MaxQuotaRetries controls how many times the AGC retries pod creation when
    // the namespace ResourceQuota is exhausted. Unlike eviction retry, the AGC
    // holds the job lock and retries in place — quota typically clears as other
    // jobs complete, so the acquired job is not lost. Once the budget is exhausted
    // the pod creation failure is returned and the job Secret is cleaned up.
    //
    // Set to 0 to disable quota retry entirely. When disabled, a quota-exceeded
    // error fails the provision call immediately without incrementing the
    // exhausted counter (disabled is a policy choice, not a budget failure).
    //
    // Defaults to 5 when omitted. This default is applied in-code by the AGC,
    // not via a CRD +kubebuilder:default marker.
    //
    // +optional
    // +kubebuilder:validation:Minimum=0
    // +kubebuilder:validation:Maximum=20
    MaxQuotaRetries *int32 `json:"maxQuotaRetries,omitempty"`

    // QuotaRetryDelay is the time to wait between pod creation retries when the
    // namespace ResourceQuota is exhausted. The default of 30s is chosen to give
    // a running job time to finish and free quota before the next attempt.
    //
    // Accepts standard Go duration strings: "30s", "1m". Values below "1s" are
    // rejected at admission. Defaults to "30s" when omitted; this default is
    // applied in-code by the AGC, not via a CRD +kubebuilder:default marker.
    //
    // +optional
    QuotaRetryDelay *metav1.Duration `json:"quotaRetryDelay,omitempty"`

    // CompletedPodTTL is how long a worker pod that has reached a terminal
    // phase (Succeeded, Failed, or Unknown) is retained before the AGC deletes
    // it. Retention gives operators a window to inspect the pod of a failed
    // job (`kubectl logs`/`describe`) before it disappears; terminal pods
    // consume no compute and no ResourceQuota. Set to "0s" to delete worker
    // pods immediately on completion.
    //
    // Accepts standard Go duration strings: "0s", "5m", "1h". Negative values
    // are rejected at admission. Defaults to "5m" when omitted.
    //
    // +optional
    CompletedPodTTL *metav1.Duration `json:"completedPodTTL,omitempty"`

    // PendingPodDeadline is the maximum time a worker pod may remain Pending
    // (measured from its creation) before the AGC deletes it, releasing the
    // concurrency-ceiling slot the stuck pod was holding. Pending pods get
    // stuck on unpullable images or unschedulable constraints; deleting one
    // resolves its session goroutine and frees the listener for the next job.
    // Each reap emits a WorkerPodStuckPending Warning Event on the
    // RunnerGroup. Raise this on clusters where legitimate scheduling can be
    // slow (e.g. autoscaled GPU node pools).
    //
    // Accepts standard Go duration strings: "10m", "1h". Values below "1s"
    // are rejected at admission. Defaults to "10m" when omitted.
    //
    // +optional
    PendingPodDeadline *metav1.Duration `json:"pendingPodDeadline,omitempty"`

    // MaxWorkerLifetime is the maximum time a worker pod may be active on its
    // node, applied as the pod's activeDeadlineSeconds. It is the backstop for
    // a worker whose job ended while the AGC was down: such a pod is
    // indistinguishable in cluster state from one running a long job, so no
    // AGC-side reconciliation can reclaim it and only a deadline stamped when
    // the pod is created bounds it. Because the KUBELET enforces
    // activeDeadlineSeconds, the cap holds even while the AGC is unavailable —
    // which is exactly the failure it exists for, and why a reaper-side
    // deadline would not do.
    //
    // Applies to BOTH acquisition tiers: the cap is stamped in buildPod, which
    // classic provision() and scale-set ProvisionScaleSetWorker share.
    //
    // A pod killed this way lands in Failed with reason DeadlineExceeded, is
    // reaped under reason "lifetime_exceeded", and emits a
    // WorkerPodLifetimeExceeded Warning Event. Jobs declaring a
    // `timeout-minutes` above the cap are killed mid-run, so raise it for a
    // group that legitimately runs longer.
    //
    // The default is 12h — 2x GitHub's own 360-minute default job timeout. The
    // job's real timeout is NOT available to derive from: no field on the
    // scale-set JobAssigned message carries it (measured, see
    // plan/archive/q438-worker-lifetime-deadline.md), so the cap is anchored to the
    // default every job gets rather than invented.
    //
    // An activeDeadlineSeconds set explicitly on spec.podTemplate takes
    // precedence and is never overwritten. Set to "0s" to disable the cap.
    // Negative values are rejected at admission. Defaults to "12h" when omitted.
    //
    // +optional
    MaxWorkerLifetime *metav1.Duration `json:"maxWorkerLifetime,omitempty"`

    // ScaleSetDrainTimeout is how long the controller keeps running the jobs left on a
    // scale set this runner set gives up, before it deletes that scale set at GitHub.
    // "0s" deletes without waiting. Defaults to "24h" when omitted.
    //
    // +optional
    ScaleSetDrainTimeout *metav1.Duration `json:"scaleSetDrainTimeout,omitempty"`

    // ScaleSetDrainTimeoutAction decides what happens to the jobs that have not started
    // by then: "Release" (the default) leaves them queued, and "Cancel" force-cancels
    // their whole workflow runs first.
    //
    // +optional
    // +kubebuilder:validation:Enum=Release;Cancel
    ScaleSetDrainTimeoutAction string `json:"scaleSetDrainTimeoutAction,omitempty"`
}

// WorkerPodTemplate is a corev1.PodTemplateSpec that defines the pod configuration
// for ephemeral worker pods. Using the standard Kubernetes type gives tenants full
// access to familiar pod fields — init containers, sidecars, volumes, volume mounts,
// security contexts, scheduling constraints, etc. — without requiring them to learn
// a custom schema. IDE completion, kubectl explain, and all standard Kubernetes
// tooling work against this field as normal.
//
// # Controller-enforced invariants
//
// A small set of fields are reserved by the AGC and overwritten unconditionally
// after merging the tenant template. Tenants must not set these fields; attempting
// to do so is rejected at admission by CRD CEL validation rules:
//
//   - spec.serviceAccountName          — always set to the AGC-managed worker SA
//   - spec.automountServiceAccountToken — always set to false
//   - spec.hostPID / spec.hostNetwork / spec.hostIPC — always false; these break the
//     pod isolation model the rest of the design depends on regardless of policy posture
//   - containers[name=runner].env entries for ACTIONS_RUNTIME_TOKEN, HTTP_PROXY,
//     HTTPS_PROXY, NO_PROXY — always injected by the AGC; tenant values are overwritten
//
// All other security constraints — privileged containers, hostPath volumes,
// capabilities, sysctls, allowed registries, etc. — are the responsibility of the
// cluster's admission policy engine (e.g. Kyverno, OPA Gatekeeper). The AGC does
// not duplicate general-purpose policy enforcement; it only guards the invariants
// it depends on for correct operation.
//
// # Merge order
//
// The AGC builds the worker pod by starting from the tenant's PodTemplateSpec and
// then overwriting the reserved fields listed above. Overwrites happen last so that
// no code path allows a tenant value to survive into the final pod spec.
type WorkerPodTemplate = corev1.PodTemplateSpec

type RunnerGroupStatus struct {
    // Conditions contains the current observed conditions of the runner group.
    // Known condition types: Ready, Degraded, RateLimited, RunnerVersionTooOld,
    // CredentialUnavailable, WorkerQuotaPressure, WorkerQuotaExceeded,
    // WorkersUnschedulable. The type and reason strings are exported as consts from
    // the AGC api package (cmd/agc/api/v1alpha1/conditions.go).
    //   CredentialUnavailable — abnormal-is-true (Q156); true when the AGC cannot
    //                         obtain a GitHub App installation token to manage the
    //                         group's agents (reason TokenUnavailable). Set before
    //                         the reconcile's early return so it is never stale, in
    //                         addition to the TokenUnavailable Event; cleared
    //                         (reason CredentialAvailable) once a token is obtained.
    //   WorkerQuotaPressure — advisory WARNING (Q82); true when worker pods
    //                         cannot scale to the configured ceiling (maxWorkers /
    //                         max priorityTier threshold) within the namespace
    //                         ResourceQuota headroom (hard − used).
    //   WorkerQuotaExceeded — advisory ERROR (Q82); true when the namespace
    //                         ResourceQuota cannot admit even one more worker pod.
    //                         Supersedes the warning. While it holds, the admission
    //                         gate withholds capacity on the same live headroom
    //                         check (#784), shown as
    //                         scaleset_capacity_withheld{reason="quota"} — so the
    //                         next job is left queued at GitHub rather than assigned
    //                         and then rejected at pod creation. Distinct from Q59's
    //                         configured-ceiling backpressure, which is normal
    //                         load-shedding to a sibling.
    //   WorkersUnschedulable — abnormal-is-true, impairing (Q157); true when worker
    //                         pods sit Pending past the scheduling grace (half
    //                         pendingPodDeadline) because the scheduler cannot place
    //                         them — PodScheduled=False/Unschedulable: no matching
    //                         node, affinity, or untolerated taints. Distinct from
    //                         the WorkerQuota ladder: a quota rejection blocks pod
    //                         admission so no pod exists, so the two never both fire
    //                         for one cause. Rolls up into the gateway's
    //                         RunnerGroupsDegraded; exported as the gauge
    //                         actions_gateway_workers_unschedulable.
    // The listType=map / listMapKey=type markers let server-side apply merge
    // conditions by type instead of treating the slice as atomic.
    //
    // +optional
    // +listType=map
    // +listMapKey=type
    Conditions []metav1.Condition `json:"conditions,omitempty"`

    // ActiveSessions is the number of currently open long-poll sessions
    // managed by this RunnerGroup.
    ActiveSessions int32 `json:"activeSessions"`

    // ActiveJobs is the number of worker pods currently in the Running phase
    // (a job is actively executing). Derived from the worker pod phase count
    // during each reconcile; updated on pod phase-change events. The v2
    // RunnerSet carries the same field. See also PendingJobs.
    // +optional
    ActiveJobs int32 `json:"activeJobs,omitempty"`

    // PendingJobs is the number of worker pods currently in the Pending phase
    // (a job has been acquired and a pod spawned, but the pod is not yet
    // running). A sustained non-zero count signals scheduling pressure —
    // check WorkersUnschedulable, events, and node/image constraints. Pods
    // that remain Pending past pendingPodDeadline are reaped by the
    // controller. The v2 RunnerSet carries the same field.
    // +optional
    PendingJobs int32 `json:"pendingJobs,omitempty"`

    ObservedGeneration int64 `json:"observedGeneration,omitempty"`
}
```

**Why `maxWorkerLifetime` defaults to 12 hours, and not lower.** The default strictly tightens a bound GitHub already imposes, since GitHub terminates a self-hosted job at 5 days regardless.
Going lower was considered and rejected: between 8 and 12 hours the affected job population is effectively identical, since both are far past the 6-hour default job timeout, so the extra aggression buys little while making a legitimate long job likelier to die on a default nobody chose.

---

## 3.2. GitHub App Credentials Secret Schema

The Secret referenced by `gitHubAppRef` must be of `type: Opaque` and contain the following keys:

| Key | Format | Required | Description |
| --- | --- | --- | --- |
| `appId` | Decimal integer string, e.g. `"123456"` | Yes | The GitHub App's numeric ID, visible on the App settings page. |
| `privateKey` | PEM-encoded PKCS#1 RSA private key | Yes | The private key downloaded from the App settings page. Must include the `-----BEGIN RSA PRIVATE KEY-----` header and footer. |
| `installationId` | Decimal integer string, e.g. `"78901234"` | Yes | The installation ID for the App's installation on the target organization or repository. Found in the webhook payload or via the GitHub API (`GET /app/installations`). |

No other keys are read.
Unknown keys are ignored.

A minimal example manifest:

```yaml
apiVersion: v1
kind: Secret
metadata:
  name: my-github-app
  namespace: team-a
type: Opaque
stringData:
  appId: "123456"
  installationId: "78901234"
  privateKey: |
    -----BEGIN RSA PRIVATE KEY-----
    MIIEowIBAAKCAQEA...
    -----END RSA PRIVATE KEY-----
```

The AGC uses these three values to generate short-lived GitHub App installation access tokens at session creation time.
The `privateKey` is used to sign a JWT asserting the App's identity using the RS256 algorithm; the JWT is then exchanged for an installation token scoped to the `installationId`.
Tokens are never written to disk and are refreshed in-memory before expiry.

**Secrets are treated as immutable.** Kubernetes does not deliver Secret updates to running Pods reliably or at a predictable time, making in-place rotation difficult to reason about and hard to test.
Instead, credential rotation is performed by creating a new Secret with the updated values and updating `gitHubAppRef.Name` in the `ActionsGateway` CR to reference it.
The GMC detects the changed reference during reconciliation and rolls the AGC Deployment to a new Pod mounted with the new Secret.
The old Secret can be deleted once the new Pod is healthy.
This pattern makes rotation observable (it is a normal Deployment rollout), testable (assert the new Pod references the new Secret by name), and safe to automate.

---

## 3.3. Re-implemented Broker API Endpoints

> **Common pitfall — the two-URL model.** GitHub's broker protocol uses two distinct base URLs and it is easy to conflate them in client code.
> **`broker_url`** is static for a given runner registration and is used by `POST /sessions` and `GET /message`.
> **`run_service_url`** is dynamic, extracted from each `GetMessage` response body, and is the base for that job's `POST /acquirejob` and `POST /renewjob` calls.
> The run service URL differs per job and must not be cached globally — caching it across jobs is the most common cause of mysterious 404s in custom broker clients.

These endpoints are called by each AGC instance.
The GMC has no direct relationship with this API.

| HTTP Method | Target Path | Handled By | Purpose |
| --- | --- | --- | --- |
| **POST** | `{broker_url}/sessions` | AGC Goroutine | Registers a virtual runner and obtains a `sessionId`. Rejected with `400 Bad Request` if the runner version in the request body is below GitHub's enforced minimum. |
| **GET** | `{broker_url}/message?sessionId={id}` | AGC Goroutine | Opens a 50-second long-poll connection. Returns `202 Accepted` with empty body when no job is queued; returns a `RunnerJobRequest` message when a job is available. |
| **POST** | `{run_service_url}/acquirejob` | AGC Goroutine | Claims the job within the 2-minute delivery window. Must be called before pod creation. On success returns the full job instructions payload; `planId` is in both the `x-plan-id` response header (primary) and `.plan.planId` in the body (fallback). |
| **POST** | `{run_service_url}/renewjob` | AGC per-job background goroutine | Renews the job lock every 60 seconds. Each renewal extends the lock by ~10 minutes. Must run continuously from after `acquirejob` until the job completes or is cancelled — failure to renew causes GitHub to cancel the job. **Auth:** present the job-scoped token from the `acquirejob` response (the `SystemVssConnection` endpoint's `AccessToken`), NOT the broker session token — the run service rejects the session token here with 401 "Not authorized for this job" even though it accepted it to claim the job (Q247). |
| **POST** | `{run_service_url}/completejob` | Worker pod runner binary; AGC Goroutine (fan-out completion only) | Reports a job's terminal result (`planId`, `jobId`, `result`). Normally called by the worker pod's runner binary for the job it ran. The AGC calls it directly **only** to reconcile a fanned-out job's deduped sibling deliveries (Q260 Option A): when the winner's job finishes it fans a `completejob` out to **each** deduped sibling delivery — keyed on that sibling's own `jobId`, with the winner's pod-phase-proxy `result` (Failed pod → `failed`, else `succeeded`) — so GitHub does not cancel the job at its ~15-minute unstarted-job timeout; a late redelivery within the linger window is resolved with the same recorded result. **Auth:** job-scoped token, same as `renewjob`. **On by default (`AGC_FANOUT_COMPLETION`):** the re-route #5 dogfood experiment (2026-07-04) live-confirmed the run service's completion is per-delivery, not plan-ID-scoped — `completejob` on a sibling's own `jobId` resolves only that assignment (returns OK) and the winner's own delivery still carries the real workflow result, so previously-wedged concurrent jobs concluded green. Opt out with `AGC_FANOUT_COMPLETION=false`. See [`docs/plan/q260-fanout-completion-reconciliation.md`](../plan/archive/q260-fanout-completion-reconciliation.md). |
| **POST** | `{broker_url}/acknowledge` | AGC Goroutine | Post-dispatch telemetry notification to the broker (`AcknowledgeRunnerRequestAsync` in the official runner source). Confirmed in Milestone 1 (Investigation A) as **not required for correct job delivery** — `acquirejob` alone is the atomic claim. The v2 broker host does not expose the v1 VSTS delete-message endpoint; the correct v2 path is `POST {brokerURL}acknowledge?sessionId={sessionId}` with body `{"runnerRequestId": "…"}`. Callers MAY skip this call; it has no effect on job delivery semantics. |

**Retry policy for `GET /message`:** Based on `MessageListener.cs` in the official runner source, the AGC session goroutine should implement a two-tier random backoff on errors: up to 5 consecutive errors use [15s, 30s] jitter; beyond 5 errors the window widens to [30s, 60s].
After 50 consecutive empty-body (202) responses within 30 minutes, apply the same [15s, 30s] backoff as a server-anomaly guard.
**Non-retriable errors** (surface as a `RunnerGroup` status Condition, do not retry in a tight loop): session not found, pool not found, unauthorized, access denied.
**Special case:** a session-expired error should trigger session recreation before resuming the poll loop.

**Session reuse after `acquirejob`.** Confirmed in Milestone 1 (Investigation C): a goroutine may call `GET /message` again on the same `sessionId` immediately after a successful `acquirejob` — the session remains live and returns `202` without error.
The AGC does not need a delete→create cycle between jobs.

**A fanned-out job concludes only when every acquired delivery is resolved with a consistent, real terminal result**, the invariant observed live in re-route #4.
An acquired sibling delivery that is never resolved keeps the job open, and at the unstarted-job timeout GitHub cancels it.
A `skipped` resolution acknowledges the assignment but contributes no conclusion, so a job any delivery resolved as skipped never goes green: it stays `in_progress` indefinitely, which is what the live run with fan-out completion turned on showed.
The test broker in `broker/brokertest` models exactly this.

**One active session per registered runner agent.** `POST /sessions` returns `409 Conflict` if the supplied `agentId` already has an active session (confirmed in Milestone 1, Investigation D).
The AGC must assign a distinct pre-registered agent to each concurrent listener goroutine.
Agent provisioning (runner registration) is a RunnerGroup setup concern, not a per-session concern — see [§2.2](02-architecture.md#22-tier-2--actions-gateway-controller-agc) for the agent pool model.

### The scale-set protocol's credentials

The scale-set tier speaks GitHub's runner-scale-set message-queue protocol, the one modern Actions Runner Controller (ARC) uses, through GAG's own client in `scaleset/`.
That protocol leaves the public REST API after two bootstrap hops:

1. **Registration token.** `POST {api}/orgs|repos/…/actions/runners/registration-token`, with a GitHub App installation token, returns a short-lived registration token.
2. **Admin connection.** `POST {api}/actions/runner-registration`, with the nonstandard header `Authorization: RemoteAuth <registration token>`, returns the Actions Service tenant URL, discovered at runtime, and an admin JWT.

Everything after that targets the Actions Service with `api-version=6.0-preview`: most calls carry the admin JWT, and the message queue takes its own token (below).
Five credentials are in play:

| Credential | Minted by | Authorizes |
|---|---|---|
| App installation token | The GitHub App | The registration-token call, and deleting a runner record through the REST runners API |
| Registration token | The registration-token call | The `RemoteAuth` runner-registration hop |
| Admin JWT | The runner-registration hop | Scale-set create, read, update and delete, sessions, and `generatejitconfig`. Its stated TTL is about an hour, but it was observed live to expire within about 17 minutes, so the client refreshes it about 60 seconds before expiry |
| Queue access token | Session create or refresh | The queue long-poll **and** `acquirejobs`, which the admin JWT does not; refreshed with a session `PATCH` on a 401 from the queue |
| JIT config | `generatejitconfig`, once per job | The worker pod's own runner session |

**The runner records `generatejitconfig` pre-registers are ordinary runner records.** They are visible and deletable through the REST runners API, the endpoint operators use to prune offline runners, with the installation token rather than the admin JWT.
The AGC relies on that to delete a record a reaped, never-started worker left behind: the record holds the deterministic `<scaleSet>-<jobID>` name offline, so every re-provision of the same job would otherwise answer 409 at `generatejitconfig`, stranding the job until the AGC restarted.
A record still running a job cannot be deleted (422), and the AGC keeps it.

---

## 3.4. Broker Payload Blueprints (Go Structs)

The AGC uses the following request and response shapes.
The `GetMessage` response body contains the `run_service_url` and `runner_request_id` needed for the subsequent `acquirejob` and `renewjob` calls — these values must be extracted and used per-job, not cached globally.

```go
// TaskAgentMessage is the response body from GET {broker_url}/message.
type TaskAgentMessage struct {
    MessageID   int64  `json:"messageId"`
    MessageType string `json:"messageType"` // "RunnerJobRequest" when a job is available
    Body        string `json:"body"`        // JSON string containing RunnerJobRequestBody
}

// RunnerJobRequestBody is the parsed content of TaskAgentMessage.Body.
type RunnerJobRequestBody struct {
    RunnerRequestID string `json:"runner_request_id"` // used as jobMessageId in AcquireJob
    RunServiceURL   string `json:"run_service_url"`   // base URL for acquirejob and renewjob
    BillingOwnerID  string `json:"billing_owner_id"`
}

// JobAcquisitionRequest is the request body for POST {run_service_url}/acquirejob.
type JobAcquisitionRequest struct {
    JobMessageID   string `json:"jobMessageId"`  // = RunnerJobRequestBody.RunnerRequestID
    RunnerOS       string `json:"runnerOS"`      // e.g. "Linux"
    BillingOwnerID string `json:"billingOwnerId"`
}

// ServiceEndpoint is one entry in AcquireJobResponse.Resources.Endpoints. The
// SystemVssConnection endpoint's AccessToken authorization parameter is the
// job-scoped bearer token used to renew this job's lock (see RenewJobRequest).
type ServiceEndpoint struct {
    Name          string `json:"name"` // e.g. "SystemVssConnection"
    URL           string `json:"url"`
    Authorization struct {
        Scheme     string            `json:"scheme"`
        Parameters map[string]string `json:"parameters"` // ["AccessToken"] holds the token
    } `json:"authorization"`
}

// AcquireJobResponse is the response from POST {run_service_url}/acquirejob.
// The full body contains all job instructions forwarded opaquely to the Runner.Worker.
// The AGC extracts planId for lock renewal and the job-scoped token that authorizes
// it (JobAuthToken, the SystemVssConnection AccessToken); everything else is passed
// through. planId is returned in two places: prefer the x-plan-id response header;
// fall back to .plan.planId in the body if the header is absent.
type AcquireJobResponse struct {
    Plan struct {
        PlanID string `json:"planId"`
    } `json:"plan"`
    // Resources.Endpoints carries the job's service endpoints. The SystemVssConnection
    // endpoint's AccessToken authorization parameter is the job-scoped bearer token
    // that renewjob (below) must present — see the RenewJob auth note. JobAuthToken()
    // is a helper that finds that endpoint and returns its AccessToken.
    Resources struct {
        Endpoints []ServiceEndpoint `json:"endpoints"`
    } `json:"resources"`
    // Remainder of the body is the complete job instructions payload forwarded to the worker.
}

// RenewJobRequest is the request body for POST {run_service_url}/renewjob.
// Must be called every 60 seconds after acquirejob succeeds.
//
// Auth: the renewal is authorized with the job-scoped token from the acquirejob
// response (AcquireJobResponse.JobAuthToken — the SystemVssConnection AccessToken),
// carried in the Authorization header, NOT with the broker session token. The run
// service accepts the session token to *claim* a job but rejects it for *renewing*
// that job's lock with 401 "Not authorized for this job", so on a job that outlives
// the initial ~10-minute lock TTL the lock never renews and GitHub recycles the job
// at exactly the TTL boundary (Q247). This mirrors the runner, which renews via a
// RunServer connection built from the message's SystemVssConnection endpoint
// (VssUtil.GetVssCredential), not the listener OAuth token.
type RenewJobRequest struct {
    // PlanID comes from the acquirejob response. Prefer the x-plan-id response header;
    // fall back to AcquireJobResponse.Plan.PlanID if the header is absent.
    PlanID string `json:"planId"`
    JobID  string `json:"jobId"` // = RunnerJobRequestBody.RunnerRequestID
    // AuthToken is the job-scoped bearer token (JobAuthToken). Carried in the
    // Authorization header, never serialized into the body.
    AuthToken string `json:"-"`
}

// RenewJobResponse is returned by POST {run_service_url}/renewjob.
type RenewJobResponse struct {
    LockedUntil time.Time `json:"lockedUntil"` // typically ~10 minutes from now
}
```

### The worker wrapper's hand-off to `Runner.Worker`

On the classic tier the AGC has already acquired the job, so the worker pod hands its payload straight to `Runner.Worker`.
Its entrypoint wrapper, `cmd/worker`, bridges the Kubernetes Secret the provisioner stages into the anonymous-pipe interface `Runner.Worker` expects.
On the scale-set tier there is no payload, and the same wrapper runs the full runner with `run.sh --jitconfig` instead.
The classic hand-off:

1. Read the job payload from the mounted Secret directory (`PAYLOAD_SECRET_PATH`, default `/run/secrets/job-payload`).
2. Write the runner configuration files (`.runner`, `.credentials`, `.credentials_rsaparams`) from the Secret's `jitconfig` key into the runner's home directory (`RUNNER_HOME_DIR`, default `/home/runner`), where `Runner.Worker` reads them at startup.
3. Create two OS anonymous pipes, not FIFOs, passed as inherited file descriptors: fd 3 carries wrapper to worker, and fd 4 worker to wrapper.
4. Start `Runner.Worker spawnclient 3 4`.
   In actions/runner v2.327.1 (`src/Runner.Worker/Program.cs`) it requires exactly those three arguments, the pipe-in read descriptor then the pipe-out write descriptor.
5. Write the job payload to pipe-in as a `NewJobRequest` message, concurrently, since the write blocks until `Runner.Worker` reads it, and drain pipe-out so the worker never blocks on its writes.
6. Relay `Runner.Worker`'s stdout and stderr, relay termination signals the other way, and translate its exit code, which is 100 on success.

The message is `ProcessChannel`'s wire format (`src/Runner.Common/ProcessChannel.cs` and `StreamString.cs` in the runner source):

```text
[4 bytes LE] MessageType (1 = NewJobRequest)
[4 bytes LE] byte length of the body, encoded as UTF-16LE
[N bytes]    the job payload JSON, encoded as UTF-16LE
```

On Linux, .NET's `AnonymousPipeClientStream` opens each pipe by the integer descriptor number it is passed as a string, and Go's `ExtraFiles` maps index 0 to fd 3 and index 1 to fd 4 in the child, which is why those numbers are fixed.

---

## 3.5. GitHub API Rate Limit Budget

Each GitHub App installation receives **15,000 requests per hour** against the broker and run service endpoints combined.
The AGC's per-session and per-job request mix produces a predictable steady-state load that operators should size against this budget.

**Per-session steady-state cost** (one idle long-polling goroutine, no active job):

* `GET /message` — 50s long-poll, returns 202 on empty.
  At maximum density an idle session issues ~72 requests/hour against the broker.

**Per-active-job steady-state cost** (one goroutine with a running job):

* `POST /renewjob` — every 60s for the duration of the job, so ~60 requests/hour while the job runs.
* One-shot calls (`POST /sessions` once per session create, `POST /acquirejob` once per job) are negligible against the hourly budget.
  `POST /acknowledge` is confirmed optional (Investigation A) and is not counted.

**Per-withholding-set cost** (a scale set advertising `0` capacity, Q960):

* `PATCH` session refresh, every 5 minutes while the set advertises no capacity, so ~12 requests/hour.
  It exists because such a set is delivered nothing and a 202 carries no statistics, so `actions_gateway_scaleset_jobs_available` would otherwise hold the reading it took at session open.
  Only a set advertising zero pays this rate: one with a free slot reads the same statistics off the work GitHub delivers it.
  The interval is paced off the last reading rather than a clock of its own, so a set the once-a-minute assignment check (Q553) is already refreshing adds nothing on top.
  Five minutes rather than one: a minute would cost 60 requests an hour, comparable to the ~72 an idle session spends long-polling, to resolve a queue backing up, which is a minutes-scale state that no alert samples faster than every five minutes.

**Per-idle-set cost** (a scale set with a free slot that is delivered nothing, Q1344):

* `PATCH` session refresh, every 15 minutes, so ~4 requests/hour.
  The queue of a deleted scale set goes on answering 202, so this refresh is what shows the listener that its scale set is gone.
  It shares the pacing above: any reading of the statistics restarts the wait.

**Steady-state ceiling.** A reasonable safe target is **≤ 250 concurrent sessions per installation**, leaving headroom for bursts:

```
  250 sessions × 72 message-polls/hr   = 18,000  -- already exceeds 15K alone
  250 withholding × 12 refreshes/hr    =  3,000  -- only while every set advertises zero
  250 idle × 4 refreshes/hr            =  1,000  -- only while every set has a free slot and no work
```

In practice the empty-message poll budget dominates everything else.
Tenants who need to operate at higher session counts MUST shard across multiple GitHub App installations (one installation per `ActionsGateway` CR, multiple CRs in separate namespaces).
Multi-installation per single AGC is explicitly out of scope for v1.

**429 handling.** On a `429 Too Many Requests` response, the AGC honors the `Retry-After` header (or falls back to exponential backoff capped at 5 minutes), increments `actions_gateway_message_poll_errors_total{reason="rate_limited"}`, and surfaces a `RateLimited=True` condition (reason `SustainedRateLimit`) on the affected `RunnerGroup` once the 429s persist past 10 minutes, so operators see the saturation in `kubectl describe runnergroup` without scraping logs.
Sustained rate-limited state (more than 10 minutes) should page on-call.
The first successful poll after the budget recovers clears it to `RateLimited=False` (reason `PollingHealthy`) — the condition does not require an AGC restart to reset (Q332).
The scale-set acquisition tier handles a 429 the same way — same counter and label, same condition on the owning `RunnerSet` — so the query an operator writes does not depend on which tier a tenant is on (Q446).

**Capacity planning corollary.** The 250-session ceiling combines with the per-AGC memory budget ([Appendix A](appendix-a-capacity-slos.md)) to determine when to add a second `RunnerGroup` (same installation, more goroutines within budget) vs. a second `ActionsGateway` CR (separate installation, separate budget).

---

← [Core Architecture](02-architecture.md) | [Back to index](README.md) | Next: [Operational Flows →](04-operational-flows.md)
