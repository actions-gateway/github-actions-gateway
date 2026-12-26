package controller

import (
	"context"
	"net"
	"testing"
	"time"

	gmcv2 "github.com/actions-gateway/github-actions-gateway/api/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func egressProxy(name string) *gmcv2.EgressProxy {
	return &gmcv2.EgressProxy{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: name},
		Spec: gmcv2.EgressProxySpec{
			MinReplicas: ptrInt32(1),
			MaxReplicas: ptrInt32(5),
		},
	}
}

// evalEgressProxyQuota must report ProxyQuotaExceeded from the proxy Deployment's
// ReplicaFailure "exceeded quota" condition and suppress the pressure warning while
// exceeded (mutually exclusive).
func TestEvalEgressProxyQuota_ExceededFromReplicaFailure(t *testing.T) {
	scheme := newV2MetricsScheme(t)
	fc := fake.NewClientBuilder().WithScheme(scheme).Build()
	r := &EgressProxyReconciler{Client: fc}

	ep := egressProxy("team-a")
	dep := &appsv1.Deployment{
		Status: appsv1.DeploymentStatus{
			Replicas: 2,
			Conditions: []appsv1.DeploymentCondition{{
				Type:    appsv1.DeploymentReplicaFailure,
				Status:  corev1.ConditionTrue,
				Message: `pods "team-a-proxy-x" is forbidden: exceeded quota: team-a`,
			}},
		},
	}

	qc := r.evalEgressProxyQuota(context.Background(), ep, dep)
	assert.True(t, qc.exceeded, "ReplicaFailure with 'exceeded quota' trips ProxyQuotaExceeded")
	assert.False(t, qc.pressure, "pressure is superseded while exceeded")
	assert.Equal(t, "Superseded", qc.pressureReason)
}

// evalEgressProxyQuota's warning tier must trip when the namespace ResourceQuota
// lacks headroom to grow the pool to maxReplicas.
func TestEvalEgressProxyQuota_PressureFromHeadroom(t *testing.T) {
	scheme := newV2MetricsScheme(t)
	quota := &corev1.ResourceQuota{
		ObjectMeta: metav1.ObjectMeta{Name: "rq", Namespace: "team-a"},
		Status: corev1.ResourceQuotaStatus{
			Hard: corev1.ResourceList{corev1.ResourcePods: resource.MustParse("3")},
			Used: corev1.ResourceList{corev1.ResourcePods: resource.MustParse("2")},
		},
	}
	fc := fake.NewClientBuilder().WithScheme(scheme).WithObjects(quota).Build()
	r := &EgressProxyReconciler{Client: fc}

	ep := egressProxy("team-a") // maxReplicas 5
	dep := &appsv1.Deployment{Status: appsv1.DeploymentStatus{Replicas: 1}}

	// Growing from 1 to 5 needs 4 more pods, but only 1 pod of headroom remains.
	qc := r.evalEgressProxyQuota(context.Background(), ep, dep)
	assert.True(t, qc.pressure, "insufficient pod headroom trips ProxyQuotaPressure")
	assert.Equal(t, "InsufficientQuotaHeadroom", qc.pressureReason)
	assert.False(t, qc.exceeded)
}

// With no ResourceQuota in the namespace, neither quota condition trips.
func TestEvalEgressProxyQuota_NoQuota(t *testing.T) {
	scheme := newV2MetricsScheme(t)
	fc := fake.NewClientBuilder().WithScheme(scheme).Build()
	r := &EgressProxyReconciler{Client: fc}

	qc := r.evalEgressProxyQuota(context.Background(), egressProxy("team-a"),
		&appsv1.Deployment{Status: appsv1.DeploymentStatus{Replicas: 1}})
	assert.False(t, qc.pressure)
	assert.False(t, qc.exceeded)
	assert.Equal(t, "NoQuota", qc.pressureReason)
}

