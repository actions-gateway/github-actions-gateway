package controller

import (
	"context"
	"fmt"
	"time"

	gmcv2 "github.com/actions-gateway/github-actions-gateway/api/v2"
	appsv1 "k8s.io/api/apps/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// evalEgressProxyQuota computes the ProxyQuotaPressure (warning) and
// ProxyQuotaExceeded (error) conditions for a v2 EgressProxy (ported from the v1
// ActionsGateway). It delegates to the shared evalProxyPoolQuota, supplying the
// EgressProxy's namespace, maxReplicas, and per-replica proxy resources so the quota
// math stays identical across versions. Both conditions are advisory and do NOT gate
// Ready — the pool keeps serving at its current scale.
func (r *EgressProxyReconciler) evalEgressProxyQuota(ctx context.Context, ep *gmcv2.EgressProxy, proxyDep *appsv1.Deployment) proxyQuotaConditions {
	target := egressProxyMaxReplicas(ep)
	if !egressProxyManagedAutoscaling(ep) {
		// Bring-your-own autoscaler: spec.maxReplicas is inert and the GMC
		// cannot know the external scaler's ceiling, so predictive headroom is
		// measured to the Deployment's own desired count — Pressure fires only when
		// the namespace cannot fit what the external autoscaler currently asks for.
		// The observed-rejection (Exceeded) tier is scale-source agnostic.
		target = 0
		if proxyDep != nil && proxyDep.Spec.Replicas != nil {
			target = *proxyDep.Spec.Replicas
		}
	}
	return evalProxyPoolQuota(ctx, r, ep.Namespace, target, egressProxyResources(ep), proxyDep)
}

// egressUsesCIDRMode reports whether the EgressProxy's egress allowlist is expressed
// as GitHub CIDRs refreshed by the shared IP-range loop (the default mode) rather
// than a CNI-native FQDN policy. It also requires a managed NetworkPolicy: an unmanaged one
// is operator-maintained, not refreshed by this loop.
func egressUsesCIDRMode(ep *gmcv2.EgressProxy) bool {
	if ep.Spec.ManagedNetworkPolicy != nil && !*ep.Spec.ManagedNetworkPolicy {
		return false
	}
	return egressUsesCIDR(ep.Spec)
}

// evalEgressProxyEgressRulesStale computes the EgressRulesStale condition for a v2
// EgressProxy (ported from the v1 ActionsGateway): True when the CIDRs or the storage
// account names the pool carries, whichever it uses, were last read from GitHub longer
// ago than the staleness threshold, so they may have drifted from GitHub's. The two are
// timed apart because a /meta response can carry ranges and no accounts.
//
// It is also True, with its own reason, while the GMC holds none of what the pool
// carries: no ranges, or no storage account names. It is False for a pool that carries
// neither (an unmanaged policy with no CONNECT allowlist, or FQDN mode under
// --github-blob-egress=Wildcard) and when no cache is wired.
func (r *EgressProxyReconciler) evalEgressProxyEgressRulesStale(ep *gmcv2.EgressProxy, now time.Time) egressStale {
	cidrs, blobHosts := egressUsesCIDRMode(ep), r.usesPublishedBlobHosts(ep)
	if !cidrs && !blobHosts {
		return egressStale{reason: gmcv2.ReasonRefreshPending,
			message: "the egress allowlist carries nothing refreshed from GitHub's published data (unmanaged, or FQDN mode with the storage wildcard)"}
	}
	if r.IPCache == nil {
		return egressStale{reason: gmcv2.ReasonRefreshPending,
			message: "GitHub IP-range refresh has not run yet"}
	}
	threshold := r.egressStaleThreshold()
	var oldest time.Duration
	if cidrs {
		last, ok := r.IPCache.LastRefresh()
		if !ok {
			return egressStale{stale: true, reason: gmcv2.ReasonRefreshNeverSucceeded,
				message: "no GitHub IP-range refresh has succeeded, so the egress allowlist carries no GitHub ranges and GitHub egress is denied"}
		}
		oldest = now.Sub(last)
		if oldest > threshold {
			return egressStale{stale: true, reason: gmcv2.ReasonRefreshStalled,
				message: refreshStalledMessage(r.IPCache, oldest, threshold)}
		}
	}
	if blobHosts {
		namedAt, ok := r.IPCache.BlobHostsNamedAt()
		if !ok {
			return egressStale{stale: true, reason: gmcv2.ReasonRefreshNeverSucceeded,
				message: "no GitHub storage account names have loaded, so the hostname allowlist carries only the additional ones configured on the GMC, and uploads of job logs, results, caches and artifacts to any other are denied"}
		}
		age := now.Sub(namedAt)
		if age > threshold {
			return egressStale{stale: true, reason: gmcv2.ReasonRefreshStalled,
				message: fmt.Sprintf("GitHub last named its storage accounts %s ago, exceeding the %s staleness window; the last known list stays in force, and uploads to an account GitHub has added since are denied",
					age.Round(time.Minute), threshold)}
		}
		oldest = max(oldest, age)
	}
	return egressStale{reason: gmcv2.ReasonRefreshCurrent,
		message: fmt.Sprintf("GitHub egress allowlist refreshed %s ago", oldest.Round(time.Minute))}
}

// egressStaleThreshold returns the configured EgressRulesStale threshold, defaulting
// to DefaultEgressStaleThreshold when unset.
func (r *EgressProxyReconciler) egressStaleThreshold() time.Duration {
	if r.EgressStaleThreshold > 0 {
		return r.EgressStaleThreshold
	}
	return DefaultEgressStaleThreshold
}

// egressProxyEgressRecheckRequeue returns the cadence at which a Ready EgressProxy
// should be re-reconciled to keep its egress posture fresh, or 0 when there is
// nothing to re-check (a pool carrying nothing of ours, or CIDR mode without an IP
// cache).
// A fraction of the staleness window bounds detection and recovery
// latency.
//
// The recheck keeps EgressRulesStale fresh: a stalled refresh loop produces no event
// for this controller, so without a periodic requeue the condition would never flip.
// In the FQDN modes it also re-checks the CNI-native FQDN
// policy for out-of-band drift: the unstructured Cilium/Calico/GKE policy has no
// Owns() watch, so once Ready a deleted or edited policy would otherwise never be
// restored.
func (r *EgressProxyReconciler) egressProxyEgressRecheckRequeue(ep *gmcv2.EgressProxy) time.Duration {
	blobHosts := r.IPCache != nil && r.usesPublishedBlobHosts(ep)
	if ep.Spec.ManagedNetworkPolicy != nil && !*ep.Spec.ManagedNetworkPolicy && !blobHosts {
		return 0 // operator-maintained egress policy: nothing of ours to re-check
	}
	if egressUsesCIDR(ep.Spec) && r.IPCache == nil {
		return 0 // CIDR staleness is not evaluated without the shared cache
	}
	// Until the first fetch lands, poll briefly so RefreshNeverSucceeded clears with
	// it even if the refresh pass's NetworkPolicy patch, the usual wake, fails.
	if egressUsesCIDR(ep.Spec) {
		if _, ok := r.IPCache.LastRefresh(); !ok {
			return time.Minute
		}
	}
	if blobHosts {
		if _, ok := r.IPCache.BlobHostsNamedAt(); !ok {
			return time.Minute
		}
	}
	d := r.egressStaleThreshold() / 8
	if d < time.Minute {
		d = time.Minute
	}
	return d
}

// quotaToEgressProxies maps a ResourceQuota event to every EgressProxy in the same
// namespace, so a platform admin changing the namespace quota's .spec.hard refreshes
// the ProxyQuota{Pressure,Exceeded} conditions promptly instead of lagging
// until an unrelated child event.
func (r *EgressProxyReconciler) quotaToEgressProxies(ctx context.Context, obj client.Object) []ctrl.Request {
	var list gmcv2.EgressProxyList
	if err := r.List(ctx, &list, client.InNamespace(obj.GetNamespace())); err != nil {
		return nil
	}
	reqs := make([]ctrl.Request, 0, len(list.Items))
	for i := range list.Items {
		reqs = append(reqs, ctrl.Request{NamespacedName: types.NamespacedName{
			Namespace: list.Items[i].Namespace,
			Name:      list.Items[i].Name,
		}})
	}
	return reqs
}
