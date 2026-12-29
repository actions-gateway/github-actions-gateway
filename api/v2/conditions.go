package v2

import "github.com/actions-gateway/github-actions-gateway/api/apiconditions"

// The v2 condition/reason vocabulary is declared once, version-neutrally, in
// api/apiconditions — a condition type or reason is a runtime .status.conditions[]
// value, not schema. This file re-exports that vocabulary under this package.
//
// Read apiconditions for what each name means and when a reconciler sets it — the
// doc comments live there, with the values.
//
// Adding a condition or reason: declare it in apiconditions, then add the one-line
// re-export here.
const (
	ConditionReady                       = apiconditions.ConditionReady
	ConditionAGCAvailable                = apiconditions.ConditionAGCAvailable
	ConditionCredentialUnavailable       = apiconditions.ConditionCredentialUnavailable
	ConditionDegraded                    = apiconditions.ConditionDegraded
	ConditionEgressUnattributed          = apiconditions.ConditionEgressUnattributed
	ConditionAGCAutoscalingUnavailable   = apiconditions.ConditionAGCAutoscalingUnavailable
	ConditionScaleSetNameCollision       = apiconditions.ConditionScaleSetNameCollision
	ConditionEgressAuditUnattributed     = apiconditions.ConditionEgressAuditUnattributed
	ConditionTracingCABundleUnresolved   = apiconditions.ConditionTracingCABundleUnresolved
	ConditionPossibleReapBlockingSidecar = apiconditions.ConditionPossibleReapBlockingSidecar
	ConditionWorkerQuotaPressure         = apiconditions.ConditionWorkerQuotaPressure
	ConditionWorkerQuotaExceeded         = apiconditions.ConditionWorkerQuotaExceeded
	ConditionWorkersUnschedulable        = apiconditions.ConditionWorkersUnschedulable
	ConditionWorkersNotStarting          = apiconditions.ConditionWorkersNotStarting
	ConditionWorkerCapacityDeclined      = apiconditions.ConditionWorkerCapacityDeclined
	ConditionRunnerSetsDegraded          = apiconditions.ConditionRunnerSetsDegraded
	ConditionProxyQuotaPressure          = apiconditions.ConditionProxyQuotaPressure
	ConditionProxyQuotaExceeded          = apiconditions.ConditionProxyQuotaExceeded
	ConditionEgressRulesStale            = apiconditions.ConditionEgressRulesStale
	ConditionGitHubEgressIncomplete      = apiconditions.ConditionGitHubEgressIncomplete
	ConditionRateLimited                 = apiconditions.ConditionRateLimited
	ConditionRunnerVersionTooOld         = apiconditions.ConditionRunnerVersionTooOld
	ConditionSizingDrift                 = apiconditions.ConditionSizingDrift
	ConditionSizingProfileOverridden     = apiconditions.ConditionSizingProfileOverridden
	ConditionJobProvisionStalled         = apiconditions.ConditionJobProvisionStalled
	ConditionRunnerLabelsIncomplete      = apiconditions.ConditionRunnerLabelsIncomplete
	ConditionScaleSetRetiring            = apiconditions.ConditionScaleSetRetiring
)

// Egress proxy mode (status.proxyMode) and RunnerSet template-resolution source
// (status.templateSource) — status enums that share the vocabulary's version
// neutrality.
const (
	ProxyModeProxied = apiconditions.ProxyModeProxied
	ProxyModeDirect  = apiconditions.ProxyModeDirect

	TemplateSourceRef            = apiconditions.TemplateSourceRef
	TemplateSourceGatewayDefault = apiconditions.TemplateSourceGatewayDefault
	TemplateSourceClusterDefault = apiconditions.TemplateSourceClusterDefault
)

