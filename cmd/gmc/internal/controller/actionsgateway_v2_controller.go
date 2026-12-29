// +kubebuilder:rbac:groups=actions-gateway.com,resources=actionsgateways,verbs=get;list;watch;update;patch
// +kubebuilder:rbac:groups=actions-gateway.com,resources=actionsgateways/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=actions-gateway.com,resources=actionsgateways/finalizers,verbs=update
// The AGC control-plane children, and the EgressProxy pool children, which
// controller-gen aggregates into the same manager-role.
// +kubebuilder:rbac:groups=apps,resources=deployments,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups="",resources=serviceaccounts;services,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=networking.k8s.io,resources=networkpolicies,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=autoscaling,resources=horizontalpodautoscalers,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=policy,resources=poddisruptionbudgets,verbs=get;list;watch;create;update;patch;delete
// The namespace ResourceQuota (and any LimitRange) is platform-owned, so the GMC
// holds no resourcequotas/limitranges write verbs (docs/design/05-security.md).
// Read access lets the EgressProxy status surface ProxyQuotaPressure.
// +kubebuilder:rbac:groups="",resources=resourcequotas,verbs=get;list;watch
// +kubebuilder:rbac:groups="",resources=namespaces,verbs=get;list;watch;update;patch
// Secret reads are not granted here: they come from the per-namespace
// gmc-tenant-secret-reader RoleBinding (tenant_secret_access.go). Nor is
// patch, which returns the stored object and so would read any Secret admission
// lets through; owned Secrets are written by applyManagedSecret instead.
// +kubebuilder:rbac:groups="",resources=secrets,verbs=create;update
// events: both groups are required — the manager's new-style recorder
// (mgr.GetEventRecorder) writes events.k8s.io/v1 Events, so with only the core
// ("") grant every Event is silently 403'd.
// +kubebuilder:rbac:groups="",resources=events,verbs=create;patch
// +kubebuilder:rbac:groups=events.k8s.io,resources=events,verbs=create;patch
// +kubebuilder:rbac:groups=rbac.authorization.k8s.io,resources=rolebindings,verbs=get;list;watch;create;update;patch;delete
// `bind` is scoped to the shipped agc-tenant-role, so a compromised GMC cannot
// wire its SA into arbitrary ClusterRoles. Without it the apiserver would require
// the GMC to itself hold every permission inside that role.
// +kubebuilder:rbac:groups=rbac.authorization.k8s.io,resources=clusterroles,verbs=bind,resourceNames=agc-tenant-role
// servicemonitors: exercised only under --enable-tenant-service-monitors with the
// monitoring.coreos.com CRD installed; the reconciler skips when it is absent.
// +kubebuilder:rbac:groups=monitoring.coreos.com,resources=servicemonitors,verbs=get;list;watch;create;update;patch;delete
//
// Each gateway's AGC reads the cluster-scoped ClusterRunnerTemplate kind through a
// per-gateway ClusterRoleBinding to the shipped agc-clusterrunnertemplate-reader
// ClusterRole. `bind` is pinned to that name, so the GMC neither gains the read
// itself nor can bind AGC SAs into arbitrary ClusterRoles.
// +kubebuilder:rbac:groups=rbac.authorization.k8s.io,resources=clusterrolebindings,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=rbac.authorization.k8s.io,resources=clusterroles,verbs=bind,resourceNames=agc-clusterrunnertemplate-reader
//
// spec.agcAutoscaling has the GMC stamp a VerticalPodAutoscaler next to each AGC
// Deployment. The grant is unconditional: a rule naming a group whose CRD is not
// installed is inert, and the reconciler degrades on the missing CRD. The
// tenant-resource-guard admission policy admits a GMC VerticalPodAutoscaler write
// only in a tenant namespace.
// +kubebuilder:rbac:groups=autoscaling.k8s.io,resources=verticalpodautoscalers,verbs=get;list;watch;create;update;patch;delete
//
// spec.githubCABundleRef names a tenant ConfigMap the reconciler reads to validate
// before mounting it on the AGC. `get` only: the read is uncached, so no ConfigMap
// informer is started.
// +kubebuilder:rbac:groups="",resources=configmaps,verbs=get

package controller

import (
	"context"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"strings"
	"time"

	"github.com/actions-gateway/github-actions-gateway/api/apinames"
	"github.com/actions-gateway/github-actions-gateway/api/proxyprojection"
	gmcv2 "github.com/actions-gateway/github-actions-gateway/api/v2"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
)

// ActionsGatewayV2Reconciler reconciles a v2 ActionsGateway into the per-tenant
// AGC control plane: the AGC Deployment/ServiceAccount/RoleBinding/Service, the
// AGC, workload and direct-egress NetworkPolicies, the metrics mTLS Secrets, and the AGC's
// egress wiring through the resolved EgressProxy. Every child carries a
// controller owner reference (§H.8).
//
// It provisions no proxy pool (a standalone EgressProxy the gateway references)
// and stamps no Pod Security Admission labels (NamespacePSAReconciler); it reads
// the namespace security-profile label only to thread SECURITY_PROFILE to the AGC.
//
// A gateway with no defaultProxyRef egresses directly (§H.10), still
// NetworkPolicy-restricted to DNS, the GitHub CIDRs and the kube API server, and
// reports the advisory EgressUnattributed condition.
type ActionsGatewayV2Reconciler struct {
	client.Client
	Scheme *runtime.Scheme
	// SecretWatches delivers credential Secret events from each tenant namespace.
	// Nil in unit tests, which then reconcile on their own triggers only.
	SecretWatches *TenantSecretWatches
	// AGCImage is the AGC container image injected into the Deployment.
	AGCImage string
	// AGCExtraEnv is the testing-only AGC_EXTRA_* passthrough (gated by the GMC's
	// --allow-agc-extra-env flag), forwarded verbatim to the AGC Deployment.
	AGCExtraEnv []corev1.EnvVar
	// APIServerCIDRs optionally scopes the AGC NetworkPolicy's apiserver egress
	// rule; empty keeps it any-destination (the secure default).
	APIServerCIDRs []string
	// WorkerSeparation keeps the AGC pod off nodes running worker pods
	// (--controller-worker-separation). The zero value is required.
	WorkerSeparation WorkerSeparation
	// ControlPlanePriorityClass is the PriorityClass an AGC pod gets when its
	// gateway names none (--control-plane-priority-class). Empty leaves it unset.
	ControlPlanePriorityClass string
	// DisableLoopLivenessCheck turns off the AGC's loop liveness check
	// (--loop-liveness-check=false). The zero value leaves it on.
	DisableLoopLivenessCheck bool
	// IPCache supplies the current GitHub IP CIDRs for the direct-egress AGC and
	// workload NetworkPolicies. Shared with the IPRangeReconciler, which keeps
	// those policies current as GitHub rotates ranges. nil is tolerated (the direct
	// NetworkPolicies are created with no GitHub rule and patched on the next refresh).
	IPCache *IPRangeCache
	// EgressStaleThreshold is the age past which a direct-egress gateway's
	// EgressRulesStale condition trips. Zero uses DefaultEgressStaleThreshold.
	EgressStaleThreshold time.Duration
	// EnableServiceMonitor gates the per-gateway Prometheus-Operator ServiceMonitor
	// that scrapes the AGC's mTLS metrics port, from the same
	// --enable-tenant-service-monitors flag as the EgressProxy's. Off by default: the
	// monitoring.coreos.com CRD exists only once the Prometheus Operator is installed.
	// When false, any previously-created monitor is pruned.
	EnableServiceMonitor bool
	// Recorder emits Kubernetes Events on the ActionsGateway. May be nil in tests.
	Recorder events.EventRecorder
	// Reader is an uncached apiserver reader (mgr.GetAPIReader()) for the reads the
	// cache cannot serve: teardown verification, where the cached client would still
	// return a just-deleted child and make every clean teardown look incomplete, and
	// the githubCABundleRef ConfigMap, since the GMC's cache holds no ConfigMaps.
	// nil (unit tests) falls back to the cached Client.
	Reader client.Reader
	// Now supplies the current time for the teardown worker-drain deadline. nil is
	// time.Now; tests inject to drive the deadline without sleeping.
	Now func() time.Time
}

func (r *ActionsGatewayV2Reconciler) nowFunc() func() time.Time {
	if r.Now != nil {
		return r.Now
	}
	return time.Now
}

// uncachedReader returns the uncached apiserver reader, falling back to the cached
// client when none is wired (unit tests use an uncached fake). Two callers need it:
// teardown verification, where the cache would still return a just-deleted child, and
// the githubCABundleRef resolution, since the GMC's cache holds no tenant ConfigMaps.
func (r *ActionsGatewayV2Reconciler) uncachedReader() client.Reader {
	if r.Reader != nil {
		return r.Reader
	}
	return r.Client
}

// githubCIDRs returns the current GitHub IP CIDRs from the shared cache, or nil when
// no cache is wired or it has not completed its first fetch. A nil/empty result makes
// the direct-egress NetworkPolicies omit the GitHub rule (fail-closed) until the
// IPRangeReconciler patches them.
func (r *ActionsGatewayV2Reconciler) githubCIDRs() []net.IPNet {
	if r.IPCache == nil {
		return nil
	}
	return r.IPCache.Snapshot()
}

// preserveExistingEgress copies an already-programmed NetworkPolicy's egress rules
// into desired, so a reconcile that runs before the IP-range cache is ready does not
// blank the direct-egress GitHub allowlist. If the policy does not exist
// yet it is left as built (fail-closed, no GitHub rule): no worker can egress that
// early, and IPRangeReconciler patches the rule in within seconds. Best-effort — a
// Get error other than NotFound is ignored, leaving the pre-fix behavior as the worst
// case rather than failing the whole reconcile.
func (r *ActionsGatewayV2Reconciler) preserveExistingEgress(ctx context.Context, namespace string, desired *networkingv1.NetworkPolicy) {
	var existing networkingv1.NetworkPolicy
	if err := r.Get(ctx, types.NamespacedName{Namespace: namespace, Name: desired.Name}, &existing); err != nil {
		return
	}
	if len(existing.Spec.Egress) > 0 {
		desired.Spec.Egress = existing.Spec.Egress
	}
}

