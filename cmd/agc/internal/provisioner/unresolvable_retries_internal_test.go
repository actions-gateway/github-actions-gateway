package provisioner

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// unresolvableTarget is a set that can be read but whose template no longer resolves.
type unresolvableTarget struct{ *stubTarget }

func (unresolvableTarget) Resolve(context.Context) (*ResolvedSpec, error) {
	return nil, errors.New("TemplateNotFound")
}

// TestUnresolvableSet_AParkedReRunReadsTheLiveBudget: maxEvictionRetries set to 0 after a
// re-run parked withholds it, though the set's template does not resolve at the release.
func TestUnresolvableSet_AParkedReRunReadsTheLiveBudget(t *testing.T) {
	for _, tc := range []struct {
		name                     string
		budget                   int
		wantReruns, wantWithheld int
	}{
		{"0", 0, 0, 1},
		{"2", 2, 1, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, api, stub, concluded, clock, _ := pendingFixture(t)
			parkOOM(p, unresolvableTarget{stub}, "pod-a")
			stub.spec.MaxEvictionRetries = tc.budget
			concluded.Store(true)
			clock.advance(10 * time.Minute)

			sweepPendingAndWait(t, p, context.Background(), 1)

			assert.EqualValues(t, tc.wantReruns, api.reruns.Load(), "re-runs requested")
			assert.EqualValues(t, tc.wantWithheld, testutil.ToFloat64(p.Metrics.EvictionRerunWithheld.WithLabelValues(
				"team-a", "gpu", recoveryCauseOOM, rerunWithheldReasonRetriesDisabled)))
		})
	}
}

// TestUnresolvableSet_AnAbandonedRunsReRunReadsTheLiveBudget is the same for a
// force-cancelled run whose capacity came back.
func TestUnresolvableSet_AnAbandonedRunsReRunReadsTheLiveBudget(t *testing.T) {
	for _, tc := range []struct {
		name       string
		budget     int
		wantParked int
	}{
		{"0", 0, 0},
		{"2", 2, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			p, api, stub, _, _ := jobsFixture(t, runJob{name: "build", conclusion: "cancelled"})
			target := unresolvableTarget{stub}
			api.conclude()
			require.NoError(t, p.recordSelfCancel(ctx, target, "4242", 1, nil))
			p.registerAbandonedRerun(ctx, target, "myorg", "myrepo", "4242", evictionTierScaleSet,
				rerunDisruption{key: "runner-gpu-build", job: "build", failedAttempt: 1}, discardLog)
			bound := scaleSetWorkerPod("runner-gpu-next", identityAnnotations())
			bound.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodScheduled, Status: corev1.ConditionTrue,
				LastTransitionTime: metav1.NewTime(time.Now().Add(time.Minute))}}
			require.NoError(t, p.Client.Create(ctx, bound))
			stub.spec.MaxEvictionRetries = tc.budget

			released := p.sweepAbandonedReruns(ctx)
			require.Len(t, released, 1, "capacity returned, so the wait ends")
			<-released[0]

			assert.Len(t, readLedger(t, p, target).Pending, tc.wantParked, "re-runs parked for the run")
		})
	}
}

// TestUnresolvableSet_TheReleaseKeepsTheRetryDelay: evictionRetryDelay is read off the set
// too, so a release is not hurried by a template that does not resolve.
func TestUnresolvableSet_TheReleaseKeepsTheRetryDelay(t *testing.T) {
	stub := &stubTarget{spec: &ResolvedSpec{EvictionRetryDelay: time.Minute}}
	p := &Provisioner{}
	assert.Equal(t, time.Minute, p.ownerEvictionRetryDelay(context.Background(), unresolvableTarget{stub}))
	assert.Zero(t, p.ownerEvictionRetryDelay(context.Background(), unresolvableTarget{&stubTarget{}}),
		"a set that cannot be read")
}
