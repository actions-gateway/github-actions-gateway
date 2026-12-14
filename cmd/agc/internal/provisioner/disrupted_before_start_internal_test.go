package provisioner

import (
	"context"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
)

// A worker preempted or evicted before any of its containers started ran no job, so its
// run is still in progress and refuses rerun-failed-jobs. It takes the abandoned arm:
// force-cancel the run, then re-run it once the set places a worker again.

func TestRecoverEvictedScaleSetWorkers_ANeverStartedVictimIsCancelledNotReRun(t *testing.T) {
	for name, lose := range map[string]func(*corev1.Pod) *corev1.Pod{
		"preempted": preemptedBeforeStart,
		"evicted":   evictedBeforeStart,
	} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			f := newAbandonedScaleSetFixture(t, http.StatusAccepted,
				lose(scaleSetWorkerPod("runner-gpu-job1", identityAnnotations())))

			done, err := f.p.RecoverEvictedScaleSetWorkers(ctx, f.target)
			require.NoError(t, err)
			<-done

			forceCancel, rerun := f.calls.snapshot()
			assert.Equal(t, []string{"/repos/myorg/myrepo/actions/runs/4242/force-cancel"}, forceCancel)
			assert.Empty(t, rerun, "the run is re-run once capacity returns, not now")
			_, waiting := f.p.peekAbandonedRerun(abandonedRerunKey{owner: f.target.Key(), runID: "4242"})
			assert.True(t, waiting, "the cancelled run waits for the capacity-gated re-run")
		})
	}
}

// TestRecoverEvictedScaleSetWorkers_AStartedVictimIsStillReRun is the control: a victim
// whose runner ran keeps the disruption path.
func TestRecoverEvictedScaleSetWorkers_AStartedVictimIsStillReRun(t *testing.T) {
	for name, lose := range map[string]func(*corev1.Pod) *corev1.Pod{
		"preempted": preempted,
		"evicted":   evicted,
	} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			f := newAbandonedScaleSetFixture(t, http.StatusCreated,
				lose(scaleSetWorkerPod("runner-gpu-job1", identityAnnotations())))

			done, err := f.p.RecoverEvictedScaleSetWorkers(ctx, f.target)
			require.NoError(t, err)
			releaseRecovery(t, ctx, f.p, done)

			forceCancel, rerun := f.calls.snapshot()
			assert.Empty(t, forceCancel)
			assert.Equal(t, []string{"/repos/myorg/myrepo/actions/runs/4242/rerun-failed-jobs"}, rerun)
		})
	}
}

// TestRecoverEvictedScaleSetWorkers_ANeverStartedVictimBesideAnIdleWorkerIsSpared: the
// victim was placed, so an idle worker of the set is not waiting on its capacity and can
// still take its job.
func TestRecoverEvictedScaleSetWorkers_ANeverStartedVictimBesideAnIdleWorkerIsSpared(t *testing.T) {
	ctx := context.Background()
	f := newAbandonedScaleSetFixture(t, http.StatusAccepted,
		preemptedBeforeStart(mintedWorker("job-a", "myorg/myrepo", "4242")),
		mintedWorker("job-c", "myorg/repo-c", "333"))

	done, err := f.p.RecoverEvictedScaleSetWorkers(ctx, f.target)
	require.NoError(t, err)
	<-done

	forceCancel, rerun := f.calls.snapshot()
	assert.Empty(t, forceCancel)
	assert.Empty(t, rerun)
}

// TestDisruptedBeforeStart_ExcludesTheAGCsOwnDelete: the reaper's own delete reaches the
// abandoned arm through its hook, so the scan must not take it a second time.
func TestDisruptedBeforeStart_ExcludesTheAGCsOwnDelete(t *testing.T) {
	pod := preemptedBeforeStart(scaleSetWorkerPod("p", identityAnnotations()))
	pod.Annotations[AnnotationDeletionReason] = "pending_deadline"

	_, ok := disruptedBeforeStart(pod)
	assert.False(t, ok)
	_, disrupted := disruptionAwaitingRecovery(pod)
	assert.False(t, disrupted)
}

// TestRecoverEvictedScaleSetWorkers_ANeverStartedVictimAtZeroRetriesIsNotCancelled: with
// re-runs off, nothing would re-run what a force-cancel ends, so the run is left alone.
func TestRecoverEvictedScaleSetWorkers_ANeverStartedVictimAtZeroRetriesIsNotCancelled(t *testing.T) {
	for name, lose := range map[string]func(*corev1.Pod) *corev1.Pod{
		"preempted": preemptedBeforeStart,
		"evicted":   evictedBeforeStart,
	} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			f := newAbandonedScaleSetFixture(t, http.StatusAccepted,
				lose(scaleSetWorkerPod("runner-gpu-job1", identityAnnotations())))
			f.target.spec.MaxEvictionRetries = 0

			done, err := f.p.RecoverEvictedScaleSetWorkers(ctx, f.target)
			require.NoError(t, err)
			<-done

			forceCancel, rerun := f.calls.snapshot()
			assert.Empty(t, forceCancel, "at maxEvictionRetries 0 the run is not force-cancelled")
			assert.Empty(t, rerun)
			_, waiting := f.p.peekAbandonedRerun(abandonedRerunKey{owner: f.target.Key(), runID: "4242"})
			assert.False(t, waiting)
		})
	}
}