// Reconcile drives a v2 ActionsGateway toward its desired AGC control plane.
func (r *ActionsGatewayV2Reconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	var ag gmcv2.ActionsGateway
	if err := r.Get(ctx, req.NamespacedName, &ag); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}

	if !ag.DeletionTimestamp.IsZero() {
		return r.reconcileDelete(ctx, &ag)
	}

	// A gateway this GMC has never written status for passes one update through the
	// gateway webhook before anything is provisioned: the one that adds the finalizer,
	// or an unchanged one when the gateway arrived carrying it (created that way, or
	// restored by a backup tool that keeps finalizers). That update is what the webhook
	// refuses while a raced scale-set name pair collides (05-security.md), and
	// this reconcile carries on to provisioning so the status it writes follows from it.
	if added := controllerutil.AddFinalizer(&ag, gmcv2.ActionsGatewayFinalizer); added || ag.Status.ObservedGeneration == 0 {
		if err := r.Update(ctx, &ag); err != nil {
			return ctrl.Result{}, err
		}
		if added {
			// Provisioning-start signal, emitted once per object lifecycle (the
			// finalizer is added exactly once) so `kubectl describe` shows when the AGC
			// control plane began provisioning.
			r.recordEvent(&ag, corev1.EventTypeNormal, "Provisioning", "Reconcile",
				"started provisioning the AGC control plane")
		}
	}

	// Credential check, by union member:
	switch ag.Spec.Credentials.Type {
	case gmcv2.CredentialTypeGitHubApp:
		// Possession model: the AGC mounts the GitHub App Secret; without it, do not
		// provision (CredentialUnavailable, fail closed).
		var credSecret corev1.Secret
		credErr := r.Get(ctx, types.NamespacedName{Namespace: ag.Namespace, Name: ag.Spec.GitHubAppSecretName()}, &credSecret)
		if credErr != nil && !apierrors.IsNotFound(credErr) {
			return ctrl.Result{}, credErr
		}
		if apierrors.IsNotFound(credErr) {
			return r.setNotReady(ctx, &ag, gmcv2.ConditionCredentialUnavailable, gmcv2.ReasonSecretNotFound,
				fmt.Sprintf("GitHub App Secret %q not found in namespace %q", ag.Spec.GitHubAppSecretName(), ag.Namespace))
		}
	case gmcv2.CredentialTypeWorkloadIdentity:
		// Delegation model (no in-cluster key): there is no GitHub App Secret
		// to check — the App key never enters the cluster. The AGC is provisioned with
		// the signer config env and a Vault-audience-scoped projected ServiceAccount
		// token (buildAGCDeploymentV2), and authenticates to Vault with that pod identity
		// (the operator binds the AGC ServiceAccount to its Vault role out of band). No
		// fail-closed branch: provisioning proceeds below.
	}

	// Resolve the control-plane egress proxy from defaultProxyRef (§H.10).
	// Unset ⇒ direct egress: the AGC reaches GitHub directly, still restricted by the
	// direct-egress NetworkPolicy to DNS + GitHub CIDRs + the kube API server. Set ⇒
	// proxied: the named EgressProxy must exist; a defaultProxyRef pointing at a
	// missing proxy is an operator error and still fails closed (ProxyNotFound).
	// A defaultProxyRef naming another namespace additionally needs provider consent
	// (M4, §H.9): the proxy must list this gateway's namespace in
	// spec.sharing.allowedNamespaces. Absent or empty sharing denies, so an operator
	// cannot reach a proxy by naming it.
	var proxy *gmcv2.EgressProxy
	var proxyShare string
	if ag.Spec.DefaultProxyRef != nil {
		proxyNS := ag.Spec.DefaultProxyRef.Namespace
		if proxyNS == "" {
			proxyNS = ag.Namespace
		}
		var p gmcv2.EgressProxy
		proxyErr := r.Get(ctx, types.NamespacedName{Namespace: proxyNS, Name: ag.Spec.DefaultProxyRef.Name}, &p)
		if proxyErr != nil && !apierrors.IsNotFound(proxyErr) {
			return ctrl.Result{}, proxyErr
		}
		// Across namespaces a missing proxy and an ungranted one read the same, so the
		// gateway's status cannot tell its tenant whether another namespace holds an
		// EgressProxy of that name. The GMC log keeps the difference for the admin.
		missing := apierrors.IsNotFound(proxyErr)
		if proxyNS != ag.Namespace && (missing || !proxyShareGranted(&p, ag.Namespace)) {
			logf.FromContext(ctx).Info("cross-namespace defaultProxyRef not granted",
				"proxyNamespace", proxyNS, "proxy", ag.Spec.DefaultProxyRef.Name, "proxyMissing", missing)
			return r.setNotReady(ctx, &ag, gmcv2.ConditionDegraded, gmcv2.ReasonProxyShareNotGranted,
				sharedProxyNotGrantedMessage(ag.Spec.DefaultProxyRef.Name, proxyNS, ag.Namespace))
		}
		if missing {
			return r.setNotReady(ctx, &ag, gmcv2.ConditionDegraded, gmcv2.ReasonProxyNotFound,
				fmt.Sprintf("EgressProxy %q (defaultProxyRef) not found in namespace %q", ag.Spec.DefaultProxyRef.Name, proxyNS))
		}
		if proxyNS != ag.Namespace {
			// The AGC mounts the pool's CA from the share projection (§H.9), which the
			// EgressProxy reconciler writes only once this gateway exists to name the
			// pool. Provisioning before it lands would wedge the pod at ContainerCreating.
			var err error
			if proxyShare, err = r.projectedShareName(ctx, ag.Namespace, &p); err != nil {
				return ctrl.Result{}, err
			}
			if proxyShare == "" {
				res, err := r.setNotReady(ctx, &ag, gmcv2.ConditionDegraded, gmcv2.ReasonProxyShareNotGranted,
					fmt.Sprintf("EgressProxy %q in namespace %q grants namespace %q, but its CA has not yet been projected here as ConfigMap %q",
						p.Name, proxyNS, ag.Namespace, proxyShareConfigMapName(proxyNS, p.Name)))
				if err != nil {
					return res, err
				}
				res.RequeueAfter = proxyShareReprobeInterval
				return res, nil
			}
		}
		proxy = &p
	}

	// GHES private-CA trust: provisioning an AGC with a mount it cannot read wedges
	// the pod at ContainerCreating with no explanation, so an unresolvable
	// githubCABundleRef fails closed here instead. spec.tracing.caBundleRef does not: its
	// mount is optional and updateStatus reports it, because traces are telemetry.
	if caReason, caMsg, caErr := r.checkCABundle(ctx, ag.Namespace, "githubCABundleRef", ag.Spec.GitHubCABundleRef); caErr != nil {
		return ctrl.Result{}, caErr
	} else if caReason != "" {
		res, err := r.setNotReady(ctx, &ag, gmcv2.ConditionDegraded, caReason, caMsg)
		if err != nil {
			return res, err
		}
		// Polled rather than watched: watching a tenant ConfigMap would mean a
		// cluster-wide ConfigMap cache and the broad read grant that goes with it.
		res.RequeueAfter = caBundleReprobeInterval
		return res, nil
	}

	// Read the namespace's effective security profile (the source label the
	// NamespacePSAReconciler stamps PSA from) to thread SECURITY_PROFILE to the AGC.
	securityProfile, err := r.namespaceSecurityProfile(ctx, ag.Namespace)
	if err != nil {
		return ctrl.Result{}, err
	}

	if err := r.reconcileResources(ctx, &ag, proxy, proxyShare, securityProfile); err != nil {
		return r.setDegraded(ctx, &ag, err)
	}

	// Managed AGC right-sizing. Reconciled after the control-plane children so
	// the autoscaler's targetRef names an already-created Deployment, and kept out of
	// reconcileResources' step machinery because its interesting outcome is not an
	// error: an opt-in the cluster cannot satisfy (no VerticalPodAutoscaler CRD) comes
	// back as state for updateStatus to surface, never as a Degraded gateway. A real
	// apply failure (RBAC, apiserver) still degrades like any other child.
	autoscaler, err := r.applyOrPruneAGCAutoscaler(ctx, &ag)
	if err != nil {
		return r.setDegraded(ctx, &ag, &provisioningError{step: "AGC autoscaler", err: err})
	}

	res, err := r.updateStatus(ctx, &ag, proxy, autoscaler)
	if err != nil {
		return res, err
	}
	// A pool holding this namespace's attribution port releases it on a deadline,
	// and nothing this reconciler watches changes then, so the egress that port
	// needed is re-read once it has.
	remoteProxies, err := grantedRemoteProxies(ctx, r.Client, &ag)
	if err != nil {
		return res, err
	}
	if _, d, err := attributionEgress(ctx, r.Client, ag.Namespace, remoteProxies, r.nowFunc()()); err != nil {
		return res, err
	} else if d > 0 && (res.RequeueAfter == 0 || d < res.RequeueAfter) {
		res.RequeueAfter = d
	}
	if d := r.directEgressRecheckRequeue(proxy); d > 0 && (res.RequeueAfter == 0 || d < res.RequeueAfter) {
		res.RequeueAfter = d
	}
	// Polled for the reason the GitHub bundle is: nothing watches tenant ConfigMaps.
	if meta.IsStatusConditionTrue(ag.Status.Conditions, gmcv2.ConditionTracingCABundleUnresolved) &&
		(res.RequeueAfter == 0 || caBundleReprobeInterval < res.RequeueAfter) {
		res.RequeueAfter = caBundleReprobeInterval
	}
	return res, nil
}