// evalEgressProxyEgressRulesStale trips only when the shared IP cache's last refresh
// is older than the threshold, and stays "pending" (not an alarm) when the egress
// mode is not CIDR-refreshed or no refresh has happened yet.
func TestEvalEgressProxyEgressRulesStale(t *testing.T) {
	now := time.Now()

	t.Run("stale when last refresh exceeds threshold", func(t *testing.T) {
		cache := &IPRangeCache{}
		cache.MarkRefreshed(now.Add(-50 * time.Hour))
		r := &EgressProxyReconciler{IPCache: cache, EgressStaleThreshold: 49 * time.Hour}
		es := r.evalEgressProxyEgressRulesStale(egressProxy("team-a"), now)
		assert.True(t, es.stale)
		assert.Equal(t, gmcv2.ReasonRefreshStalled, es.reason)
	})

	t.Run("fresh when within threshold", func(t *testing.T) {
		cache := &IPRangeCache{}
		cache.MarkRefreshed(now.Add(-1 * time.Hour))
		r := &EgressProxyReconciler{IPCache: cache, EgressStaleThreshold: 49 * time.Hour}
		es := r.evalEgressProxyEgressRulesStale(egressProxy("team-a"), now)
		assert.False(t, es.stale)
		assert.Equal(t, gmcv2.ReasonRefreshCurrent, es.reason)
	})

	t.Run("stale when no refresh has ever succeeded", func(t *testing.T) {
		r := &EgressProxyReconciler{IPCache: &IPRangeCache{}, EgressStaleThreshold: 49 * time.Hour}
		es := r.evalEgressProxyEgressRulesStale(egressProxy("team-a"), now)
		assert.True(t, es.stale, "a CIDR policy with no ranges denies GitHub egress, so it must be reported (Q1228)")
		assert.Equal(t, gmcv2.ReasonRefreshNeverSucceeded, es.reason)
		assert.Contains(t, es.message, "GitHub egress is denied")
	})

	t.Run("current when seeded from the persisted copy", func(t *testing.T) {
		cache := &IPRangeCache{}
		require.True(t, cache.Seed([]net.IPNet{{IP: net.IPv4(140, 82, 112, 0), Mask: net.CIDRMask(20, 32)}},
			now.Add(-time.Hour), now.Add(48*time.Hour)))
		r := &EgressProxyReconciler{IPCache: cache, EgressStaleThreshold: 49 * time.Hour}
		es := r.evalEgressProxyEgressRulesStale(egressProxy("team-a"), now)
		assert.False(t, es.stale)
		assert.Equal(t, gmcv2.ReasonRefreshCurrent, es.reason)
	})

	fqdn := egressProxy("team-a")
	fqdn.Spec.EgressPolicyMode = gmcv2.EgressPolicyModeFQDN
	connect := egressProxy("team-a")
	connect.Spec.DestinationCIDRs = []string{"10.0.0.0/8"}
	for _, tc := range []struct {
		name       string
		ep         *gmcv2.EgressProxy
		blobEgress GitHubBlobEgress
		refreshed  time.Duration // age of the last refresh; zero is never
		blobHosts  []string
		namedAgo   time.Duration // age of blobHosts; zero is with the last refresh
		wantStale  bool
		wantReason string
		wantIn     string
	}{
		{"FQDN mode before any refresh", fqdn, "", 0, nil, 0, true, gmcv2.ReasonRefreshNeverSucceeded, "no GitHub storage account names"},
		{"FQDN mode refreshed without account names", fqdn, "", time.Hour, nil, 0, true, gmcv2.ReasonRefreshNeverSucceeded, "no GitHub storage account names"},
		{"FQDN mode refreshed", fqdn, "", time.Hour, []string{blobHostA}, 0, false, gmcv2.ReasonRefreshCurrent, "refreshed 1h"},
		{"FQDN mode past the threshold", fqdn, "", 50 * time.Hour, []string{blobHostA}, 0, true, gmcv2.ReasonRefreshStalled, "storage accounts 50h"},
		{"FQDN mode with the wildcard refreshes nothing", fqdn, GitHubBlobEgressWildcard, 0, nil, 0, false, gmcv2.ReasonRefreshPending, "nothing refreshed"},
		{"CIDR mode with a CONNECT allowlist needs the names", connect, "", time.Hour, nil, 0, true, gmcv2.ReasonRefreshNeverSucceeded, "no GitHub storage account names"},
		{"CIDR mode with a CONNECT allowlist before any refresh names the ranges", connect, "", 0, nil, 0, true, gmcv2.ReasonRefreshNeverSucceeded, "GitHub egress is denied"},
		{"CIDR mode without one does not", egressProxy("team-a"), "", time.Hour, nil, 0, false, gmcv2.ReasonRefreshCurrent, "refreshed 1h"},
		{"FQDN mode with frozen names and fresh ranges", fqdn, "", time.Hour, []string{blobHostA}, 50 * time.Hour, true, gmcv2.ReasonRefreshStalled, "storage accounts 50h"},
		{"CIDR mode with a CONNECT allowlist, frozen names and fresh ranges", connect, "", time.Hour, []string{blobHostA}, 50 * time.Hour, true, gmcv2.ReasonRefreshStalled, "storage accounts 50h"},
		{"CIDR mode without one ignores frozen names", egressProxy("team-a"), "", time.Hour, []string{blobHostA}, 50 * time.Hour, false, gmcv2.ReasonRefreshCurrent, "refreshed 1h"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cache := &IPRangeCache{}
			if tc.refreshed > 0 {
				cache.MarkRefreshed(now.Add(-tc.refreshed))
			}
			if tc.namedAgo == 0 {
				tc.namedAgo = tc.refreshed
			}
			cache.SetBlobHosts(tc.blobHosts, now.Add(-tc.namedAgo))
			r := &EgressProxyReconciler{IPCache: cache, EgressStaleThreshold: 49 * time.Hour, GitHubBlobEgress: tc.blobEgress}
			es := r.evalEgressProxyEgressRulesStale(tc.ep, now)
			assert.Equal(t, tc.wantStale, es.stale)
			assert.Equal(t, tc.wantReason, es.reason)
			assert.Contains(t, es.message, tc.wantIn)
		})
	}

	t.Run("pending for unmanaged NetworkPolicy", func(t *testing.T) {
		cache := &IPRangeCache{}
		cache.MarkRefreshed(now.Add(-50 * time.Hour))
		r := &EgressProxyReconciler{IPCache: cache, EgressStaleThreshold: 49 * time.Hour}
		ep := egressProxy("team-a")
		unmanaged := false
		ep.Spec.ManagedNetworkPolicy = &unmanaged
		es := r.evalEgressProxyEgressRulesStale(ep, now)
		assert.False(t, es.stale)
	})
}

