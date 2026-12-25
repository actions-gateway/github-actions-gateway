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
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

// Recovering a scale-set worker that was already gone when the AGC came back.
//
// Every arm of the disruption scan reads its discriminator off a pod that still exists,
// and preemption and drain both DELETE their victim — so an AGC down across that window
// issues no re-run at all. These tests pin the replacement record (the listener's
// persisted in-flight set) and, just as importantly, the four ways it must NOT fire: on
// a worker whose pod is still there, more than once per process, on a scan that could
// not read the cluster, and on a record this process's own listener wrote after the
// verdict was taken.

// orphan builds an in-flight record as the listener persists one, for the job whose
// worker pod recoveryFixture's helpers name.
func orphan(jobID string) OrphanedWorker {
	return OrphanedWorker{JobID: jobID, Owner: "myorg", Repository: "myrepo", RunID: "4242"}
}

// TestRecoverOrphanedScaleSetWorkers_AHumansReRunIsLeftAlone: while the AGC was down
// somebody re-ran the run its record names, so the job is not re-run again. The record's
// assignment time is what dates the job to the earlier attempt.
func TestRecoverOrphanedScaleSetWorkers_AHumansReRunIsLeftAlone(t *testing.T) {
	now := time.Now()
	for _, tc := range []struct {
		name       string
		assignedAt time.Time
		wantReruns int64
	}{
		{"assigned before the re-run", now.Add(-time.Hour), 0},
		{"assigned by the re-run", now.Add(-9 * time.Minute), 1},
		{"a record with no assignment time", time.Time{}, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			api := &futilityAPI{run: secondAttempt(now, nil), jobs: []map[string]any{ranInAttempt(now, "build", "gpu-new", "failure")}}
			p, target := futilityFixture(t, api)
			target.spec = &ResolvedSpec{MaxEvictionRetries: 2}
			w := orphan("job1")
			w.AssignedAt = tc.assignedAt

			done, err := p.RecoverOrphanedScaleSetWorkers(context.Background(), target, []OrphanedWorker{w})
			require.NoError(t, err)
			releaseRecovery(t, context.Background(), p, done)

			assert.Equal(t, tc.wantReruns, api.reruns.Load())
			if tc.wantReruns == 0 {
				assertWithheld(t, p, target, api, recoveryCauseVanished, rerunWithheldReasonAlreadyRerun, false)
			}
		})
	}
}

// TestRecoverOrphanedScaleSetWorkers_RerunsAWorkerThatIsGone is the headline behaviour:
// the run behind a worker pod that no longer exists is re-run, even though
// the pod was the only record of the disruption.
func TestRecoverOrphanedScaleSetWorkers_RerunsAWorkerThatIsGone(t *testing.T) {
	ctx := context.Background()
	// No pods: the preempted worker was torn down while this AGC was not running.
	p, target, m, rerunCount, paths := recoveryFixture(t)

	done, err := p.RecoverOrphanedScaleSetWorkers(ctx, target, []OrphanedWorker{orphan("job1")})
	require.NoError(t, err)
	releaseRecovery(t, ctx, p, done)

	require.Equal(t, int64(1), rerunCount.Load(), "the run whose worker vanished must be re-run exactly once")
	select {
	case path := <-paths:
		assert.Equal(t, "/repos/myorg/myrepo/actions/runs/4242/rerun-failed-jobs", path)
	default:
		t.Fatal("rerun API path was not recorded")
	}

	// Reported under its own cause: which of preemption, drain or node loss took the
	// worker is exactly what the missing pod no longer says, so the counter must not
	// claim one of them.
	assert.Equal(t, float64(1),
		testutil.ToFloat64(m.EvictionRetries.WithLabelValues("team-a", "gpu", recoveryCauseVanished)))
	assert.Equal(t, float64(0),
		testutil.ToFloat64(m.EvictionRetries.WithLabelValues("team-a", "gpu", recoveryCausePreemption)))
	assert.Contains(t, target.events, "OrphanedWorkerRecovered",
		"a lost worker must be visible in kubectl describe, not only in the log")
}