// reconcileResources creates or patches every AGC control-plane child, each
// owner-referenced to the ActionsGateway. Failures are wrapped with the failing
// step so setDegraded can name it.
// proxy is nil for direct egress (§H.10). proxyShare names the projection holding its
// CA, empty for a proxy in ag's own namespace.
func (r *ActionsGatewayV2Reconciler) reconcileResources(ctx context.Context, ag *gmcv2.ActionsGateway, proxy *gmcv2.EgressProxy, proxyShare, securityProfile string) (retErr error) {
	log := logf.FromContext(ctx)
	var current string
	step := func(name string) { current = name; log.V(1).Info("reconcileResources step", "step", name) }
	defer func() {
		if retErr != nil {
			retErr = &provisioningError{step: current, err: retErr}
		}
	}()

	step("ServiceAccounts")
	if err := r.applyServiceAccount(ctx, ag, buildAGCServiceAccountV2(ag)); err != nil {
		return fmt.Errorf("AGC ServiceAccount: %w", err)
	}
	if err := r.applyServiceAccount(ctx, ag, buildWorkerServiceAccountV2(ag)); err != nil {
		return fmt.Errorf("worker ServiceAccount: %w", err)
	}

	step("AGC RoleBinding")
	if err := r.applyRoleBinding(ctx, ag, buildAGCRoleBindingV2(ag)); err != nil {
		return fmt.Errorf("AGC RoleBinding: %w", err)
	}

	step("ClusterRunnerTemplate ClusterRoleBinding")
	if err := r.applyClusterRunnerTemplateReaderBinding(ctx, ag); err != nil {
		return fmt.Errorf("ClusterRunnerTemplate ClusterRoleBinding: %w", err)
	}

	step("metrics TLS certs")
	if err := r.ensureMetricsCerts(ctx, ag); err != nil {
		return fmt.Errorf("metrics TLS certs: %w", err)
	}

	step("AGC Service")
	if err := r.applyService(ctx, ag, buildAGCServiceV2(ag)); err != nil {
		return fmt.Errorf("AGC Service: %w", err)
	}

	step("AGC ServiceMonitor")
	if err := r.applyOrPruneServiceMonitor(ctx, ag); err != nil {
		return fmt.Errorf("AGC ServiceMonitor: %w", err)
	}

	// Direct egress (proxy == nil) adds the GitHub-CIDR allowlist to the AGC policy and
	// to a policy selecting only direct-mode workers; proxied, both reach GitHub through
	// the proxy (§H.10). Either way egress stays DNS + GitHub (+ kube API).
	step("NetworkPolicies")
	direct := proxy == nil
	githubCIDRs := r.githubCIDRs()
	// Cross-namespace proxies (M4, §H.9) add one egress peer per granted provider
	// namespace. Computed here rather than in the builders so both policies see the
	// same set, and so a read failure fails the step instead of silently emitting a
	// policy missing a tenant's proxy.
	remoteProxies, err := grantedRemoteProxies(ctx, r.Client, ag)
	if err != nil {
		return fmt.Errorf("resolve cross-namespace proxy grants: %w", err)
	}
	workloadNP := buildWorkloadNetworkPolicyV2(ag, remoteProxies)
	directNP := buildDirectEgressNetworkPolicyV2(ag, githubCIDRs)
	agcNP := buildAGCNetworkPolicyV2(ag, r.APIServerCIDRs, githubCIDRs, direct, remoteProxies)
	attributes, _, err := attributionEgress(ctx, r.Client, ag.Namespace, remoteProxies, r.nowFunc()())
	if err != nil {
		return fmt.Errorf("resolve proxy failure attribution: %w", err)
	}
	if attributes {
		applyAttributionEgress(workloadNP, agcNP, remoteProxies)
	}
	// An empty cache means no /meta fetch yet; keep programmed egress rather than blank
	// GitHub until it lands. The workload policy is kept too: one an earlier GMC wrote
	// carries the GitHub rule, which bridges direct workers until directNP is filled.
	if direct && len(githubCIDRs) == 0 {
		r.preserveExistingEgress(ctx, ag.Namespace, workloadNP)
		r.preserveExistingEgress(ctx, ag.Namespace, agcNP)
		r.preserveExistingEgress(ctx, ag.Namespace, directNP)
	}
	// directNP goes first so that, on a GMC upgrade, the GitHub rule is in place before
	// the workload policy built by an earlier GMC loses it.
	if err := r.applyOrPruneDirectEgressPolicy(ctx, ag, direct, directNP); err != nil {
		return fmt.Errorf("direct-egress NetworkPolicy: %w", err)
	}
	if err := r.applyNetworkPolicy(ctx, ag, workloadNP); err != nil {
		return fmt.Errorf("workload NetworkPolicy: %w", err)
	}
	if err := r.applyNetworkPolicy(ctx, ag, agcNP); err != nil {
		return fmt.Errorf("AGC NetworkPolicy: %w", err)
	}

	step("OOM retry policy")
	oomPolicy, err := resolveOOMRetryPolicy(ctx, r, ag)
	if err != nil {
		return fmt.Errorf("resolving oomRetryPolicy: %w", err)
	}
	ag.Status.OOMRetryPolicy = oomPolicy

	step("AGC Deployment")
	var agcEgress *agcProxy
	if proxy != nil {
		agcEgress = &agcProxy{pool: proxy, shareConfigMap: proxyShare}
	}
	dep := buildAGCDeploymentV2(ag, r.AGCImage, agcEgress, securityProfile, r.AGCExtraEnv)
	applyWorkerSeparation(&dep.Spec.Template.Spec, r.WorkerSeparation)
	applyControlPlanePriorityClass(&dep.Spec.Template.Spec, r.ControlPlanePriorityClass)
	applyLoopLivenessCheck(&dep.Spec.Template.Spec, r.DisableLoopLivenessCheck)
	if err := r.applyDeployment(ctx, ag, dep); err != nil {
		return fmt.Errorf("AGC Deployment: %w", err)
	}
	return nil
}

// namespaceSecurityProfile returns the effective Pod Security Admission profile
// for the tenant namespace, read from its security-profile label (baseline when
// absent). The reconciler only reads it; the NamespacePSAReconciler owns stamping
// the PSA labels.
func (r *ActionsGatewayV2Reconciler) namespaceSecurityProfile(ctx context.Context, namespace string) (string, error) {
	var ns corev1.Namespace
	if err := r.Get(ctx, types.NamespacedName{Name: namespace}, &ns); err != nil {
		return "", fmt.Errorf("read namespace %q for security profile: %w", namespace, err)
	}
	return gmcv2.EffectiveSecurityProfile(ns.Labels[gmcv2.SecurityProfileLabel]), nil
}

// caBundleReprobeInterval is how often a gateway whose CA bundle ref does not
// resolve re-reads the ConfigMap. Short enough that applying the missing
// ConfigMap converges while the operator is still watching, and it only runs while
// the gateway is failed closed.
const caBundleReprobeInterval = time.Minute

// proxyShareReprobeInterval is how often a gateway waiting on a cross-namespace
// pool's share projection re-reads it. The projection is a tenant ConfigMap the
// GMC's pinned informer cannot see, so it is polled like the GHES CA bundle, but
// shorter: a new gateway's first reconcile almost always precedes it.
const proxyShareReprobeInterval = 10 * time.Second

// projectedShareName returns the name of ep's share ConfigMap in ns, or "" while there
// is none carrying a CA. It is read uncached for the same reason as checkCABundle.
//
// A gateway provisioned under the legacy name keeps it, so an upgrade neither waits for
// the current one nor rolls the AGC a second time to mount it.
func (r *ActionsGatewayV2Reconciler) projectedShareName(ctx context.Context, ns string, ep *gmcv2.EgressProxy) (string, error) {
	share, err := proxyprojection.Find(func(name string) (map[string]string, bool, error) {
		var cm corev1.ConfigMap
		if err := r.uncachedReader().Get(ctx, types.NamespacedName{Namespace: ns, Name: name}, &cm); err != nil {
			return nil, false, client.IgnoreNotFound(err)
		}
		return cm.Data, true, nil
	}, apinames.ProxyShare, ep.Namespace, ep.Name)
	if err != nil || share == nil || share.Data[shareCACertKey] == "" {
		return "", err
	}
	return share.Name, nil
}

// checkCABundle resolves one CA bundle ref. It returns a condition reason and message
// when the reference does not resolve, ("", "", nil) when it resolves or is unset, and
// an error only for an apiserver failure.
//
// The read is uncached: the GMC's cache holds no ConfigMaps.
//
// Parsing here rather than letting the AGC fail at startup is deliberate — a
// condition naming the ConfigMap is a better operator signal than a CrashLoopBackOff.
func (r *ActionsGatewayV2Reconciler) checkCABundle(ctx context.Context, namespace, field string, ref *gmcv2.LocalConfigMapReference) (string, string, error) {
	if ref == nil {
		return "", "", nil
	}
	var cm corev1.ConfigMap
	err := r.uncachedReader().Get(ctx, types.NamespacedName{Namespace: namespace, Name: ref.Name}, &cm)
	if apierrors.IsNotFound(err) {
		return gmcv2.ReasonCABundleNotFound,
			fmt.Sprintf("ConfigMap %q (%s) not found in namespace %q", ref.Name, field, namespace), nil
	}
	if err != nil {
		return "", "", err
	}
	bundle := cm.Data[caBundleKey]
	if bundle == "" {
		bundle = string(cm.BinaryData[caBundleKey])
	}
	if bundle == "" {
		return gmcv2.ReasonCABundleInvalid,
			fmt.Sprintf("ConfigMap %q (%s) has no %q key", ref.Name, field, caBundleKey), nil
	}
	if !x509.NewCertPool().AppendCertsFromPEM([]byte(bundle)) {
		return gmcv2.ReasonCABundleInvalid,
			fmt.Sprintf("ConfigMap %q (%s) key %q holds no PEM-encoded certificate", ref.Name, field, caBundleKey), nil
	}
	return "", "", nil
}

// ensureMetricsCerts ensures the per-tenant metrics mTLS bundle exists and is not
// near expiry, writing the server Secret (mounted into the AGC) and the scraper
// client Secret (published for monitoring). Mirrors v1's ensureMetricsCerts. A fresh
// issuance or a near-expiry rotation emits a Normal Event so the credential
// transition is visible in `kubectl describe`; the steady-state path (cert valid)
// returns early and emits nothing.
func (r *ActionsGatewayV2Reconciler) ensureMetricsCerts(ctx context.Context, ag *gmcv2.ActionsGateway) error {
	var serverSec corev1.Secret
	serverErr := r.Get(ctx, types.NamespacedName{Namespace: ag.Namespace, Name: metricsTLSSecretNameV2(ag)}, &serverSec)
	if serverErr != nil && !apierrors.IsNotFound(serverErr) {
		return serverErr
	}
	var clientSec corev1.Secret
	clientErr := r.Get(ctx, types.NamespacedName{Namespace: ag.Namespace, Name: metricsClientSecretNameV2(ag)}, &clientSec)
	if clientErr != nil && !apierrors.IsNotFound(clientErr) {
		return clientErr
	}

	transition := "issued"
	if !apierrors.IsNotFound(serverErr) && !apierrors.IsNotFound(clientErr) {
		transition = "rotated (near expiry)"
		if cert, err := parseCertPEM(serverSec.Data[corev1.TLSCertKey]); err == nil {
			if time.Until(cert.NotAfter) > metricsCertRenewBefore {
				return nil
			}
		}
	}

	bundle, err := generateMetricsCertsV2(ag.Namespace, agcNameV2(ag))
	if err != nil {
		return fmt.Errorf("generate metrics certs: %w", err)
	}
	if err := r.applyOwnedSecret(ctx, ag, buildMetricsTLSSecretV2(ag, bundle)); err != nil {
		return fmt.Errorf("metrics server Secret: %w", err)
	}
	if err := r.applyOwnedSecret(ctx, ag, buildMetricsClientSecretV2(ag, bundle)); err != nil {
		return fmt.Errorf("metrics client Secret: %w", err)
	}
	r.recordEvent(ag, corev1.EventTypeNormal, "MetricsCertificateIssued", "EnsureMetricsCerts",
		"%s per-tenant metrics mTLS certificate", transition)
	return nil
}