// Condition reasons.
const (
	ReasonReady                    = apiconditions.ReasonReady
	ReasonAGCReady                 = apiconditions.ReasonAGCReady
	ReasonAGCNotReady              = apiconditions.ReasonAGCNotReady
	ReasonProxyReady               = apiconditions.ReasonProxyReady
	ReasonProxyNotReady            = apiconditions.ReasonProxyNotReady
	ReasonSecretNotFound           = apiconditions.ReasonSecretNotFound
	ReasonProvisioningFailed       = apiconditions.ReasonProvisioningFailed
	ReasonReconcileSucceeded       = apiconditions.ReasonReconcileSucceeded
	ReasonFQDNPolicyUnenforceable  = apiconditions.ReasonFQDNPolicyUnenforceable
	ReasonGatewayNotFound          = apiconditions.ReasonGatewayNotFound
	ReasonGatewayTerminating       = apiconditions.ReasonGatewayTerminating
	ReasonTemplateNotFound         = apiconditions.ReasonTemplateNotFound
	ReasonAmbiguousDefault         = apiconditions.ReasonAmbiguousDefault
	ReasonTemplateDeleted          = apiconditions.ReasonTemplateDeleted
	ReasonProxyNotFound            = apiconditions.ReasonProxyNotFound
	ReasonProxyDeleted             = apiconditions.ReasonProxyDeleted
	ReasonProxyShareNotGranted     = apiconditions.ReasonProxyShareNotGranted
	ReasonCABundleNotFound         = apiconditions.ReasonCABundleNotFound
	ReasonTracingCABundleResolved  = apiconditions.ReasonTracingCABundleResolved
	ReasonCABundleInvalid          = apiconditions.ReasonCABundleInvalid
	ReasonNoActiveSessions         = apiconditions.ReasonNoActiveSessions
	ReasonRunnerGroupNotFound      = apiconditions.ReasonRunnerGroupNotFound
	ReasonListenerActive           = apiconditions.ReasonListenerActive
	ReasonTokenUnavailable         = apiconditions.ReasonTokenUnavailable
	ReasonDirectEgress             = apiconditions.ReasonDirectEgress
	ReasonProxiedEgress            = apiconditions.ReasonProxiedEgress
	ReasonEgressAuditJoined        = apiconditions.ReasonEgressAuditJoined
	ReasonEgressAuditDisabled      = apiconditions.ReasonEgressAuditDisabled
	ReasonWorkerAuditDisabled      = apiconditions.ReasonWorkerAuditDisabled
	ReasonProxySourceAuditDisabled = apiconditions.ReasonProxySourceAuditDisabled
	ReasonWorkerAuditWithoutProxy  = apiconditions.ReasonWorkerAuditWithoutProxy
	ReasonVPACRDNotInstalled       = apiconditions.ReasonVPACRDNotInstalled
	ReasonAGCAutoscalingActive     = apiconditions.ReasonAGCAutoscalingActive
	ReasonAGCAutoscalingDisabled   = apiconditions.ReasonAGCAutoscalingDisabled
	ReasonReapBlockingSidecar      = apiconditions.ReasonReapBlockingSidecar
	ReasonNoReapBlockingSidecar    = apiconditions.ReasonNoReapBlockingSidecar
	ReasonPodsUnschedulable        = apiconditions.ReasonPodsUnschedulable
	ReasonWorkersSchedulable       = apiconditions.ReasonWorkersSchedulable
	ReasonWorkersStarting          = apiconditions.ReasonWorkersStarting
	ReasonCapacityAvailable        = apiconditions.ReasonCapacityAvailable
	ReasonScaleUpDeclined          = apiconditions.ReasonScaleUpDeclined
	ReasonPodsNotStarting          = apiconditions.ReasonPodsNotStarting
	ReasonAwaitingProbe            = apiconditions.ReasonAwaitingProbe
	ReasonGateModeUnsupported      = apiconditions.ReasonGateModeUnsupported
	// Deprecated: nothing sets it; will be removed in v3.0.0.
	ReasonAgentProvisioningFailed = apiconditions.ReasonAgentProvisioningFailed //nolint:staticcheck // alias of a deprecated name
	// Deprecated: nothing sets it; will be removed in v3.0.0.
	ReasonListenerStartFailed   = apiconditions.ReasonListenerStartFailed //nolint:staticcheck // alias of a deprecated name
	ReasonRunnerSetsImpaired    = apiconditions.ReasonRunnerSetsImpaired
	ReasonAllRunnerSetsHealthy  = apiconditions.ReasonAllRunnerSetsHealthy
	ReasonRefreshStalled        = apiconditions.ReasonRefreshStalled
	ReasonRefreshNeverSucceeded = apiconditions.ReasonRefreshNeverSucceeded
	ReasonRefreshCurrent        = apiconditions.ReasonRefreshCurrent
	ReasonRefreshPending        = apiconditions.ReasonRefreshPending
	ReasonSustainedRateLimit    = apiconditions.ReasonSustainedRateLimit
	// Deprecated: nothing sets it; will be removed in v3.0.0.
	ReasonVersionTooOld = apiconditions.ReasonVersionTooOld //nolint:staticcheck // alias of a deprecated name
	// Deprecated: nothing sets it; will be removed in v3.0.0.
	ReasonVersionAccepted          = apiconditions.ReasonVersionAccepted //nolint:staticcheck // alias of a deprecated name
	ReasonSessionUnauthorized      = apiconditions.ReasonSessionUnauthorized
	ReasonPollingHealthy           = apiconditions.ReasonPollingHealthy
	ReasonSessionAuthorized        = apiconditions.ReasonSessionAuthorized
	ReasonSizingDriftDetected      = apiconditions.ReasonSizingDriftDetected
	ReasonSizingWithinRange        = apiconditions.ReasonSizingWithinRange
	ReasonInsufficientSamples      = apiconditions.ReasonInsufficientSamples
	ReasonSizingProfileActive      = apiconditions.ReasonSizingProfileActive
	ReasonCPULimitInjected         = apiconditions.ReasonCPULimitInjected
	ReasonNoCPULimitInjected       = apiconditions.ReasonNoCPULimitInjected
	ReasonAwaitingWorkerPods       = apiconditions.ReasonAwaitingWorkerPods
	ReasonLabelsNotRegistered      = apiconditions.ReasonLabelsNotRegistered
	ReasonLabelsRegistered         = apiconditions.ReasonLabelsRegistered
	ReasonNameReserved             = apiconditions.ReasonNameReserved
	ReasonScaleSetDraining         = apiconditions.ReasonScaleSetDraining
	ReasonScaleSetSessionHeld      = apiconditions.ReasonScaleSetSessionHeld
	ReasonScaleSetDrainFailing     = apiconditions.ReasonScaleSetDrainFailing
	ReasonNoNameRetiring           = apiconditions.ReasonNoNameRetiring
	ReasonApplianceRangesRequired  = apiconditions.ReasonApplianceRangesRequired
	ReasonGitHubHostNotAllowlisted = apiconditions.ReasonGitHubHostNotAllowlisted
	ReasonGitHubEgressAllowed      = apiconditions.ReasonGitHubEgressAllowed
	ReasonRunnerNameConflict       = apiconditions.ReasonRunnerNameConflict
	ReasonWorkerCeilingReached     = apiconditions.ReasonWorkerCeilingReached
	ReasonWorkerTerminating        = apiconditions.ReasonWorkerTerminating
	ReasonJobSourceUnverified      = apiconditions.ReasonJobSourceUnverified
	ReasonJobsProvisioning         = apiconditions.ReasonJobsProvisioning
	ReasonScaleSetNameShared       = apiconditions.ReasonScaleSetNameShared
	ReasonScaleSetNamesUnique      = apiconditions.ReasonScaleSetNamesUnique

	ReasonWorkerImageBelowMinimum   = apiconditions.ReasonWorkerImageBelowMinimum
	ReasonWorkerImageCurrent        = apiconditions.ReasonWorkerImageCurrent
	ReasonWorkerImageVersionUnknown = apiconditions.ReasonWorkerImageVersionUnknown
)

// ImpairingConditionTypes returns the abnormal-is-True RunnerSet condition types that,
// when True, mean the set cannot serve jobs — the set the GMC's ActionsGateway
// RunnerSetsDegraded rollup iterates. See apiconditions for the rationale
// and for why the advisory/transient conditions are excluded.
func ImpairingConditionTypes() []string { return apiconditions.ImpairingConditionTypes() }