// TestRecoverOrphanedScaleSetWorkers_LeavesAnAlreadyRecoveredWorkerAlone pins the
// second discriminator, added with the durable claim. A worker pod that is gone
// is not necessarily one nobody recovered: a disruption a previous process claimed is
// re-run at once, while the job's conclusion — the only thing that retires the in-flight
// entry — arrives from GitHub seconds later and can miss that process entirely. Without
// the ledger read, that entry looks exactly like a worker lost unobserved, and the run
// spends a second slot of its budget for one disruption.
func TestRecoverOrphanedScaleSetWorkers_LeavesAnAlreadyRecoveredWorkerAlone(t *testing.T) {
	ctx := context.Background()
	p, target, _, rerunCount, _ := recoveryFixture(t)

	// The previous process's claim, which survives both the pod and the process.
	require.NoError(t, p.claimDisruptionRecovery(ctx, target, scaleSetPodName("gpu", "job1"), "", recoveryCauseDeletion, nil))

	done, err := p.RecoverOrphanedScaleSetWorkers(ctx, target,
		[]OrphanedWorker{orphan("job1"), orphan("job2")})
	require.NoError(t, err)
	releaseRecovery(t, ctx, p, done)

	assert.Equal(t, int64(1), rerunCount.Load(),
		"only the entry with no claim behind it may be re-run; the claimed one was already recovered")
}

// TestRecoverOrphanedScaleSetWorkers_LeavesALiveWorkerAlone is the discriminator itself.
// A job still running, and a job that genuinely failed and is sitting in PodFailed until
// the reaper takes it, both still HAVE their pod — and re-running either would be the
// retry loop the design refuses.
func TestRecoverOrphanedScaleSetWorkers_LeavesALiveWorkerAlone(t *testing.T) {
	ctx := context.Background()
	running := scaleSetWorkerPod(scaleSetPodName("gpu", "job1"), identityAnnotations())
	running.Status.Phase = corev1.PodRunning
	failed := scaleSetWorkerPod(scaleSetPodName("gpu", "job2"), identityAnnotations())
	failed.Status.Phase = corev1.PodFailed
	p, target, m, rerunCount, _ := recoveryFixture(t, running, failed)

	done, err := p.RecoverOrphanedScaleSetWorkers(ctx, target,
		[]OrphanedWorker{orphan("job1"), orphan("job2")})
	require.NoError(t, err)
	releaseRecovery(t, ctx, p, done)

	assert.Equal(t, int64(0), rerunCount.Load(), "a worker whose pod is still there is the live path's to handle")
	assert.Equal(t, float64(0),
		testutil.ToFloat64(m.EvictionRetries.WithLabelValues("team-a", "gpu", recoveryCauseVanished)))
	assert.NotContains(t, target.events, "OrphanedWorkerRecovered")
}

// TestRecoverOrphanedScaleSetWorkers_RunsOncePerProcess is what makes it safe to call
// from a reconcile that runs continuously. The stored record is not retired by this scan
// — only the listener retires it, on the job's conclusion — so without the claim every
// reconcile until then would spend another slot of the run's retry budget.
func TestRecoverOrphanedScaleSetWorkers_RunsOncePerProcess(t *testing.T) {
	ctx := context.Background()
	p, target, _, rerunCount, _ := recoveryFixture(t)

	for range 3 {
		done, err := p.RecoverOrphanedScaleSetWorkers(ctx, target, []OrphanedWorker{orphan("job1")})
		require.NoError(t, err)
		releaseRecovery(t, ctx, p, done)
	}

	assert.Equal(t, int64(1), rerunCount.Load(), "the startup scan must not repeat on later reconciles")
}