// applyOrPruneServiceMonitor reconciles the per-gateway AGC ServiceMonitor
// according to EnableServiceMonitor, mirroring the EgressProxy reconciler's: enabled
// creates/patches it, disabled best-effort deletes it. A NoMatch (CRD not installed)
// is downgraded to a Warning Event on apply and is success on delete, so a missing
// optional scrape prerequisite never blocks provisioning.
func (r *ActionsGatewayV2Reconciler) applyOrPruneServiceMonitor(ctx context.Context, ag *gmcv2.ActionsGateway) error {
	if !r.EnableServiceMonitor {
		sm := &unstructured.Unstructured{}
		sm.SetGroupVersionKind(serviceMonitorGVK)
		sm.SetNamespace(ag.Namespace)
		sm.SetName(agcServiceMonitorNameV2(ag))
		if err := r.Delete(ctx, sm); err != nil && !apierrors.IsNotFound(err) && !meta.IsNoMatchError(err) {
			return err
		}
		return nil
	}

	obj := &unstructured.Unstructured{}
	obj.SetGroupVersionKind(serviceMonitorGVK)
	desired := buildAGCServiceMonitorV2(ag)
	err := applyManagedChild(ctx, r.Client, r.Scheme, ag, obj, desired, func() error {
		spec, _, _ := unstructured.NestedMap(desired.Object, "spec")
		return unstructured.SetNestedMap(obj.Object, spec, "spec")
	})
	if meta.IsNoMatchError(err) {
		logf.FromContext(ctx).Info("skipping AGC ServiceMonitor: monitoring.coreos.com CRD not installed",
			"name", agcServiceMonitorNameV2(ag))
		r.recordEvent(ag, corev1.EventTypeWarning, "ServiceMonitorCRDMissing", "ApplyServiceMonitor",
			"ServiceMonitor scraping is enabled but the monitoring.coreos.com ServiceMonitor CRD is not installed; install the Prometheus Operator to enable AGC metrics scraping. Skipping %q.",
			agcServiceMonitorNameV2(ag))
		return nil
	}
	return err
}

// recordEvent emits a Kubernetes Event on the ActionsGateway when a Recorder is
// wired. The Recorder may be nil in unit tests, so callers go through here rather
// than dereferencing it directly (mirrors the AGC reconcilers' recordEvent).
func (r *ActionsGatewayV2Reconciler) recordEvent(ag *gmcv2.ActionsGateway, eventtype, reason, action, note string, args ...any) {
	if r.Recorder == nil {
		return
	}
	r.Recorder.Eventf(ag, nil, eventtype, reason, action, "%s", fmt.Sprintf(note, args...))
}

// conditionStatusValue returns the current status of the named condition, or the
// empty string when it is absent. It reads the value before a SetStatusCondition
// mutation so callers can detect a genuine status transition and emit an Event only
// on change rather than on every reconcile.
func conditionStatusValue(conds []metav1.Condition, condType string) metav1.ConditionStatus {
	if c := meta.FindStatusCondition(conds, condType); c != nil {
		return c.Status
	}
	return ""
}

// boolConditionStatus maps a boolean to the corresponding metav1.ConditionStatus.
func boolConditionStatus(b bool) metav1.ConditionStatus {
	if b {
		return metav1.ConditionTrue
	}
	return metav1.ConditionFalse
}

// --- apply helpers ---
//
// Most delegate to applyManagedChild (apply_helpers.go). applyOwnedSecret goes
// through applyManagedSecret instead, and the two binding helpers delete and
// recreate a binding whose roleRef changed. The v2 reconciler stamps a
// controller owner reference on every namespaced child; the sole exception is the
// cluster-scoped applyClusterRunnerTemplateReaderBinding, which cannot be owned by
// a namespaced ActionsGateway (see the ownerRef policy on applyManagedChild).

func (r *ActionsGatewayV2Reconciler) applyServiceAccount(ctx context.Context, ag *gmcv2.ActionsGateway, desired *corev1.ServiceAccount) error {
	return applyManagedChild(ctx, r.Client, r.Scheme, ag, &corev1.ServiceAccount{}, desired, nil)
}

func (r *ActionsGatewayV2Reconciler) applyRoleBinding(ctx context.Context, ag *gmcv2.ActionsGateway, desired *rbacv1.RoleBinding) error {
	obj := &rbacv1.RoleBinding{}
	err := applyManagedChild(ctx, r.Client, r.Scheme, ag, obj, desired, func() error {
		// roleRef is immutable; on a roleRef change the binding must be recreated.
		if obj.ResourceVersion != "" && obj.RoleRef != desired.RoleRef {
			return errRoleRefImmutable
		}
		obj.RoleRef = desired.RoleRef
		obj.Subjects = desired.Subjects
		return nil
	})
	if errors.Is(err, errRoleRefImmutable) {
		if delErr := r.Delete(ctx, obj); delErr != nil && !apierrors.IsNotFound(delErr) {
			return delErr
		}
		if refErr := setControllerOwner(ag, desired, r.Scheme); refErr != nil {
			return refErr
		}
		return r.Create(ctx, desired)
	}
	return err
}

// applyClusterRunnerTemplateReaderBinding creates or patches the per-gateway
// ClusterRoleBinding granting the AGC SA cluster-scoped read of ClusterRunnerTemplate.
// No owner reference: a cluster-scoped object cannot be owned by a namespaced
// ActionsGateway (the apiserver rejects the cross-scope ref and never GCs it), so
// reconcileDelete removes it explicitly.
func (r *ActionsGatewayV2Reconciler) applyClusterRunnerTemplateReaderBinding(ctx context.Context, ag *gmcv2.ActionsGateway) error {
	desired := buildClusterRunnerTemplateReaderBinding(ag)
	obj := &rbacv1.ClusterRoleBinding{}
	err := applyManagedChild(ctx, r.Client, r.Scheme, nil, obj, desired, func() error {
		// roleRef is immutable; on a roleRef change the binding must be recreated.
		if obj.ResourceVersion != "" && obj.RoleRef != desired.RoleRef {
			return errRoleRefImmutable
		}
		obj.RoleRef = desired.RoleRef
		obj.Subjects = desired.Subjects
		return nil
	})
	if errors.Is(err, errRoleRefImmutable) {
		if delErr := r.Delete(ctx, obj); delErr != nil && !apierrors.IsNotFound(delErr) {
			return delErr
		}
		return r.Create(ctx, desired)
	}
	return err
}

func (r *ActionsGatewayV2Reconciler) applyService(ctx context.Context, ag *gmcv2.ActionsGateway, desired *corev1.Service) error {
	obj := &corev1.Service{}
	return applyManagedChild(ctx, r.Client, r.Scheme, ag, obj, desired, func() error {
		// Preserve server-assigned Spec fields (ClusterIP); set only managed fields.
		obj.Spec.Type = desired.Spec.Type
		obj.Spec.Selector = desired.Spec.Selector
		obj.Spec.Ports = desired.Spec.Ports
		return nil
	})
}

// applyOrPruneDirectEgressPolicy applies desired for a direct gateway and deletes any
// left from a direct spell otherwise, so a gateway given a defaultProxyRef stops
// opening GitHub to its workers.
func (r *ActionsGatewayV2Reconciler) applyOrPruneDirectEgressPolicy(ctx context.Context, ag *gmcv2.ActionsGateway, direct bool, desired *networkingv1.NetworkPolicy) error {
	if direct {
		return r.applyNetworkPolicy(ctx, ag, desired)
	}
	var existing networkingv1.NetworkPolicy
	if err := r.Get(ctx, types.NamespacedName{Namespace: desired.Namespace, Name: desired.Name}, &existing); err != nil {
		return client.IgnoreNotFound(err)
	}
	if existing.Labels[gatewayComponentLabel] != ag.Name {
		return nil
	}
	return client.IgnoreNotFound(r.Delete(ctx, &existing))
}

func (r *ActionsGatewayV2Reconciler) applyNetworkPolicy(ctx context.Context, ag *gmcv2.ActionsGateway, desired *networkingv1.NetworkPolicy) error {
	obj := &networkingv1.NetworkPolicy{}
	return applyManagedChild(ctx, r.Client, r.Scheme, ag, obj, desired, func() error {
		obj.Spec = desired.Spec
		return nil
	})
}

// applyDeployment creates or patches the AGC Deployment. Replacing the whole Spec
// is safe here: no HPA targets the AGC (v2 moved the autoscaled proxy pool out to
// EgressProxy), so no other controller owns `.spec.replicas`. An HPA-targeted
// Deployment must not be applied this way — see assignHPATargetDeploymentSpec.
// The tolerated pod-template annotations survive the replace.
func (r *ActionsGatewayV2Reconciler) applyDeployment(ctx context.Context, ag *gmcv2.ActionsGateway, desired *appsv1.Deployment) error {
	obj := &appsv1.Deployment{}
	return applyManagedChild(ctx, r.Client, r.Scheme, ag, obj, desired, func() error {
		assignManagedDeploymentSpec(&obj.Spec, desired.Spec)
		return nil
	})
}

func (r *ActionsGatewayV2Reconciler) applyOwnedSecret(ctx context.Context, ag *gmcv2.ActionsGateway, desired *corev1.Secret) error {
	return applyManagedSecret(ctx, r.Client, r.Scheme, ag, desired)
}

// --- status ---

