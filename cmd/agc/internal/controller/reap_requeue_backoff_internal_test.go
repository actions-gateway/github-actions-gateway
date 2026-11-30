package controller

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/workqueue"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

func backoffTestRequest() reconcile.Request {
	return reconcile.Request{NamespacedName: types.NamespacedName{Namespace: "tenant", Name: "group"}}
}

// TestReconcileRateLimiter_RetryDelayStaysBounded pins the reaper's liveness
// guarantee at the work queue: however long a run of reconcile errors lasts, the next
// attempt is never more than retryBackoffCap away. See retryBackoffCap for why the
// rate-limited retry is the only carrier a reap deadline has left.
func TestReconcileRateLimiter_RetryDelayStaysBounded(t *testing.T) {
	rl := reconcileRateLimiter()
	req := backoffTestRequest()

	var worst time.Duration
	for i := 0; i < 64; i++ {
		if d := rl.When(req); d > worst {
			worst = d
		}
	}
	require.Equal(t, retryBackoffCap, worst,
		"64 consecutive reconcile errors must not push the retry past retryBackoffCap")

	// What the cap replaced, so the size of the gap is on the record: the same
	// run of failures against client-go's default escalates two orders of
	// magnitude further, which is how long a stuck-Pending worker could hold its
	// concurrency slot past pendingPodDeadline.
	def := workqueue.DefaultTypedControllerRateLimiter[reconcile.Request]()
	var defWorst time.Duration
	for i := 0; i < 64; i++ {
		if d := def.When(req); d > defWorst {
			defWorst = d
		}
	}
	require.Greater(t, defWorst, retryBackoffCap,
		"the default limiter is what this cap exists to replace")
}

// TestReconcileRateLimiter_RampAndForgetUnchanged pins the two properties the
// cap must not disturb: retries still start fast and grow, and a successful
// reconcile still clears the item's failure count.
func TestReconcileRateLimiter_RampAndForgetUnchanged(t *testing.T) {
	rl := reconcileRateLimiter()
	req := backoffTestRequest()

	first := rl.When(req)
	second := rl.When(req)
	require.Less(t, first, time.Second, "the first retry after an error is immediate-ish")
	require.Greater(t, second, first, "consecutive failures back off exponentially")

	for i := 0; i < 64; i++ {
		rl.When(req)
	}
	rl.Forget(req)
	require.Equal(t, first, rl.When(req),
		"a successful reconcile resets the item's failure count")
}