// quotaToEgressProxies fans a ResourceQuota event out to every EgressProxy in the
// quota's namespace and none elsewhere.
func TestQuotaToEgressProxies(t *testing.T) {
	scheme := newV2MetricsScheme(t)
	fc := fake.NewClientBuilder().WithScheme(scheme).WithObjects(
		egressProxy("team-a"),
		&gmcv2.EgressProxy{ObjectMeta: metav1.ObjectMeta{Name: "second", Namespace: "team-a"}},
		&gmcv2.EgressProxy{ObjectMeta: metav1.ObjectMeta{Name: "other", Namespace: "team-b"}},
	).Build()
	r := &EgressProxyReconciler{Client: fc}

	quota := &corev1.ResourceQuota{ObjectMeta: metav1.ObjectMeta{Name: "rq", Namespace: "team-a"}}
	reqs := r.quotaToEgressProxies(context.Background(), quota)
	require.Len(t, reqs, 2, "both proxies in the quota's namespace map; the foreign-namespace one does not")
	names := []string{reqs[0].Name, reqs[1].Name}
	assert.ElementsMatch(t, []string{"team-a", "second"}, names)
}

// egressStaleThreshold falls back to the shared default when unset.
func TestEgressProxyEgressStaleThreshold_Default(t *testing.T) {
	r := &EgressProxyReconciler{}
	require.Equal(t, DefaultEgressStaleThreshold, r.egressStaleThreshold())
	r.EgressStaleThreshold = time.Hour
	require.Equal(t, time.Hour, r.egressStaleThreshold())
}

// egressProxyEgressRecheckRequeue returns a bounded cadence whenever the GMC manages
// the egress policy (CIDR staleness recheck, or FQDN CNI-policy drift recheck)
// and 0 when there is nothing to re-check.
func TestEgressProxyEgressRecheckRequeue(t *testing.T) {
	cidr := &EgressProxyReconciler{IPCache: &IPRangeCache{}, EgressStaleThreshold: 48 * time.Hour}
	assert.Equal(t, time.Minute, cidr.egressProxyEgressRecheckRequeue(egressProxy("team-a")),
		"until the first refresh succeeds, re-check every minute so RefreshNeverSucceeded clears with it")
	cidr.IPCache.MarkRefreshed(time.Now())
	assert.Equal(t, 6*time.Hour, cidr.egressProxyEgressRecheckRequeue(egressProxy("team-a")),
		"threshold/8 bounds the recheck cadence")

	noCache := &EgressProxyReconciler{EgressStaleThreshold: 48 * time.Hour}
	assert.Equal(t, time.Duration(0), noCache.egressProxyEgressRecheckRequeue(egressProxy("team-a")),
		"CIDR staleness is not evaluated without the shared IP cache")

	fqdn := egressProxy("team-a")
	fqdn.Spec.EgressPolicyMode = gmcv2.EgressPolicyModeFQDN
	assert.Equal(t, 6*time.Hour, noCache.egressProxyEgressRecheckRequeue(fqdn),
		"an FQDN-mode proxy re-checks CNI-policy drift on the same cadence, IP cache or not (Q326)")

	unfetched := &EgressProxyReconciler{IPCache: &IPRangeCache{}, EgressStaleThreshold: 48 * time.Hour}
	assert.Equal(t, time.Minute, unfetched.egressProxyEgressRecheckRequeue(fqdn),
		"an FQDN-mode proxy waits on the first refresh for its storage account names")
	unfetched.GitHubBlobEgress = GitHubBlobEgressWildcard
	assert.Equal(t, 6*time.Hour, unfetched.egressProxyEgressRecheckRequeue(fqdn),
		"with the wildcard it waits on nothing")

	unmanaged := egressProxy("team-a")
	unmanaged.Spec.EgressPolicyMode = gmcv2.EgressPolicyModeFQDN
	f := false
	unmanaged.Spec.ManagedNetworkPolicy = &f
	assert.Equal(t, time.Duration(0), cidr.egressProxyEgressRecheckRequeue(unmanaged),
		"an unmanaged egress policy is operator-maintained; nothing of ours to re-check")
}