// updateStatus reads the AGC Deployment readiness and writes the uniform v2
// status/condition contract: Ready + AGCAvailable, observedGeneration, and a
// cleared CredentialUnavailable + Degraded (provisioning reached here). It also
// records the egress mode (proxyMode Proxied/Direct) and the advisory
// EgressUnattributed condition (True only in direct mode, §H.10). proxy is nil for
// direct egress. autoscaler carries the managed-VPA outcome for the advisory
// AGCAutoscalingUnavailable condition.
func (r *ActionsGatewayV2Reconciler) updateStatus(ctx context.Context, ag *gmcv2.ActionsGateway, proxy *gmcv2.EgressProxy, autoscaler agcAutoscalerState) (ctrl.Result, error) {
	var dep appsv1.Deployment
	agcReady := false
	if err := r.Get(ctx, types.NamespacedName{Namespace: ag.Namespace, Name: agcNameV2(ag)}, &dep); err == nil {
		agcReady = dep.Status.ReadyReplicas >= 1
	}
	now := metav1.Now()
	gen := ag.Generation

	// Snapshot the pre-reconcile status of the conditions whose transitions we surface
	// as Events, before the set() closure mutates them in place. Emitting only on a
	// genuine change keeps `kubectl describe` free of per-reconcile churn.
	prevReady := conditionStatusValue(ag.Status.Conditions, gmcv2.ConditionReady)
	prevRunnerSets := conditionStatusValue(ag.Status.Conditions, gmcv2.ConditionRunnerSetsDegraded)
	prevDegraded := conditionStatusValue(ag.Status.Conditions, gmcv2.ConditionDegraded)
	prevAutoscaling := conditionStatusValue(ag.Status.Conditions, gmcv2.ConditionAGCAutoscalingUnavailable)
	prevCollision := conditionStatusValue(ag.Status.Conditions, gmcv2.ConditionScaleSetNameCollision)
	set := func(condType string, status bool, reason, msg string) {
		s := metav1.ConditionFalse
		if status {
			s = metav1.ConditionTrue
		}
		meta.SetStatusCondition(&ag.Status.Conditions, metav1.Condition{
			Type: condType, Status: s, Reason: reason, Message: msg, LastTransitionTime: now, ObservedGeneration: gen,
		})
	}

	// Provisioning succeeded, so clear the abnormal conditions. The credential is
	// present for both methods — the mounted GitHub App Secret (possession) or the
	// projected Vault-auth identity (delegation).
	set(gmcv2.ConditionCredentialUnavailable, false, gmcv2.ReasonReconcileSucceeded, "credential is available")
	set(gmcv2.ConditionDegraded, false, gmcv2.ReasonReconcileSucceeded, "all AGC control-plane resources reconciled")

	// Egress mode (§H.10). Direct egress is an explicit, auditable status — not an
	// inferred absent field — paired with the advisory EgressUnattributed condition so
	// an operator sees at a glance that the AGC control plane has no per-tenant egress
	// IP identity (the property they opted out of by not setting defaultProxyRef). It
	// does not gate Ready: direct egress is a supported, NetworkPolicy-restricted mode.
	if proxy == nil {
		ag.Status.ProxyMode = gmcv2.ProxyModeDirect
		set(gmcv2.ConditionEgressUnattributed, true, gmcv2.ReasonDirectEgress,
			"no defaultProxyRef: AGC control-plane egress is direct (restricted to DNS + GitHub + the kube API) and has no per-tenant egress IP identity")
	} else {
		ag.Status.ProxyMode = gmcv2.ProxyModeProxied
		set(gmcv2.ConditionEgressUnattributed, false, gmcv2.ReasonProxiedEgress,
			fmt.Sprintf("AGC control-plane egress is attributed to EgressProxy %q", proxy.Name))
	}

	// Egress audit attribution: whether either half of the egress-attribution pair is off, so a
	// fleet-wide reader can tell which tenants' egress records resolve to no job. The
	// audit twin of EgressUnattributed above, and abnormal-is-True for the same reason it
	// is: True is expected on a gateway that never opted in, and it never gates Ready. A
	// switch being off entails the True; the False says the pair is configured, not that
	// anything downstream runs the join.
	auditReason, auditMsg := egressAuditAttribution(ag, proxy)
	set(gmcv2.ConditionEgressAuditUnattributed, auditReason != gmcv2.ReasonEgressAuditJoined,
		auditReason, auditMsg)

	// The collector's CA bundle, advisory: it does not gate Ready, since the AGC
	// runs without it and only its traces stop.
	tracingCAReason, tracingCAMsg, err := r.checkCABundle(ctx, ag.Namespace, "tracing.caBundleRef", ag.Spec.Tracing.CABundleRef)
	if err != nil {
		return ctrl.Result{}, err
	}
	if tracingCAReason == "" {
		set(gmcv2.ConditionTracingCABundleUnresolved, false, gmcv2.ReasonTracingCABundleResolved,
			"spec.tracing.caBundleRef is unset or resolves")
	} else {
		set(gmcv2.ConditionTracingCABundleUnresolved, true, tracingCAReason, tracingCAMsg)
	}

	// EgressRulesStale, advisory: it does not gate Ready.
	es := r.evalDirectEgressRulesStale(ctx, ag, proxy, now.Time)
	set(gmcv2.ConditionEgressRulesStale, es.stale, es.reason, es.message)

	// Managed AGC right-sizing. Advisory like EgressUnattributed: it never gates
	// Ready, because a gateway whose VerticalPodAutoscaler could not be created is
	// fully functional — it is running on its agcResources sizing, just not being
	// right-sized. The unavailable state is what an operator sees instead of a silent
	// no-op when they opt in on a cluster with no VPA CRDs installed.
	autoscalingMsg := "spec.agcAutoscaling is not set: the AGC is sized by spec.agcResources"
	autoscalingReason := gmcv2.ReasonAGCAutoscalingDisabled
	switch {
	case autoscaler.unavailable:
		autoscalingReason = gmcv2.ReasonVPACRDNotInstalled
		autoscalingMsg = fmt.Sprintf("spec.agcAutoscaling is set but the %s CRD is not installed in this cluster, so no VerticalPodAutoscaler was created for %q; the AGC runs on its spec.agcResources sizing. Install the Kubernetes vertical-pod-autoscaler (CRDs + recommender/updater/admission-controller) or remove spec.agcAutoscaling",
			verticalPodAutoscalerGVK.GroupKind().String(), agcVPAName(ag))
	case autoscaler.requested:
		autoscalingReason = gmcv2.ReasonAGCAutoscalingActive
		autoscalingMsg = fmt.Sprintf("VerticalPodAutoscaler %q manages the AGC container's resource requests in updateMode %s; limits stay as stamped from spec.agcResources",
			agcVPAName(ag), agcVPAUpdateMode(ag.Spec.AGCAutoscaling))
	}
	set(gmcv2.ConditionAGCAutoscalingUnavailable, autoscaler.unavailable, autoscalingReason, autoscalingMsg)

	agcReason := gmcv2.ReasonAGCReady
	agcMsg := "AGC Deployment has a ready replica"
	if !agcReady {
		agcReason = gmcv2.ReasonAGCNotReady
		agcMsg = "AGC Deployment has no ready replica yet"
	}
	set(gmcv2.ConditionAGCAvailable, agcReady, agcReason, agcMsg)

	// RunnerSetsDegraded rolls the health of the RunnerSets bound to this gateway
	// (spec.gatewayRef) up to the gateway's single pane, the v2 counterpart of
	// v1's RunnerGroupsDegraded rollup. Advisory like the v1 rollup — it does NOT gate
	// Ready, since the AGC control plane can be healthy while a tenant's RunnerSet is
	// impaired.
	rs := r.evalRunnerSetHealth(ctx, ag)
	set(gmcv2.ConditionRunnerSetsDegraded, rs.degraded, rs.reason, rs.message)

	// ScaleSetNameCollision reports a scale-set name shared across the gateway's GitHub
	// scope that admission never got to reject — see
	// evalScaleSetNameCollisions for which pairs those are and why this reports rather
	// than enforces. Advisory: it does not gate Ready. An unreadable inventory is left
	// as the last verdict rather than written False, so a scope is never reported clean
	// on a read that did not happen.
	collision := r.evalScaleSetNameCollisions(ctx, ag)
	if collision.observed {
		set(gmcv2.ConditionScaleSetNameCollision, collision.collided, collision.reason, collision.message)
	}

	readyReason := gmcv2.ReasonReady
	readyMsg := "AGC control plane is available"
	if !agcReady {
		readyReason = gmcv2.ReasonAGCNotReady
		readyMsg = "waiting for the AGC Deployment to become ready"
	}
	set(gmcv2.ConditionReady, agcReady, readyReason, readyMsg)

	ag.Status.ObservedGeneration = gen
	if err := r.Status().Update(ctx, ag); err != nil {
		if apierrors.IsConflict(err) {
			return ctrl.Result{RequeueAfter: statusConflictRequeue}, nil
		}
		return ctrl.Result{}, err
	}

	// Events for the meaningful transitions, emitted only after the status write lands
	// so a conflict-requeue does not double-fire (the next reconcile re-detects the
	// change against the freshly persisted status).
	if newReady := boolConditionStatus(agcReady); prevReady != newReady {
		if agcReady {
			r.recordEvent(ag, corev1.EventTypeNormal, gmcv2.ReasonReady, "Reconcile",
				"AGC control plane is available")
		} else {
			r.recordEvent(ag, corev1.EventTypeWarning, gmcv2.ReasonAGCNotReady, "Reconcile",
				"%s", readyMsg)
		}
	}
	// RunnerSetsDegraded rollup transition: a bound RunnerSet became impaired, or
	// the last impaired set recovered, on the gateway's single pane.
	if newRS := boolConditionStatus(rs.degraded); prevRunnerSets != newRS {
		etype := corev1.EventTypeNormal
		if rs.degraded {
			etype = corev1.EventTypeWarning
		}
		r.recordEvent(ag, etype, rs.reason, "Reconcile", "%s", rs.message)
	}
	// Degraded → recovered: provisioning failed on a prior reconcile and has now
	// succeeded (updateStatus is only reached when reconcileResources returned no error).
	if prevDegraded == metav1.ConditionTrue {
		r.recordEvent(ag, corev1.EventTypeNormal, gmcv2.ReasonReconcileSucceeded, "Reconcile",
			"AGC control-plane provisioning recovered")
	}
	// Managed autoscaling became (un)satisfiable: the operator opted in on a
	// cluster with no VPA CRD, or installed the autoscaler and the opt-in took effect.
	// A first-ever reconcile that lands on the (overwhelmingly common) not-opted-in
	// state is not a transition worth an Event — that would put one line of pure noise
	// on every gateway ever created — so the absent→False case is skipped and only a
	// genuine change of a previously recorded status, or the actionable unavailable
	// state itself, is announced.
	newAS := boolConditionStatus(autoscaler.unavailable)
	if firstObservation := prevAutoscaling == ""; prevAutoscaling != newAS && (!firstObservation || autoscaler.unavailable) {
		etype := corev1.EventTypeNormal
		if autoscaler.unavailable {
			etype = corev1.EventTypeWarning
		}
		r.recordEvent(ag, etype, autoscalingReason, "Reconcile", "%s", autoscalingMsg)
	}

	// A scale-set name became shared, or the last shared one was resolved. The
	// absent→False first observation is skipped like the autoscaling one above, but
	// absent→True is not: a gateway whose first-ever reconcile already sees the
	// collision is the upgrade case this exists for, and it is precisely the one nobody
	// is watching for a transition.
	if newCollision := boolConditionStatus(collision.collided); collision.observed && prevCollision != newCollision &&
		(prevCollision != "" || collision.collided) {
		etype := corev1.EventTypeNormal
		if collision.collided {
			etype = corev1.EventTypeWarning
		}
		r.recordEvent(ag, etype, collision.reason, "Reconcile", "%s", collision.message)
	}

	if !agcReady {
		return ctrl.Result{RequeueAfter: 15 * time.Second}, nil
	}
	if autoscaler.unavailable {
		// Re-probe for the CRD on a slow, bounded cadence. The opt-in is satisfiable the
		// moment an operator installs the vertical-pod-autoscaler, and nothing watchable
		// exists to signal that (the GMC deliberately does not watch CRDs), so the
		// gateway converges on its own — at a period that is a poll, not a hot loop.
		return ctrl.Result{RequeueAfter: agcAutoscalerReprobeInterval}, nil
	}
	return ctrl.Result{}, nil
}

