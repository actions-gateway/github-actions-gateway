package v2

import (
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// ActionsGatewaySpec is the desired state of a v2 ActionsGateway: the GitHub
// identity plus the AGC control plane only. Egress proxies are standalone
// EgressProxy objects and runner pools are explicit RunnerSet objects, so neither
// appears in this spec (§H.4).
// Multiple ActionsGateways are permitted per namespace in v2 (the singleton rule is
// dropped); the multi-gateway controller behavior lands in M3b.
//
// The Pod Security Admission level is NOT a field here. Pod Security Admission is a
// namespace-scoped control in Kubernetes, so a per-gateway field would let two
// gateways in one namespace fight over the single namespace PSA label. The profile
// lives on the namespace itself — the operator sets the
// actions-gateway.com/security-profile label on the tenant namespace and the GMC
// stamps the PSA labels from it (GMC-guarded, §H.16 #7). See
// docs/operations/security-operations.md.
type ActionsGatewaySpec struct {
	// Credentials configures how this gateway authenticates to GitHub. It is a
	// discriminated union keyed by credentials.type: exactly the member the discriminator
	// names is set (GitHubApp, or WorkloadIdentity, the additive second member).
	// v2 nests the credential under this explicit-discriminator parent before the
	// v2beta1 freeze so adding an auth method never reshapes the spec again
	// (§H.15).
	Credentials GitHubCredentials `json:"credentials"`

	// GitHubURL is the GitHub organization, enterprise, or repository URL this
	// gateway's runners register against (e.g. "https://github.com/my-org"). It is
	// immutable: rebinding a running gateway's GitHub org is a footgun, so v2 freezes
	// it via a CEL transition rule (§H.15). Casing follows the v2 convention —
	// "github" is one lowercased word, the trailing initialism stays uppercase.
	//
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=2048
	// +kubebuilder:validation:Pattern=`^https://`
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="githubURL is immutable; create a new ActionsGateway to bind a different GitHub org/enterprise/repo"
	GitHubURL string `json:"githubURL"`

	// GitHubCABundleRef names a ConfigMap in this namespace holding, under the key
	// "ca.crt", a PEM certificate bundle to trust when reaching githubURL. Set it when
	// a GitHub Enterprise Server appliance is fronted by a private or internal
	// certificate authority: the AGC and its worker pods otherwise trust the system
	// roots (plus the egress proxy's own CA) and the TLS handshake fails.
	//
	// The bundle is additive — the system roots stay trusted — so a gateway that also
	// reaches public hosts is unaffected. Certificates are public material, which is
	// why the carrier is a ConfigMap rather than a Secret.
	//
	// Resolved at runtime, not at admission (§H.7): a ref naming a ConfigMap that is
	// missing, or whose ca.crt holds no parseable certificate, fails the gateway closed
	// (Degraded, reason CABundleNotFound / CABundleInvalid) until it resolves.
	//
	// Unset (the default) trusts the system roots only. It does not affect egress
	// reachability — a GHES appliance's address space must still be allowed by the
	// egress policy (see the GitHubEgressIncomplete condition).
	//
	// +optional
	GitHubCABundleRef *LocalConfigMapReference `json:"githubCABundleRef,omitempty"`

	// DefaultProxyRef names an EgressProxy used for AGC control-plane egress and
	// inherited by RunnerSets under this gateway that do not set their own proxyRef.
	// Optional: unset means the control plane egresses directly (subject to
	// NetworkPolicy). Same-namespace unless the target EgressProxy grants
	// cross-namespace use (§H.4, §H.9).
	//
	// +optional
	DefaultProxyRef *ProxyObjectRef `json:"defaultProxyRef,omitempty"`

	// ProxyFailureAttribution opts this gateway's namespace into the egress proxy
	// recording which job a CONNECT failure came from. Disabled (the default) opts
	// nothing in.
	//
	// PerJob takes effect only on a pool whose EgressProxy.spec.failureAttribution is
	// PerConsumerPort; either side alone attributes nothing. The opt-in is per
	// namespace: once any gateway in a namespace sets PerJob, that namespace gets its
	// own port on each attributing pool it uses, and the workers of every gateway
	// in it that uses such a pool move to that port at their next job, once the
	// pool has rolled; nothing restarts. The AGC's own traffic stays on the shared
	// port. The AGC then reads its namespace's failures from the pool and keeps
	// only those from its own worker pods. Each policy denial it attributes is
	// recorded as a Warning Event, reason EgressDestinationDenied, on the worker's
	// RunnerSet in this namespace, naming the blocked host; it is recorded once per
	// job and destination, for at most eight destinations a job. That Event is why
	// this is a separate switch from the pool's. Design:
	// docs/design/05-security.md, "Proxy failure attribution".
	//
	// The AGC does not retry a job, or withhold a retry, on these records, so
	// enabling this moves the namespace's workers onto their port, counts their
	// failures, and reports their denials.
	//
	// +optional
	// +kubebuilder:validation:Enum=Disabled;PerJob
	// +kubebuilder:default=Disabled
	ProxyFailureAttribution string `json:"proxyFailureAttribution,omitempty"`

	// DefaultTemplateRef names a RunnerTemplate (default) or ClusterRunnerTemplate
	// (set kind: ClusterRunnerTemplate) inherited as the worker pod shape by RunnerSets
	// under this gateway that set no spec.templateRef of their own. Optional: it
	// is the second rung of the template-resolution chain — an unset RunnerSet templateRef
	// resolves rs.templateRef → this defaultTemplateRef → the single cluster-default
	// ClusterRunnerTemplate → fail-closed TemplateNotFound (§H.4). Resolved at runtime in
	// the gateway's own namespace (for a RunnerTemplate); a ClusterRunnerTemplate referent
	// is cluster-scoped. A defaultTemplateRef that names a *missing* template fails the
	// inheriting set closed (TemplateNotFound), exactly like an explicit templateRef.
	//
	// +optional
	DefaultTemplateRef *ObjectRef `json:"defaultTemplateRef,omitempty"`

	// DefaultRunnerGroup names the GitHub runner group inherited by RunnerSets under
	// this gateway that set no spec.runnerGroup of their own. This is GitHub's own
	// grouping, not a Kubernetes object. Optional: unset on both objects leaves the
	// scale set in GitHub's default group.
	//
	// This is where a tenant's GitHub-side boundary is declared once. The runner group
	// decides which repositories may target the tenant's runners, so a gateway whose
	// sets all land in the default group is reachable by every repository that group
	// admits, typically the whole organization. Resolved at runtime and fail-closed
	// per set, exactly like an explicit spec.runnerGroup.
	//
	// GAG does not create runner groups or manage their repository access: the
	// platform admin pre-creates the group at GitHub and scopes it to the tenant's
	// repositories. See docs/operations/tenant-onboarding.md.
	//
	// +optional
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=255
	DefaultRunnerGroup string `json:"defaultRunnerGroup,omitempty"`

	// AGCResources tunes the CPU/memory requests and limits stamped on this
	// gateway's AGC control-plane container. It is an additive, per-key
	// override of the platform default — the documented Appendix A sizing of
	// requests {cpu: 500m, memory: 2Gi}, limits {cpu: 2, memory: 4Gi}. The GMC
	// starts from that default and overlays only the request/limit keys set
	// here, so a value that sets just one knob keeps the sensible default for
	// the others. Unset ⇒ the platform default unchanged. Changing it is a
	// rolling restart of the AGC, not a hot reload.
	//
	// Tune cautiously: the AGC is a single pod holding all listener-goroutine
	// state in memory. A memory limit below the AGC's working set OOMKills the
	// control plane, and a request larger than any node (or the namespace
	// ResourceQuota) leaves the AGC pod unschedulable (Pending). See
	// docs/operations/tenant-onboarding.md and
	// docs/design/appendix-e-capacity-planning.md for sizing guidance and the
	// recommended floor.
	//
	// +optional
	AGCResources *corev1.ResourceRequirements `json:"agcResources,omitempty"`

	// AGCAutoscaling opts this gateway's AGC control-plane pod into managed vertical
	// right-sizing: the GMC stamps a VerticalPodAutoscaler next to the AGC
	// Deployment so the autoscaler observes actual usage and sizes the container's
	// resource *requests* for it. Unset (the default) ⇒ no VerticalPodAutoscaler is
	// created and any one the GMC previously stamped is deleted, so the opt-in is
	// off by default and fully reversible.
	//
	// It composes with — it does not replace — agcResources. See
	// AGCVerticalAutoscaling for the precedence rules and the behavior when the
	// VerticalPodAutoscaler CRD is not installed in the cluster.
	//
	// +optional
	AGCAutoscaling *AGCVerticalAutoscaling `json:"agcAutoscaling,omitempty"`

	// LogLevel controls the log verbosity of this tenant's AGC. Allowed values: info
	// (default), debug. Changing it is a rolling restart of the AGC, not a hot
	// reload. Use debug only for a bug repro.
	//
	// +optional
	// +kubebuilder:validation:Enum=info;debug
	// +kubebuilder:default=info
	LogLevel string `json:"logLevel,omitempty"`

	// AuditLogging selects the worker-address audit record this tenant's AGC writes
	// to its log stream. Off (the default) writes none. WorkerAddresses writes one
	// structured line when a worker pod's address is first observed and one when
	// the pod goes away, each carrying the pod's namespace, its address, and the
	// GitHub run ID and repository of the job it runs.
	//
	// Its only purpose is to make the proxy's per-connection audit record
	// attributable. That record names a destination and, under
	// EgressProxy.spec.auditLogging: ConnectionsWithSource, a source address; this
	// one says which tenant and which job held that address, and names no
	// destination itself. Neither is a movement log alone, the join of the two is,
	// so each half is opted into separately and both default off. Enabling this
	// without the proxy half records addresses nothing ever asks about.
	//
	// It is written at info, so it never depends on logLevel: debug, and debug adds
	// no field to it. Two lines per worker pod, which is why it is opt-in rather
	// than a widening of the per-pod lines the AGC already writes at debug.
	//
	// Changing it is a rolling restart of the AGC, not a hot reload, the same as
	// logLevel.
	//
	// +optional
	// +kubebuilder:validation:Enum=Off;WorkerAddresses
	// +kubebuilder:default=Off
	AuditLogging string `json:"auditLogging,omitempty"`

	// OOMRetryPolicy selects how this tenant's AGC retries a runner killed for
	// memory. An out-of-memory reporter writes the limit that ran out on the
	// worker pod, as the reason of a condition of type
	// oom.actions-gateway.com/<container>. The reporter is its own chart, which
	// the gateway's does not install. Under either value the AGC copies that
	// reason, where there is one, into the failed job's record and its
	// PlatformFaultOnFailedJob Event.
	//
	// Auto, the default, is UseReportedLimit where the reporter guards this
	// namespace's conditions, and AssumeContainerLimit everywhere else. The
	// guard is a ValidatingAdmissionPolicyBinding labelled
	// oom.actions-gateway.com/condition-guard=true that denies, and whose
	// namespaceSelector selects this namespace, so no one but the reporter can
	// write the condition the AGC trusts. The value Auto resolved to is
	// status.oomRetryPolicy, and installing, upgrading or removing the reporter
	// re-resolves it.
	//
	// AssumeContainerLimit handles every kill as though the
	// runner's own limit ran out, and retries it with a higher limit on the
	// runner's container. That cannot help where the pod's limit, the limit the
	// node's pods share, or the node itself ran out, which it leaves as it was.
	//
	// UseReportedLimit handles each kill by the limit the condition names. After
	// a runner's pod ends, the AGC waits up to 30 seconds for the runner's
	// condition to name a limit, and then:
	//
	// PodLimit, PodsLimit, SliceLimit, NodeLimit or AbovePodsLimit: the pod's own
	// limit ran out, or memory above the pod did: the pods' shared limit, a
	// cgroup's limit above the pods, the node's memory as a whole, or memory
	// above the pods the reporter could not place. No limit is raised and no automatic re-run is requested.
	// An EvictionRerunWithheld Event says which limit ran out, and
	// actions_gateway_eviction_rerun_withheld_total counts the kill with
	// reason="above_container".
	//
	// ContainerLimit: handled as under AssumeContainerLimit, except that its
	// Event names the limit.
	//
	// Unknown, a reason read from the kernel log alone, or no limit named within
	// 30 seconds: handled as under AssumeContainerLimit.
	//
	// No value needs the reporter. Without one, there is no reason to copy, and
	// UseReportedLimit handles each kill as AssumeContainerLimit does, up to 30
	// seconds later.
	//
	// Set UseReportedLimit by hand only where the reporter is installed and every
	// writer of pod status in this namespace is trusted. Without the guard,
	// whoever can write a pod's status can write the condition, and under
	// UseReportedLimit a forged reason above the container withholds a re-run the
	// job would otherwise get.
	//
	// A change in the value in effect is a rolling restart of the AGC.
	//
	// +optional
	// +kubebuilder:validation:Enum=Auto;AssumeContainerLimit;UseReportedLimit
	// +kubebuilder:default=Auto
	OOMRetryPolicy string `json:"oomRetryPolicy,omitempty"`

	// Tracing configures opt-in OpenTelemetry distributed tracing for this tenant's
	// AGC. Tracing stays off unless tracing.endpoint is set.
	//
	// +optional
	Tracing TracingConfig `json:"tracing,omitempty"`

	// Scheduling places this gateway's AGC control-plane pod on specific nodes — for
	// example onto the same tenant node pool as the proxy pool, or onto a
	// control-plane pool distinct from where workers run. Unlike the
	// EgressProxy, the AGC pod carries no built-in spread, so the block applies
	// verbatim, plus the worker separation term PodScheduling describes.
	//
	// +optional
	Scheduling *PodScheduling `json:"scheduling,omitempty"`

	// ClusterCapacity states facts about the cluster this gateway runs in that the
	// AGC cannot safely determine for itself. It is platform-operator
	// knowledge, not tenant knowledge, which is why it lives here rather than on the
	// RunnerSets that consume it.
	//
	// +optional
	ClusterCapacity *ClusterCapacity `json:"clusterCapacity,omitempty"`
}

// Node-autoscaler presence, selectable via ClusterCapacity.NodeAutoscaling.
const (
	// NodeAutoscalingPresent is the default: something in this cluster may add nodes
	// in response to an unschedulable pod — cluster-autoscaler, Karpenter, GKE/EKS/AKS
	// node autoscaling, OpenShift MachineAutoscaler, or a commercial optimizer.
	//
	// It is the default because it is the safe direction, not the common one: under
	// Present, an intake gate refuses jobs only on an explicit autoscaler declination,
	// so a wrong answer here can only ever under-gate (today's behavior). Under Absent
	// it gates on the scheduler's verdict alone, so a wrong answer there refuses jobs a
	// cluster was about to grow for.
	NodeAutoscalingPresent = "Present"
	// NodeAutoscalingAbsent asserts that NOTHING will add a node to this cluster: a
	// fixed-size or on-prem cluster with a contracted node count and no autoscaler.
	//
	// This is an assertion about the node contract, and only the platform operator can
	// make it. The AGC never infers it: an autoscaler is legitimately silent during
	// backoff, during a cooldown after a failed scale-up, or for a pod it filters out
	// of its evaluation, so "no autoscaler events have appeared" is absence of evidence
	// rather than evidence of absence — and reading it as the latter would starve a
	// tenant (docs/design/appendix-d-alternatives-considered.md §D.8).
	NodeAutoscalingAbsent = "Absent"
)

// ClusterCapacity carries the cluster-level facts a capacity decision depends on.
// Today that is one fact — whether a node autoscaler runs — with room for the
// ProvisioningRequest API's availability to join it when the capacity gate's
// reserved Probe/Provision modes ship.
//
// The block exists because these are properties of the CLUSTER, identical for every
// RunnerSet in it, and known to whoever owns the nodes. Asking each RunnerSet to
// assert them would ask tenants to speak for infrastructure they may not own, and
// would let two sets in one cluster disagree about a fact that has one answer.
type ClusterCapacity struct {
	// NodeAutoscaling states whether anything in this cluster adds nodes in response
	// to unschedulable pods; see the NodeAutoscaling* constants. It selects which
	// signal an opted-in RunnerSet capacity gate may trust, because an unschedulable
	// pod means opposite things depending on the answer: where a node may still
	// arrive, that pod is a REQUEST and only the autoscaler's own declination proves
	// nothing is coming; where none can, the pod is pure waste and the scheduler's
	// verdict is enough.
	//
	// +kubebuilder:default=Present
	// +kubebuilder:validation:Enum=Present;Absent
	// +optional
	NodeAutoscaling string `json:"nodeAutoscaling,omitempty"`
}

// VPAUpdateMode selects how a managed VerticalPodAutoscaler actuates its
// recommendation. It is the subset of the upstream autoscaling.k8s.io updateMode
// values this API exposes.
//
// The upstream value Auto is deliberately NOT offered: it is an alias whose actuation
// mechanism is version-dependent (today it evicts like Recreate; in-place resize is
// still alpha upstream), so a gateway pinned to Auto would silently change restart
// behavior on a VPA upgrade. Naming Recreate makes the eviction explicit.
//
// +kubebuilder:validation:Enum=Off;Initial;Recreate
type VPAUpdateMode string

const (
	// VPAUpdateModeOff is recommendation-only: the VerticalPodAutoscaler observes the
	// AGC and publishes a recommendation in its own status, but never mutates a pod.
	// It is the default for agcAutoscaling so that opting in is observable before it
	// is disruptive — nothing about the running AGC changes.
	VPAUpdateModeOff VPAUpdateMode = "Off"
	// VPAUpdateModeInitial applies the recommendation only at pod creation. A running
	// AGC pod is never evicted by the autoscaler; it picks up a new size the next time
	// it restarts for another reason (image change, node drain, spec edit).
	VPAUpdateModeInitial VPAUpdateMode = "Initial"
	// VPAUpdateModeRecreate lets the autoscaler evict the AGC pod to apply a new
	// recommendation. The AGC tolerates this: on SIGTERM in-flight listener goroutines
	// deregister their sessions and the AGC re-registers them within GitHub's 2-minute
	// redelivery window on restart (docs/design/appendix-e-capacity-planning.md §E.9).
	// It is still a control-plane restart, so it is opt-in rather than the default.
	VPAUpdateModeRecreate VPAUpdateMode = "Recreate"
)

// AGCVerticalAutoscaling configures the managed VerticalPodAutoscaler the GMC stamps
// next to this gateway's AGC Deployment. Its presence is the opt-in; there is
// no enabled flag, so removing the block removes the autoscaler.
//
// # Precedence over agcResources
//
// Both this block and agcResources influence the AGC container's resources, so the
// division is fixed and explicit rather than "last writer wins" (resolved at
// reconcile, not rejected at admission — the combination is coherent, not
// contradictory):
//
//   - agcResources alone decides what the GMC stamps on the Deployment. That is
//     unchanged by this block, and it is the sizing actually in effect whenever the
//     autoscaler is not actuating: mode Off, the VPA components absent or down, or
//     before the first recommendation is produced.
//   - The managed VerticalPodAutoscaler is pinned to controlledValues:
//     RequestsOnly, so the autoscaler adjusts *requests* only. The limits from
//     agcResources (or the platform default) are never raised or lowered by it — the
//     memory limit stays the hard OOM ceiling the operator chose for a single-pod
//     control plane.
//   - A request the tenant explicitly set in agcResources becomes the autoscaler's
//     minAllowed for that resource: an explicit floor is honored as a floor rather
//     than silently overwritten. Leave agcResources.requests unset to let the
//     autoscaler size the AGC all the way down to its own global floor — that is the
//     configuration where right-sizing has the most to win.
//   - The effective limits become maxAllowed. This is a correctness requirement, not
//     a preference: a container whose request exceeds its own limit is rejected by
//     the apiserver, so the autoscaler must never recommend above the stamped limit.
//
// # When the VerticalPodAutoscaler CRD is not installed
//
// The autoscaling.k8s.io CRDs are not part of core Kubernetes. If they are absent the
// GMC does not fail the gateway: the AGC is provisioned normally with its agcResources
// sizing, Ready is unaffected, and the advisory AGCAutoscalingUnavailable condition
// goes True (reason VPACRDNotInstalled) with a matching Warning Event. The gateway is
// re-probed on a slow bounded requeue, so installing the VPA controllers later
// converges without an operator edit and without a hot reconcile loop.
type AGCVerticalAutoscaling struct {
	// Mode is the managed VerticalPodAutoscaler's updateMode. Defaults to Off —
	// recommendation-only, so opting in never restarts the AGC by itself. Set
	// Recreate to let the autoscaler actuate by evicting the AGC pod, or Initial to
	// apply the recommendation only at the next restart.
	//
	// +optional
	// +kubebuilder:default=Off
	Mode VPAUpdateMode `json:"mode,omitempty"`
}

// CredentialType is the discriminator of the GitHubCredentials union: it names which
// authentication method a gateway uses. The member matching this value must be set and
// every other member absent. GitHubApp is the possession model (the App key lives in a
// namespace Secret); WorkloadIdentity is the delegation model — no key in the
// cluster, an external signer signs the App JWT. WorkloadIdentity joined by extending
// this enum and adding a union member, a non-breaking addition — the whole reason the
// discriminated-union shape was fixed before the v2beta1 cut (§H.15).
//
// +kubebuilder:validation:Enum=GitHubApp;WorkloadIdentity
type CredentialType string

const (
	// CredentialTypeGitHubApp selects GitHub App authentication (the possession model):
	// the gateway holds the App's RSA private key in a namespace Secret named by
	// GitHubCredentials.GitHubApp.
	CredentialTypeGitHubApp CredentialType = "GitHubApp"

	// CredentialTypeWorkloadIdentity selects workload-identity authentication (the
	// delegation model): no App private key is held in the cluster. The AGC proves
	// its pod identity to an external trust anchor (Vault Kubernetes auth in the MVP) and
	// the anchor signs the App JWT via an external signer. Configured by
	// GitHubCredentials.WorkloadIdentity.
	CredentialTypeWorkloadIdentity CredentialType = "WorkloadIdentity"
)

// GitHubCredentials is the discriminated union of the ways a gateway authenticates to
// GitHub. Type is the explicit discriminator (k8s union convention): exactly the member
// it names is set. The members are GitHubApp and WorkloadIdentity, the second added
// without a breaking change — the union shape exists so adding an
// auth method never reshapes the spec again after the v2beta1 freeze (§H.15).
// The "exactly the named member is set" invariant is enforced by
// CEL (the apiserver does not enforce native union semantics on CRDs): one per-member
// iff rule that each new member extends, never an N-way "exactly one of" that grows with
// the union.
//
// +kubebuilder:validation:XValidation:rule="has(self.githubApp) == (self.type == 'GitHubApp')",message="githubApp must be set when credentials.type is GitHubApp and unset otherwise"
// +kubebuilder:validation:XValidation:rule="has(self.workloadIdentity) == (self.type == 'WorkloadIdentity')",message="workloadIdentity must be set when credentials.type is WorkloadIdentity and unset otherwise"
type GitHubCredentials struct {
	// Type selects the active credential member (the union discriminator). The member it
	// names must be set and all others absent. It is required and explicit — an absent or
	// implicit discriminator would have to become required later, itself a breaking
	// change, so v2 fixes it before beta.
	//
	// +unionDiscriminator
	// +kubebuilder:validation:Required
	Type CredentialType `json:"type"`

	// GitHubApp configures GitHub App authentication: a name-only reference to the Secret
	// in this gateway's own namespace holding the App credentials ({appId, installationId,
	// privateKey}). Set iff Type is GitHubApp. The reference name is deliberately mutable —
	// changing it is the supported credential-rotation path.
	//
	// +optional
	GitHubApp *LocalSecretReference `json:"githubApp,omitempty"`

	// WorkloadIdentity configures workload-identity authentication: the App JWT is
	// signed by an external signer the AGC reaches by proving its pod identity, so no App
	// private key is ever held in the cluster (the delegation model). Set iff Type is
	// WorkloadIdentity. This is the on-strategy, no-PEM credential method; GitHubApp
	// remains the secure-by-default in-cluster option.
	//
	// +optional
	WorkloadIdentity *WorkloadIdentity `json:"workloadIdentity,omitempty"`
}

// WorkloadIdentity is the workload-identity credential member: the App's identity
// (appId/installationId, non-secret) plus an external signer that holds the App private
// key outside the cluster and signs the App JWT on the AGC's behalf. There is no
// privateKey field by design — the whole point of this method is that the key never
// enters the cluster (§H.15, docs/design/05-security.md).
type WorkloadIdentity struct {
	// AppID is the GitHub App's numeric ID (the JWT issuer). Non-secret; inline rather
	// than in a Secret because it identifies, not authenticates.
	//
	// +kubebuilder:validation:Minimum=1
	AppID int64 `json:"appId"`

	// InstallationID is the GitHub App installation's numeric ID. Non-secret; inline.
	//
	// +kubebuilder:validation:Minimum=1
	InstallationID int64 `json:"installationId"`

	// Signer configures the external signer that signs the App JWT. The signing key lives
	// in the signer's trust anchor (Vault transit in the MVP), never in the cluster.
	Signer ExternalSigner `json:"signer"`
}

// SignerProvider is the discriminator of the ExternalSigner union: it names the external
// signing backend. Vault (HashiCorp Vault transit) is the only provider in the MVP;
// cloud KMS backends (AWS/GCP/Azure) join as additive providers behind the same signer
// interface, by extending this enum and the union — no breaking change.
//
// +kubebuilder:validation:Enum=Vault
type SignerProvider string

const (
	// SignerProviderVault selects a HashiCorp Vault transit signer (the MVP). Configured
	// by ExternalSigner.Vault.
	SignerProviderVault SignerProvider = "Vault"
)

// ExternalSigner is the discriminated union of external signing backends. Provider is the
// explicit discriminator: exactly the member it names is set. The union exists so cloud
// KMS providers add as members without reshaping the spec — the same additive contract as
// the GitHubCredentials union above. The "exactly the named member is set" invariant is
// enforced by a per-provider CEL iff rule that each new provider extends.
//
// +kubebuilder:validation:XValidation:rule="has(self.vault) == (self.provider == 'Vault')",message="vault must be set when signer.provider is Vault and unset otherwise"
type ExternalSigner struct {
	// Provider selects the active signer backend (the union discriminator). The member it
	// names must be set and all others absent.
	//
	// +unionDiscriminator
	// +kubebuilder:validation:Required
	Provider SignerProvider `json:"provider"`

	// Vault configures the HashiCorp Vault transit signer. Set iff Provider is Vault.
	//
	// +optional
	Vault *VaultSigner `json:"vault,omitempty"`
}

// VaultSigner configures a HashiCorp Vault transit signer: the AGC authenticates to Vault
// with its pod identity (Vault Kubernetes auth) and asks Vault transit to sign the App
// JWT with a key Vault holds. No key or token is stored in the cluster — the AGC's
// projected ServiceAccount token is its only credential, and it is minted by the kubelet,
// not stored in a Secret.
type VaultSigner struct {
	// Address is the Vault API base URL (e.g. https://vault.vault.svc:8200). HTTPS is
	// required for production because the AGC's ServiceAccount token transits this channel
	// at login; a plaintext address is permitted only under an explicit dev/test opt-in in
	// the AGC (mirroring the GitHub token-exchange channel, docs/design/05-security.md).
	//
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=2048
	// +kubebuilder:validation:Pattern=`^https?://`
	Address string `json:"address"`

	// TransitMount is the path the Vault transit secrets engine is mounted at. Optional;
	// defaults to "transit", Vault's conventional mount path.
	//
	// +optional
	// +kubebuilder:default=transit
	// +kubebuilder:validation:MaxLength=255
	TransitMount string `json:"transitMount,omitempty"`

	// KeyName is the name of the Vault transit key that signs the App JWT. The key must be
	// an RSA key (GitHub App keys are RSA); transit signs it as RS256
	// (pkcs1v15 + sha2-256).
	//
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=255
	KeyName string `json:"keyName"`

	// Auth configures how the AGC authenticates to Vault (Vault Kubernetes auth in the
	// MVP).
	Auth VaultKubernetesAuth `json:"auth"`

	// NetworkPolicy optionally tells the GMC how to reach Vault as a NetworkPolicy egress
	// peer. On a policy-enforcing CNI the per-tenant AGC NetworkPolicy default-denies
	// egress (DNS + GitHub + the kube API server); Vault is not otherwise expressible as a
	// peer because Address is an opaque URL, so set this and the GMC emits a scoped AGC→Vault
	// egress rule on the Vault API port (parsed from Address). Leave it unset on a non-
	// enforcing CNI (e.g. kindnet) or when the egress rule is managed out of band — the rule
	// is a strict tightening that is only ever added, never a broaden-to-all-egress. Set on a
	// GitHubApp gateway it has no effect (no Vault egress is emitted for the possession model).
	//
	// The value is a shared EgressPeer: the selector/CIDR peer the GMC scopes the rule
	// to. Its Port is left unset for Vault (the port is derived from Address); set it only to
	// override that derived port.
	//
	// +optional
	NetworkPolicy *EgressPeer `json:"networkPolicy,omitempty"`
}

// EgressPeer identifies a single destination the GMC may open in an otherwise default-deny
// per-tenant NetworkPolicy: a pod/namespace selector for an in-cluster peer, or a CIDR for an
// external one. Exactly one peer form must be given — a CIDR cannot carry a selector and vice
// versa — so the rule the GMC emits has one peer on one port.
//
// The gateway's author writes the peer, and admission bounds only the CIDR form: its size and
// the ranges it may name (see CIDR). A selector is not bounded, since its reach is whatever
// pods carry the labels, and an empty namespaceSelector reaches pods in every namespace. The
// rule is added beside the operator's API-server scoping, not inside it.
//
// This is the shared egress-peer descriptor that current and future NetworkPolicy egress holes
// reference, so the v2 API freezes one consistent shape rather than a per-feature near-duplicate.
// Today the Vault signer (VaultSigner.NetworkPolicy) and the trace collector
// (TracingConfig.NetworkPolicy) consume it; foreseen future consumers such as cloud KMS
// signers reuse it additively. See docs/design/appendix-g-future-enhancements.md §G.9.
//
// +kubebuilder:validation:XValidation:rule="(has(self.cidr) && size(self.cidr) > 0) != (has(self.podSelector) || has(self.namespaceSelector))",message="exactly one of cidr or a pod/namespace selector must be set"
type EgressPeer struct {
	// PodSelector selects the in-cluster peer pods the AGC may reach (e.g. {app.kubernetes.io/name:
	// vault}). Combined with NamespaceSelector when both are set, matching NetworkPolicy peer
	// semantics. Mutually exclusive with CIDR.
	//
	// +optional
	PodSelector *metav1.LabelSelector `json:"podSelector,omitempty"`

	// NamespaceSelector selects the namespace(s) the in-cluster peer runs in (e.g.
	// {kubernetes.io/metadata.name: vault}). Combined with PodSelector when both are set.
	// Mutually exclusive with CIDR.
	//
	// +optional
	NamespaceSelector *metav1.LabelSelector `json:"namespaceSelector,omitempty"`

	// CIDR is the IP block of an external (out-of-cluster) peer, e.g. "10.0.5.7/32". Mutually
	// exclusive with the pod/namespace selectors.
	//
	// It must parse as a CIDR no broader than /16 for IPv4 or /48 for IPv6: the largest network
	// one external service spans, an AWS VPC or one IPv6 site, and far short of 0.0.0.0/0. It
	// must not be link-local (169.254.0.0/16, fe80::/10), where most clouds serve node
	// metadata, or cover one of the metadata and platform addresses clouds serve elsewhere:
	// 100.100.100.200 (Alibaba Cloud), 168.63.129.16 (Azure), fd00:ec2::254 (AWS) and
	// fd20:ce::254 (Google Cloud). That list is the addresses known when it was written, not
	// every address that serves node credentials. A value already stored is not re-checked
	// until it changes.
	//
	// +optional
	// +kubebuilder:validation:MaxLength=43
	// +kubebuilder:validation:XValidation:rule="(oldSelf.hasValue() && oldSelf.value() == self) || (isCIDR(self) && cidr(self).prefixLength() >= (cidr(self).ip().family() == 4 ? 16 : 48))",optionalOldSelf=true,message="cidr must be a valid CIDR no broader than /16 for IPv4 or /48 for IPv6; the peer is one destination, so name its address or its subnet"
	// +kubebuilder:validation:XValidation:rule="(oldSelf.hasValue() && oldSelf.value() == self) || !isCIDR(self) || !(cidr(self).ip().isLinkLocalUnicast() || cidr(self).containsIP('100.100.100.200') || cidr(self).containsIP('168.63.129.16') || cidr(self).containsIP('fd00:ec2::254') || cidr(self).containsIP('fd20:ce::254'))",optionalOldSelf=true,message="cidr must not be link-local (169.254.0.0/16, fe80::/10) or cover a cloud metadata address (100.100.100.200, 168.63.129.16, fd00:ec2::254, fd20:ce::254)"
	// +kubebuilder:validation:Pattern=`^([0-9]{1,3}\.){3}[0-9]{1,3}/[0-9]{1,2}$|^([0-9a-fA-F:]+)/[0-9]{1,3}$`
	CIDR string `json:"cidr,omitempty"`

	// Port optionally pins the destination port (1–65535) the egress rule permits. Leave it
	// unset for a peer whose port is derivable elsewhere — the Vault signer derives it from
	// VaultSigner.Address, so an unset Port preserves that behavior. Set it for peers whose
	// port is not otherwise derivable, or to override the derived port.
	//
	// +optional
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=65535
	Port *int32 `json:"port,omitempty"`
}

// VaultKubernetesAuth configures Vault Kubernetes auth: the AGC presents its projected
// ServiceAccount token, Vault verifies it against the cluster's token review API, and
// returns a short-lived Vault client token bound to Role. The pod-to-role binding is
// configured in Vault by the operator, out of band — only its name is named here.
type VaultKubernetesAuth struct {
	// Role is the Vault Kubernetes auth role the AGC logs in as. The operator binds this
	// role to the AGC ServiceAccount and namespace in Vault.
	//
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=255
	Role string `json:"role"`

	// Mount is the path the Vault Kubernetes auth method is mounted at. Optional; defaults
	// to "kubernetes", Vault's conventional mount path.
	//
	// +optional
	// +kubebuilder:default=kubernetes
	// +kubebuilder:validation:MaxLength=255
	Mount string `json:"mount,omitempty"`
}

// GitHubAppSecretName returns the name of the Secret holding this gateway's GitHub App
// credentials, or "" when GitHub App authentication is not configured. Controllers use
// this single accessor so the union's nil-safety lives in one place: admission CEL
// guarantees githubApp is set whenever credentials.type is GitHubApp, but the in-memory
// fake clients some unit tests use bypass that, so the guard stays.
func (s *ActionsGatewaySpec) GitHubAppSecretName() string {
	if s.Credentials.GitHubApp == nil {
		return ""
	}
	return s.Credentials.GitHubApp.Name
}

// ActionsGatewayStatus is the observed state of an ActionsGateway, following the
// uniform v2 status/condition contract (§H.7).
type ActionsGatewayStatus struct {
	// Conditions are the observed conditions of the gateway. Known types: Ready,
	// AGCAvailable, AGCAutoscalingUnavailable, CredentialUnavailable, Degraded,
	// EgressAuditUnattributed, EgressRulesStale, EgressUnattributed, TracingCABundleUnresolved,
	// RunnerSetsDegraded, ScaleSetNameCollision.
	//
	// +optional
	// +listType=map
	// +listMapKey=type
	Conditions []metav1.Condition `json:"conditions,omitempty"`

	// ProxyMode records how this gateway's AGC control-plane egress reaches GitHub:
	// "Proxied" (through the EgressProxy named by defaultProxyRef, with stable
	// per-tenant egress IPs) or "Direct" (no defaultProxyRef, still NetworkPolicy-
	// restricted to GitHub + DNS + kube API but without per-tenant IP attribution).
	// Explicit so "no proxy" is an auditable state, not an inferred absence (§H.10).
	//
	// +optional
	// +kubebuilder:validation:Enum=Proxied;Direct
	ProxyMode string `json:"proxyMode,omitempty"`

	// OOMRetryPolicy is the spec.oomRetryPolicy value in effect: the spec's own,
	// or what Auto resolved to by whether the oom-reporter guards this namespace.
	//
	// +optional
	// +kubebuilder:validation:Enum=AssumeContainerLimit;UseReportedLimit
	OOMRetryPolicy string `json:"oomRetryPolicy,omitempty"`

	// ObservedGeneration is the .metadata.generation the most recent reconcile acted on.
	//
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`
}

// ActionsGateway is a namespace-scoped CRD reconciled by the GMC: it binds a GitHub
// identity and provisions the per-tenant AGC control plane. v2 permits multiple per
// namespace (multi-gateway support lands in M3b).
//
// +kubebuilder:object:root=true
// +kubebuilder:storageversion
// +kubebuilder:subresource:status
// +kubebuilder:resource:scope=Namespaced,shortName=ag,categories=actions-gateway
// +kubebuilder:printcolumn:name="URL",type=string,JSONPath=`.spec.githubURL`
// +kubebuilder:printcolumn:name="Egress",type=string,JSONPath=`.status.proxyMode`
// +kubebuilder:printcolumn:name="Ready",type=string,JSONPath=`.status.conditions[?(@.type=='Ready')].status`
// +kubebuilder:printcolumn:name="Reason",type=string,priority=1,JSONPath=`.status.conditions[?(@.type=='Ready')].reason`
// +kubebuilder:printcolumn:name="ObservedGen",type=integer,priority=1,JSONPath=`.status.observedGeneration`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
// +kubebuilder:validation:XValidation:rule="self.metadata.name.size() <= 52",message="metadata.name must be at most 52 characters: the GMC derives child resource names as <name>-<suffix> and reserves the remainder of the 63-char label/Service-name budget"
type ActionsGateway struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   ActionsGatewaySpec   `json:"spec,omitempty"`
	Status ActionsGatewayStatus `json:"status,omitempty"`
}

// ActionsGatewayList contains a list of ActionsGateway.
//
// +kubebuilder:object:root=true
type ActionsGatewayList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []ActionsGateway `json:"items"`
}

func init() {
	SchemeBuilder.Register(&ActionsGateway{}, &ActionsGatewayList{})
}