// TestRecoverOrphanedScaleSetWorkers_UnreadableClusterRecoversNothingAndRetries is the
// asymmetry this scan carries and the disruption scan does not: its verdict is driven by
// a pod NOT being listed, so a List that failed must recover nothing at all — and must
// leave the question open rather than count as the one scan this process gets.
func TestRecoverOrphanedScaleSetWorkers_UnreadableClusterRecoversNothingAndRetries(t *testing.T) {
	ctx := context.Background()
	listErr := errors.New("apiserver unavailable")
	failing := true
	p, target, _, rerunCount, _ := recoveryFixtureWith(t, interceptor.Funcs{
		List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
			if failing {
				return listErr
			}
			return c.List(ctx, list, opts...)
		},
	})

	_, err := p.RecoverOrphanedScaleSetWorkers(ctx, target, []OrphanedWorker{orphan("job1")})
	require.ErrorIs(t, err, listErr)
	require.Equal(t, int64(0), rerunCount.Load(), "an unreadable cluster is not evidence that a worker is gone")

	// The claim was released, so the next reconcile takes the scan the failure cost.
	failing = false
	done, err := p.RecoverOrphanedScaleSetWorkers(ctx, target, []OrphanedWorker{orphan("job1")})
	require.NoError(t, err)
	releaseRecovery(t, ctx, p, done)
	assert.Equal(t, int64(1), rerunCount.Load(), "a failed scan must be retried, not silently skipped for the process")
}

// TestRecoverOrphanedScaleSetWorkers_SpendsTheSharedRetryBudget pins that this cause
// draws on the same per-run budget as every other one. A run alternately
// disrupted and orphaned must not get two budgets.
func TestRecoverOrphanedScaleSetWorkers_SpendsTheSharedRetryBudget(t *testing.T) {
	ctx := context.Background()
	p, target, m, rerunCount, _ := recoveryFixture(t)
	target.spec.MaxEvictionRetries = 1

	// Spend the run's only slot on an ordinary eviction first, in an earlier attempt
	// than the orphan's, so the orphan's disruption is not merged into it.
	spent := p.handleEviction(ctx, target, "myorg", "myrepo", "4242", p.logForKey(target.key),
		1, 0, evictionTierScaleSet, recoveryCauseEviction, rerunDisruption{key: "runner-gpu-evicted", failedAttempt: 1})
	<-spent
	require.Equal(t, int64(1), rerunCount.Load())

	done, err := p.RecoverOrphanedScaleSetWorkers(ctx, target, []OrphanedWorker{orphan("job1")})
	require.NoError(t, err)
	releaseRecovery(t, ctx, p, done)

	assert.Equal(t, int64(1), rerunCount.Load(), "the orphan recovery must not get a budget of its own")
	assert.Equal(t, float64(1),
		testutil.ToFloat64(m.EvictionRetriesExhausted.WithLabelValues("team-a", "gpu", recoveryCauseVanished)))
}

// TestRecoverOrphanedScaleSetWorkers_EmptySetSpendsTheClaim is the dating rule:
// the verdict is about the PROCESS, so the first reading takes it whether or not the set
// is empty. A later restart re-asks the question because orphanScanState is in memory and
// a restart is a new one — what a non-empty set arriving afterwards means instead is that
// this process's own listener has been provisioning, and its workers are covered by the
// live pod-watch recovery.
func TestRecoverOrphanedScaleSetWorkers_EmptySetSpendsTheClaim(t *testing.T) {
	ctx := context.Background()
	p, target, _, rerunCount, _ := recoveryFixture(t)

	done, err := p.RecoverOrphanedScaleSetWorkers(ctx, target, nil)
	require.NoError(t, err)
	releaseRecovery(t, ctx, p, done)
	require.Equal(t, int64(0), rerunCount.Load())

	done, err = p.RecoverOrphanedScaleSetWorkers(ctx, target, []OrphanedWorker{orphan("job1")})
	require.NoError(t, err)
	releaseRecovery(t, ctx, p, done)
	assert.Equal(t, int64(0), rerunCount.Load(),
		"an empty first reading is the verdict that nothing was inherited, so the scan is spent")
}