// setNotReady records a fail-closed condition (CredentialUnavailable / ProxyNotFound)
// plus Ready=False with the same reason, before provisioning any children.
func (r *ActionsGatewayV2Reconciler) setNotReady(ctx context.Context, ag *gmcv2.ActionsGateway, condType, reason, msg string) (ctrl.Result, error) {
	// Warn once per transition into the fail-closed state (credential Secret missing or
	// defaultProxyRef'd proxy absent), read before SetStatusCondition mutates the slice.
	if conditionStatusValue(ag.Status.Conditions, condType) != metav1.ConditionTrue {
		r.recordEvent(ag, corev1.EventTypeWarning, reason, "Reconcile", "%s", msg)
	}
	now := metav1.Now()
	gen := ag.Generation
	meta.SetStatusCondition(&ag.Status.Conditions, metav1.Condition{
		Type: condType, Status: metav1.ConditionTrue, Reason: reason, Message: msg, LastTransitionTime: now, ObservedGeneration: gen,
	})
	meta.SetStatusCondition(&ag.Status.Conditions, metav1.Condition{
		Type: gmcv2.ConditionReady, Status: metav1.ConditionFalse, Reason: reason, Message: msg, LastTransitionTime: now, ObservedGeneration: gen,
	})
	ag.Status.ObservedGeneration = gen
	if err := r.Status().Update(ctx, ag); err != nil && !apierrors.IsConflict(err) {
		return ctrl.Result{}, err
	}
	return ctrl.Result{}, nil
}

// setDegraded records Degraded=True naming the failing step and returns the cause
// so the work item is retried with backoff (mirrors the EgressProxy reconciler).
func (r *ActionsGatewayV2Reconciler) setDegraded(ctx context.Context, ag *gmcv2.ActionsGateway, cause error) (ctrl.Result, error) {
	// Warn once per transition into Degraded, naming the failing provisioning step.
	if !meta.IsStatusConditionTrue(ag.Status.Conditions, gmcv2.ConditionDegraded) {
		r.recordEvent(ag, corev1.EventTypeWarning, gmcv2.ReasonProvisioningFailed, "Reconcile", "%s", cause.Error())
	}
	now := metav1.Now()
	gen := ag.Generation
	for _, t := range []string{gmcv2.ConditionDegraded, gmcv2.ConditionReady} {
		status := metav1.ConditionTrue
		if t == gmcv2.ConditionReady {
			status = metav1.ConditionFalse
		}
		meta.SetStatusCondition(&ag.Status.Conditions, metav1.Condition{
			Type: t, Status: status, Reason: gmcv2.ReasonProvisioningFailed,
			Message: cause.Error(), LastTransitionTime: now, ObservedGeneration: gen,
		})
	}
	ag.Status.ObservedGeneration = gen
	if err := r.Status().Update(ctx, ag); err != nil {
		if apierrors.IsConflict(err) {
			return ctrl.Result{RequeueAfter: statusConflictRequeue}, nil
		}
		return ctrl.Result{}, err
	}
	return ctrl.Result{}, cause
}

// egressAuditAttribution reports the EgressAuditUnattributed reason and message for a
// gateway and its resolved control-plane proxy (nil for direct egress), from the two
// halves of the egress-attribution pair: the gateway's own spec.auditLogging, which names
// the tenant and job that held a worker address, and the proxy's spec.auditLogging,
// which carries the source address to join on. ReasonEgressAuditJoined is the only
// cleared state; every other reason names the half to turn on, because that is the
// operator's next action.
//
// The shared-pool case and the per-RunnerSet twin are in the condition's own godoc
// (apiconditions.ConditionEgressAuditUnattributed).
func egressAuditAttribution(ag *gmcv2.ActionsGateway, proxy *gmcv2.EgressProxy) (reason, message string) {
	if proxy == nil {
		return gmcv2.ReasonDirectEgress,
			"no defaultProxyRef: AGC control-plane egress is direct, so no per-connection record attributes it. A bound RunnerSet naming its own spec.proxyRef reports its workers' egress on its own EgressAuditUnattributed condition"
	}
	// An empty value is the CRD default, so report it as Off rather than as "".
	effective := func(v string) string {
		if v == "" {
			return auditLoggingOff
		}
		return v
	}
	workerHalf := ag.Spec.AuditLogging == auditLoggingWorkerAddresses
	proxyHalf := proxy.Spec.AuditLogging == auditLoggingConnectionsWithSource
	switch {
	case workerHalf && proxyHalf:
		return gmcv2.ReasonEgressAuditJoined,
			fmt.Sprintf("spec.auditLogging is %s and EgressProxy %q logs %s: an egress audit record joins to this tenant and the job that held the address",
				auditLoggingWorkerAddresses, proxy.Name, auditLoggingConnectionsWithSource)
	case proxyHalf:
		return gmcv2.ReasonWorkerAuditDisabled,
			fmt.Sprintf("EgressProxy %q logs %s but this gateway's spec.auditLogging is %q: the source addresses it records name no tenant or job. Set spec.auditLogging: %s",
				proxy.Name, auditLoggingConnectionsWithSource, effective(ag.Spec.AuditLogging), auditLoggingWorkerAddresses)
	case workerHalf:
		return gmcv2.ReasonProxySourceAuditDisabled,
			fmt.Sprintf("spec.auditLogging is %s but EgressProxy %q logs %q: no egress record carries a source address to join on. Set that proxy's spec.auditLogging: %s",
				auditLoggingWorkerAddresses, proxy.Name, effective(proxy.Spec.AuditLogging), auditLoggingConnectionsWithSource)
	default:
		return gmcv2.ReasonEgressAuditDisabled,
			fmt.Sprintf("neither this gateway's spec.auditLogging nor EgressProxy %q's is on, so its egress is not attributable to a tenant or a job", proxy.Name)
	}
}

// runnerSetHealth carries the computed RunnerSetsDegraded rollup.
type runnerSetHealth struct {
	degraded bool
	reason   string
	message  string
}

// evalRunnerSetHealth aggregates the health of the RunnerSets bound to this
// ActionsGateway into the RunnerSetsDegraded rollup condition: True when at least
// one bound set is impaired, with the impaired sets and their tripped signals
// named in the message. A read failure or zero bound sets yields a healthy
// (False) rollup.
//
// RunnerSets are not owned by the gateway, so the binding is resolved by listing
// the namespace and matching spec.gatewayRef.name, the scoping the AGC applies
// server-side.
func (r *ActionsGatewayV2Reconciler) evalRunnerSetHealth(ctx context.Context, ag *gmcv2.ActionsGateway) runnerSetHealth {
	var rsList gmcv2.RunnerSetList
	if err := r.List(ctx, &rsList, client.InNamespace(ag.Namespace)); err != nil {
		return runnerSetHealth{
			reason:  gmcv2.ReasonAllRunnerSetsHealthy,
			message: fmt.Sprintf("could not read bound RunnerSets: %v", err),
		}
	}
	var bound int
	var impaired []string
	for i := range rsList.Items {
		rs := &rsList.Items[i]
		if rs.Spec.GatewayRef.Name != ag.Name {
			continue
		}
		bound++
		if tripped := runnerSetImpairments(rs.Status.Conditions); len(tripped) > 0 {
			impaired = append(impaired, fmt.Sprintf("%s (%s)", rs.Name, strings.Join(tripped, ", ")))
		}
	}
	if len(impaired) == 0 {
		return runnerSetHealth{
			reason:  gmcv2.ReasonAllRunnerSetsHealthy,
			message: fmt.Sprintf("all %d bound RunnerSet(s) healthy", bound),
		}
	}
	return runnerSetHealth{
		degraded: true,
		reason:   gmcv2.ReasonRunnerSetsImpaired,
		message:  fmt.Sprintf("%d of %d RunnerSet(s) impaired: %s", len(impaired), bound, strings.Join(impaired, "; ")),
	}
}

// runnerSetImpairments returns the tripped health signals that mark a bound RunnerSet
// as impaired for the RunnerSetsDegraded rollup: it cannot serve jobs. A set is
// impaired on either of two independent axes:
//
//  1. Its Ready condition is present and not True for a non-transient reason. The
//     benign startup reason NoActiveSessions is excluded.
//  2. Any condition in gmcv2.ImpairingConditionTypes is True. The listeners push
//     Degraded and RunnerVersionTooOld independently of Ready, so a set whose
//     sessions are all rejected as unauthorized converges to Ready=NoActiveSessions
//     with Degraded=True, which axis 1 alone would miss.
//
// The advisory conditions (RateLimited, the WorkerQuota ladder, EgressUnattributed,
// PossibleReapBlockingSidecar) are not in that set: they are trade-off or
// throughput signals, and including them would flap the rollup on normal operation.
func runnerSetImpairments(conditions []metav1.Condition) []string {
	var tripped []string
	if ready := meta.FindStatusCondition(conditions, gmcv2.ConditionReady); ready != nil &&
		ready.Status != metav1.ConditionTrue && ready.Reason != gmcv2.ReasonNoActiveSessions {
		tripped = append(tripped, fmt.Sprintf("%s=%s", gmcv2.ConditionReady, ready.Reason))
	}
	for _, t := range gmcv2.ImpairingConditionTypes() {
		if meta.IsStatusConditionTrue(conditions, t) {
			tripped = append(tripped, t)
		}
	}
	return tripped
}

// workerDrainTimeout bounds how long v2 teardown holds the gateway open waiting for
// the AGC to reap its tenant's worker pods. The AGC only has to observe the
// deletion timestamp through its cache and issue the deletes, so this is generous for
// the healthy path; its real job is to bound the unhealthy one, where no AGC is
// running to reap and every gateway deletion would otherwise pay the full wait.
//
// It sits deliberately under the 2m `kubectl delete --timeout` the e2e teardowns (and
// operators, by convention) give a gateway: a wait that outlasts the caller's budget
// turns the bounded case into a failed delete rather than a slow one.
const workerDrainTimeout = 90 * time.Second

// undrainedRunnerSets returns "<name> (N active, M pending)" for each RunnerSet bound
// to ag that still reports worker pods, in the same list-and-match-gatewayRef shape
// evalRunnerSetHealth uses — v2 RunnerSets are not owned by the gateway, so there are
// no owner labels to select on. A read failure yields nothing: teardown must not wedge
// on an unreadable list, and the deadline would release it anyway.
func (r *ActionsGatewayV2Reconciler) undrainedRunnerSets(ctx context.Context, ag *gmcv2.ActionsGateway) []string {
	var rsList gmcv2.RunnerSetList
	if err := r.List(ctx, &rsList, client.InNamespace(ag.Namespace)); err != nil {
		logf.FromContext(ctx).Error(err, "could not read bound RunnerSets for the teardown worker drain")
		return nil
	}
	var undrained []string
	for i := range rsList.Items {
		rs := &rsList.Items[i]
		if rs.Spec.GatewayRef.Name != ag.Name {
			continue
		}
		if rs.Status.ActiveJobs+rs.Status.PendingJobs > 0 {
			undrained = append(undrained, fmt.Sprintf("%s (%d active, %d pending)",
				rs.Name, rs.Status.ActiveJobs, rs.Status.PendingJobs))
		}
	}
	return undrained
}

// unreleasedRunnerSets names the RunnerSets bound to ag that still carry the AGC's
// finalizer. The AGC removes it from each once it sees the gateway terminating, and
// nothing else does, so a set left with one hangs when it is deleted. A read failure
// or a terminating namespace yields nothing, as in unreapedWorkerPods.
func (r *ActionsGatewayV2Reconciler) unreleasedRunnerSets(ctx context.Context, ag *gmcv2.ActionsGateway) []string {
	if terminating, err := r.namespaceTerminating(ctx, ag); err != nil || terminating {
		return nil
	}
	var rsList gmcv2.RunnerSetList
	if err := r.List(ctx, &rsList, client.InNamespace(ag.Namespace)); err != nil {
		logf.FromContext(ctx).Error(err, "could not read bound RunnerSets for the teardown finalizer wait")
		return nil
	}
	var names []string
	for i := range rsList.Items {
		rs := &rsList.Items[i]
		if rs.Spec.GatewayRef.Name == ag.Name && controllerutil.ContainsFinalizer(rs, gmcv2.RunnerSetFinalizer) {
			names = append(names, rs.Name)
		}
	}
	return names
}

// unreapedWorkerPods names the bound worker pods that carry no deletion timestamp.
// The AGC deletes every worker pod once it sees the gateway terminating, so a
// pod without one is a pod it has not reached yet. A finished pod is in no job count,
// yet it holds the workload NetworkPolicy until something deletes it. A read failure or
// a terminating namespace yields nothing, as in undrainedRunnerSets.
func (r *ActionsGatewayV2Reconciler) unreapedWorkerPods(ctx context.Context, ag *gmcv2.ActionsGateway) []string {
	if terminating, err := r.namespaceTerminating(ctx, ag); err != nil || terminating {
		return nil
	}
	pods, err := r.boundWorkerPods(ctx, ag)
	if err != nil {
		logf.FromContext(ctx).Error(err, "could not list worker pods for the teardown worker drain")
		return nil
	}
	var names []string
	for i := range pods {
		if pods[i].DeletionTimestamp.IsZero() {
			names = append(names, pods[i].Name)
		}
	}
	return names
}

// boundWorkerPods lists the pods, terminating ones included, that the workload
// NetworkPolicy selects and that belong to a RunnerSet bound to ag, or to one that
// no longer exists: a RunnerSet deleted with its gateway sheds its finalizer before
// its pods exit. It reads pod metadata uncached, through the namespace's
// gmc-tenant-secret-reader RoleBinding.
func (r *ActionsGatewayV2Reconciler) boundWorkerPods(ctx context.Context, ag *gmcv2.ActionsGateway) ([]metav1.PartialObjectMetadata, error) {
	var rsList gmcv2.RunnerSetList
	if err := r.List(ctx, &rsList, client.InNamespace(ag.Namespace)); err != nil {
		return nil, err
	}
	bound := map[string]bool{}
	for i := range rsList.Items {
		bound[rsList.Items[i].Name] = rsList.Items[i].Spec.GatewayRef.Name == ag.Name
	}
	pods := &metav1.PartialObjectMetadataList{}
	pods.SetGroupVersionKind(corev1.SchemeGroupVersion.WithKind("PodList"))
	if err := r.uncachedReader().List(ctx, pods, client.InNamespace(ag.Namespace),
		client.MatchingLabels{labelComponent: componentWorkload}); err != nil {
		return nil, err
	}
	var workers []metav1.PartialObjectMetadata
	for i := range pods.Items {
		set, ok := pods.Items[i].Labels[labelRunnerSetOwner]
		if !ok {
			continue
		}
		if mine, exists := bound[set]; mine || !exists {
			workers = append(workers, pods.Items[i])
		}
	}
	return workers, nil
}

// namespaceTerminating reports whether ag's namespace is being deleted. The namespace
// controller then deletes the workload NetworkPolicy and the pods itself, and revokes
// the reader binding the Pod list needs, so the teardown hold does not apply.
func (r *ActionsGatewayV2Reconciler) namespaceTerminating(ctx context.Context, ag *gmcv2.ActionsGateway) (bool, error) {
	var ns corev1.Namespace
	if err := r.uncachedReader().Get(ctx, types.NamespacedName{Name: ag.Namespace}, &ns); err != nil {
		return false, client.IgnoreNotFound(err)
	}
	return !ns.DeletionTimestamp.IsZero(), nil
}

// reconcileDelete tears down the per-gateway control plane fail-closed: every
// child is deleted explicitly and the finalizer stays until each is verifiably
// gone. Owner-reference GC would remove the namespaced children too, but a GC
// failure is never retried or surfaced, so a delete error or a lingering child
// retains the finalizer, emits a TeardownIncomplete event, and requeues. NotFound
// is success and every pass is idempotent.
//
// The ClusterRunnerTemplate ClusterRoleBinding is cluster-scoped and cannot carry
// an owner ref to a namespaced object, so this delete is its ONLY cleanup. The
// metrics mTLS Secrets are left to owner-ref GC, since the GMC holds no delete
// verb on secrets. RunnerSets are not owned and not deleted, but teardown holds
// until the AGC has reaped their worker pods and removed their finalizers. The
// sequence is in docs/design/04-operational-flows.md § 4.1.1.
func (r *ActionsGatewayV2Reconciler) reconcileDelete(ctx context.Context, ag *gmcv2.ActionsGateway) (ctrl.Result, error) {
	log := logf.FromContext(ctx)

	// Worker drain, before any child is deleted: this AGC is the only reaper of the
	// RunnerSets' worker pods and the only remover of their finalizers, so deleting it
	// first would strand both (docs/design/04-operational-flows.md § 4.1.1).
	undrained := r.undrainedRunnerSets(ctx, ag)
	if unreaped := r.unreapedWorkerPods(ctx, ag); len(unreaped) > 0 {
		undrained = append(undrained, "worker pods not yet deleted: "+strings.Join(unreaped, ", "))
	}
	if unreleased := r.unreleasedRunnerSets(ctx, ag); len(unreleased) > 0 {
		undrained = append(undrained, "RunnerSets still holding the "+gmcv2.RunnerSetFinalizer+" finalizer: "+strings.Join(unreleased, ", "))
	}
	if len(undrained) > 0 {
		if r.nowFunc()().Before(ag.DeletionTimestamp.Add(workerDrainTimeout)) {
			r.recordEvent(ag, corev1.EventTypeNormal, "WaitingForWorkerDrain", "ReconcileDelete",
				"Holding gateway teardown until the AGC reaps its worker pods and releases its RunnerSets: %s",
				strings.Join(undrained, ", "))
			return ctrl.Result{RequeueAfter: 5 * time.Second}, nil
		}
		// The AGC never got there: crashed, scaled to zero, or never healthy. Proceed
		// rather than hold its objects forever, and name what is left behind.
		r.recordEvent(ag, corev1.EventTypeWarning, "WorkerDrainTimeout", "ReconcileDelete",
			"The AGC did not finish within %s of deletion; tearing down anyway, so any pod still "+
				"running is orphaned until its spec.maxWorkerLifetime deadline, the workload "+
				"NetworkPolicy and this gateway's finalizer are kept until it is gone, and a RunnerSet "+
				"still holding its finalizer cannot finish deleting until a gateway of this name is back: %s",
			workerDrainTimeout, strings.Join(undrained, ", "))
	}

	var errs []error
	var lingering []string
	// del deletes one child and verifies it is gone. A delete error is collected;
	// a child that survives its (accepted) delete — held by a foreign finalizer —
	// is recorded as lingering so the finalizer is retained until it drains.
	del := func(obj client.Object, kind, ns, name string) {
		obj.SetNamespace(ns)
		obj.SetName(name)
		if err := r.Delete(ctx, obj); client.IgnoreNotFound(err) != nil {
			log.Error(err, "failed to delete resource during teardown", "kind", kind, "namespace", ns, "name", name)
			errs = append(errs, fmt.Errorf("%s %s: %w", kind, name, err))
			return
		}
		if err := r.uncachedReader().Get(ctx, types.NamespacedName{Namespace: ns, Name: name}, obj); err == nil {
			lingering = append(lingering, fmt.Sprintf("%s %s", kind, name))
		} else if client.IgnoreNotFound(err) != nil {
			errs = append(errs, fmt.Errorf("%s %s: %w", kind, name, err))
		}
	}

	ns := ag.Namespace
	// Managed VerticalPodAutoscaler. Owner-referenced, so GC would remove it too,
	// but teardown deletes and verifies it like every other child. On a cluster with no
	// autoscaling.k8s.io CRD there is nothing to tear down, and attempting the delete
	// would NoMatch-error and retain the cleanup finalizer forever — so the probe skips
	// it entirely. A probe failure is a real (transient) apiserver error and is collected.
	if installed, probeErr := r.vpaCRDInstalled(); probeErr != nil {
		errs = append(errs, fmt.Errorf("VerticalPodAutoscaler %s: %w", agcVPAName(ag), probeErr))
	} else if installed {
		vpa := &unstructured.Unstructured{}
		vpa.SetGroupVersionKind(verticalPodAutoscalerGVK)
		del(vpa, "VerticalPodAutoscaler", ns, agcVPAName(ag))
	}
	// The AGC ServiceMonitor is optional the same way, and probed the same way.
	if installed, probeErr := r.crdInstalled(serviceMonitorGVK); probeErr != nil {
		errs = append(errs, fmt.Errorf("ServiceMonitor %s: %w", agcServiceMonitorNameV2(ag), probeErr))
	} else if installed {
		sm := &unstructured.Unstructured{}
		sm.SetGroupVersionKind(serviceMonitorGVK)
		del(sm, "ServiceMonitor", ns, agcServiceMonitorNameV2(ag))
	}
	del(&rbacv1.ClusterRoleBinding{}, "ClusterRoleBinding", "", clusterRunnerTemplateReaderBindingName(ag))
	del(&appsv1.Deployment{}, "Deployment", ns, agcNameV2(ag))
	del(&corev1.Service{}, "Service", ns, agcNameV2(ag))
	del(&networkingv1.NetworkPolicy{}, "NetworkPolicy", ns, agcNameV2(ag))
	del(&networkingv1.NetworkPolicy{}, "NetworkPolicy", ns, directNPNameV2(ag))
	// The workload NetworkPolicy is the only egress restriction on a worker pod, so it
	// outlives every pod of this gateway's RunnerSets. The drain gate above
	// cannot vouch for that: the counts reach zero when the AGC issues its deletes,
	// while the kubelet runs each pod through the template's
	// terminationGracePeriodSeconds, and past the deadline the pods are not reaped at
	// all. A pod list that fails holds the policy too, except in a terminating
	// namespace, where the namespace controller removes both.
	if terminating, err := r.namespaceTerminating(ctx, ag); err != nil {
		errs = append(errs, fmt.Errorf("NetworkPolicy %s: reading namespace: %w", workloadNPNameV2(ag), err))
	} else if terminating {
		del(&networkingv1.NetworkPolicy{}, "NetworkPolicy", ns, workloadNPNameV2(ag))
	} else if workers, err := r.boundWorkerPods(ctx, ag); err != nil {
		errs = append(errs, fmt.Errorf("NetworkPolicy %s: listing worker pods: %w", workloadNPNameV2(ag), err))
	} else if len(workers) > 0 {
		names := make([]string, len(workers))
		for i := range workers {
			names[i] = workers[i].Name
		}
		lingering = append(lingering, fmt.Sprintf("NetworkPolicy %s (held for worker pods %s)",
			workloadNPNameV2(ag), strings.Join(names, ", ")))
	} else {
		del(&networkingv1.NetworkPolicy{}, "NetworkPolicy", ns, workloadNPNameV2(ag))
	}
	del(&rbacv1.RoleBinding{}, "RoleBinding", ns, agcNameV2(ag))
	del(&corev1.ServiceAccount{}, "ServiceAccount", ns, agcNameV2(ag))
	del(&corev1.ServiceAccount{}, "ServiceAccount", ns, workerSANameV2(ag))

	if len(errs) > 0 || len(lingering) > 0 {
		var detail []string
		if err := errors.Join(errs...); err != nil {
			detail = append(detail, err.Error())
		}
		if len(lingering) > 0 {
			detail = append(detail, "still present: "+strings.Join(lingering, ", "))
		}
		r.recordEvent(ag, corev1.EventTypeWarning, "TeardownIncomplete", "ReconcileDelete",
			"Gateway teardown could not confirm deletion of all owned resources in namespace %q; retaining the cleanup finalizer and requeuing until teardown is clean: %s",
			ns, strings.Join(detail, "; "))
		if len(errs) > 0 {
			// Returning the error requeues with backoff; the finalizer stays in place.
			return ctrl.Result{}, errors.Join(errs...)
		}
		// Every delete was accepted but a child is still draining (a foreign
		// finalizer holds it): poll until it is verifiably gone, like v1's
		// wait-for-RunnerGroups pass.
		return ctrl.Result{RequeueAfter: 5 * time.Second}, nil
	}

	// All owned resources are confirmed gone — remove the finalizer so the CR can
	// be garbage-collected. Re-read first so the Update targets the current version.
	if err := r.Get(ctx, types.NamespacedName{Namespace: ag.Namespace, Name: ag.Name}, ag); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	controllerutil.RemoveFinalizer(ag, gmcv2.ActionsGatewayFinalizer)
	return ctrl.Result{}, r.Update(ctx, ag)
}

// SetupWithManager wires the v2 ActionsGateway reconciler. It watches the children it
// applies, so one deleted or edited out of band is restored at once: the NetworkPolicies
// are the workers' only egress restriction. Not watched: the metrics Secrets, the
// ServiceMonitor, and the VerticalPodAutoscaler, whose CRD may be absent like the
// ServiceMonitor's. Credential Secret events arrive through SecretWatches
// (metadata-only, per tenant namespace).
func (r *ActionsGatewayV2Reconciler) SetupWithManager(mgr ctrl.Manager) error {
	c, err := ctrl.NewControllerManagedBy(mgr).
		For(&gmcv2.ActionsGateway{}).
		// Serialise reconciles explicitly, matching the v1 gateway reconciler:
		// the shared apply/cert helpers assume a single writer per
		// controller. Raising this requires auditing them for safety under
		// concurrent reconciles of distinct ActionsGateways first.
		WithOptions(controller.Options{MaxConcurrentReconciles: 1}).
		Owns(&appsv1.Deployment{}).
		Owns(&corev1.Service{}).
		Owns(&corev1.ServiceAccount{}).
		Owns(&rbacv1.RoleBinding{}).
		Owns(&networkingv1.NetworkPolicy{}).
		Watches(
			&rbacv1.ClusterRoleBinding{},
			handler.EnqueueRequestsFromMapFunc(clusterRunnerTemplateReaderBindingToActionsGateway),
		).
		Watches(
			&gmcv2.EgressProxy{},
			handler.EnqueueRequestsFromMapFunc(r.proxyToActionsGateways),
		).
		// Installing, upgrading or removing the oom-reporter re-resolves an Auto oomRetryPolicy.
		Watches(
			&admissionregistrationv1.ValidatingAdmissionPolicyBinding{},
			handler.EnqueueRequestsFromMapFunc(r.guardToActionsGateways),
		).
		// Watch bound RunnerSets so a child's health change refreshes the parent's
		// RunnerSetsDegraded rollup. The predicate drops the high-frequency
		// status churn (activeSessions/pendingJobs) that cannot move the rollup, so the
		// gateway only re-reconciles when a set's impaired signature actually changes.
		// RunnerSet status carries no secret material, so caching it is cheap.
		Watches(
			&gmcv2.RunnerSet{},
			handler.EnqueueRequestsFromMapFunc(r.runnerSetToActionsGateway),
			builder.WithPredicates(runnerSetImpairmentChanged()),
		).
		Named("actionsgateway-v2").
		Build(r)
	if err != nil {
		return err
	}
	if r.SecretWatches != nil {
		r.SecretWatches.AddSink(c, r.secretToActionsGateways)
	}
	return nil
}

// clusterRunnerTemplateReaderBindingToActionsGateway maps a per-gateway reader
// ClusterRoleBinding to its gateway by name, since a cluster-scoped object cannot carry
// the owner reference Owns matches on. Any other binding maps to no request.
func clusterRunnerTemplateReaderBindingToActionsGateway(_ context.Context, obj client.Object) []ctrl.Request {
	rest, ok := strings.CutPrefix(obj.GetName(), clusterRunnerTemplateReaderRole+".")
	if !ok {
		return nil
	}
	// A namespace name holds no dot, so the first one ends it.
	ns, name, ok := strings.Cut(rest, ".")
	if !ok {
		return nil
	}
	return []ctrl.Request{{NamespacedName: types.NamespacedName{Namespace: ns, Name: name}}}
}

// runnerSetToActionsGateway maps a RunnerSet event to the ActionsGateway it binds to
// via spec.gatewayRef (same namespace), so a child's health change refreshes the
// parent's RunnerSetsDegraded rollup promptly. A set with no gatewayRef.name
// maps to no request.
func (r *ActionsGatewayV2Reconciler) runnerSetToActionsGateway(_ context.Context, obj client.Object) []ctrl.Request {
	rs, ok := obj.(*gmcv2.RunnerSet)
	if !ok || rs.Spec.GatewayRef.Name == "" {
		return nil
	}
	return []ctrl.Request{{NamespacedName: types.NamespacedName{Namespace: rs.Namespace, Name: rs.Spec.GatewayRef.Name}}}
}

// runnerSetImpairmentChanged restricts the RunnerSet watch to the events that can move
// the RunnerSetsDegraded rollup: create, delete, and updates that change a set's
// impaired signature (its tripped health signals). RunnerSet status is written on
// nearly every AGC reconcile (activeSessions/pendingJobs), so without this the GMC
// would reconcile on high-frequency churn that cannot change the rollup — the v2
// counterpart of v1's runnerGroupImpairingConditionsChanged.
func runnerSetImpairmentChanged() predicate.Predicate {
	signature := func(obj client.Object) (string, bool) {
		rs, ok := obj.(*gmcv2.RunnerSet)
		if !ok {
			return "", false
		}
		return strings.Join(runnerSetImpairments(rs.Status.Conditions), "|"), true
	}
	return predicate.Funcs{
		CreateFunc:  func(event.CreateEvent) bool { return true },
		DeleteFunc:  func(event.DeleteEvent) bool { return true },
		GenericFunc: func(event.GenericEvent) bool { return false },
		UpdateFunc: func(e event.UpdateEvent) bool {
			oldSig, ok1 := signature(e.ObjectOld)
			newSig, ok2 := signature(e.ObjectNew)
			if !ok1 || !ok2 {
				return true
			}
			return oldSig != newSig
		},
	}
}

// secretToActionsGateways enqueues any v2 ActionsGateway in the Secret's namespace
// whose credentials.githubApp names it, so a credential Secret create/delete re-reconciles.
func (r *ActionsGatewayV2Reconciler) secretToActionsGateways(ctx context.Context, obj client.Object) []ctrl.Request {
	return r.gatewaysMatching(ctx, obj.GetNamespace(), func(ag *gmcv2.ActionsGateway) bool {
		return ag.Spec.GitHubAppSecretName() == obj.GetName()
	})
}

// proxyToActionsGateways enqueues any v2 ActionsGateway whose defaultProxyRef names
// this EgressProxy, in any namespace. The scan is cluster-wide because a grant or
// its withdrawal has to reach consumers in other namespaces (§H.9): a
// namespace-scoped list would leave a revoked gateway Ready with wiring it is no
// longer entitled to. The reference's namespace is compared as well as its name.
func (r *ActionsGatewayV2Reconciler) proxyToActionsGateways(ctx context.Context, obj client.Object) []ctrl.Request {
	var list gmcv2.ActionsGatewayList
	if err := r.List(ctx, &list); err != nil {
		return nil
	}
	var reqs []ctrl.Request
	for i := range list.Items {
		ag := &list.Items[i]
		ref := ag.Spec.DefaultProxyRef
		if ref == nil || ref.Name != obj.GetName() {
			continue
		}
		refNS := ref.Namespace
		if refNS == "" {
			refNS = ag.Namespace
		}
		if refNS != obj.GetNamespace() {
			continue
		}
		reqs = append(reqs, ctrl.Request{NamespacedName: types.NamespacedName{
			Namespace: ag.Namespace, Name: ag.Name,
		}})
	}
	return reqs
}

func (r *ActionsGatewayV2Reconciler) gatewaysMatching(ctx context.Context, ns string, match func(*gmcv2.ActionsGateway) bool) []ctrl.Request {
	var list gmcv2.ActionsGatewayList
	if err := r.List(ctx, &list, client.InNamespace(ns)); err != nil {
		return nil
	}
	var reqs []ctrl.Request
	for i := range list.Items {
		ag := &list.Items[i]
		if match(ag) {
			reqs = append(reqs, ctrl.Request{NamespacedName: types.NamespacedName{Namespace: ag.Namespace, Name: ag.Name}})
		}
	}
	return reqs
}
