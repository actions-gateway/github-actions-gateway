package provisioner

import (
	"context"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// startedWorker is a scale-set worker whose runner r-build started its job in run 4242.
func startedWorker(name string) *corev1.Pod {
	pod := scaleSetWorkerPod(name, identityAnnotations())
	pod.Annotations[annotationJobName] = "build"
	pod.Annotations[AnnotationRunnerName] = "r-build"
	pod.Annotations[AnnotationStartedJobID] = "job-build"
	pod.Status.ContainerStatuses = []corev1.ContainerStatus{{
		Name: "runner",
		State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{
			ExitCode:   137,
			StartedAt:  metav1.NewTime(time.Now().Add(-10 * time.Minute)),
			FinishedAt: metav1.NewTime(time.Now().Add(-time.Minute)),
		}},
	}}
	return pod
}

// TestDisruptionArms_ReRunOnlyTheDisruptedJob: a job that failed on its own beside a
// disrupted one is left failed, on every arm that judges a pod. The pod is handed over as
// the watch event hands it, since the fake client drops a deletionTimestamp on Create. The run has concluded before
// the recovery starts, so an arm that did not park would call rerun-failed-jobs at once.
func TestDisruptionArms_ReRunOnlyTheDisruptedJob(t *testing.T) {
	for _, tc := range []struct {
		name  string
		cause string
		pod   func() *corev1.Pod
	}{
		{"eviction", recoveryCauseEviction, func() *corev1.Pod { return evicted(startedWorker("runner-gpu-build")) }},
		{"preemption", recoveryCausePreemption, func() *corev1.Pod { return preempted(startedWorker("runner-gpu-build")) }},
		{"node shutdown", recoveryCauseNodeShutdown, func() *corev1.Pod {
			return shutDown(startedWorker("runner-gpu-build"), corev1.PodReasonTerminationByKubelet)
		}},
		{"deletion", recoveryCauseDeletion, func() *corev1.Pod {
			pod := drainedWorker("runner-gpu-build")
			for k, v := range startedWorker("x").Annotations {
				pod.Annotations[k] = v
			}
			return pod
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			p, api, target, _, _ := jobsFixture(t,
				runJob{name: "lint", runner: "r-lint", conclusion: "failure"},
				runJob{name: "build", runner: "r-build", conclusion: "failure"},
				runJob{name: "docs", runner: "r-docs", conclusion: "success"})
			api.conclude()
			pod := tc.pod()
			d, ok := judgeScaleSetDisruption(discardLog, pod)
			require.True(t, ok)
			require.Equal(t, tc.cause, d.cause, "the pod must reach the arm under test")
			require.NoError(t, p.Client.Create(ctx, pod.DeepCopy()))

			done, err := p.RecoverDisruptedScaleSetWorker(ctx, target, pod.DeepCopy())
			require.NoError(t, err)
			<-done
			assert.Empty(t, api.accepted(), "the arm parks its re-run rather than calling GitHub")
			l := readLedger(t, p, target)
			require.Len(t, l.Pending, 1)
			for _, e := range l.Pending {
				assert.Equal(t, tc.cause, e.Cause)
				assert.Equal(t, []killedWorker{{Job: "build", Runner: "r-build", Disruption: pod.Name}}, e.Workers)
			}

			sweepPendingAndWait(t, p, ctx, 1)
			assert.Equal(t, []string{"r-build"}, api.accepted(), "only the disrupted job is re-run")
			l = readLedger(t, p, target)
			assert.Empty(t, l.Pending)
			assert.Equal(t, 1, l.Reruns["4242"].Count, "the release re-uses the slot the arm took")
			assert.Equal(t, rerunScopeJob, l.Reruns["4242"].Attempts["1"].Scope)
		})
	}
}

// TestDisruptionArms_AVanishedWorkerParks: a worker that vanished unobserved names no
// runner, so its release cannot tell its job apart and re-runs every failed job, after
// parking as the other arms do.
func TestDisruptionArms_AVanishedWorkerParks(t *testing.T) {
	ctx := context.Background()
	p, api, target, _, _ := jobsFixture(t,
		runJob{name: "lint", runner: "r-lint", conclusion: "failure"},
		runJob{name: "build", runner: "r-build", conclusion: "failure"})
	api.conclude()

	done, err := p.RecoverOrphanedScaleSetWorkers(ctx, target, []OrphanedWorker{orphan("job1")})
	require.NoError(t, err)
	<-done
	assert.Empty(t, api.accepted(), "the arm parks its re-run rather than calling GitHub")
	require.Len(t, readLedger(t, p, target).Pending, 1)

	sweepPendingAndWait(t, p, ctx, 1)
	assert.Equal(t, []string{"failed-jobs"}, api.accepted())
}

// TestDisruptionArms_TheReleaseWaitsOutTheRetryDelay: evictionRetryDelay still bounds how
// soon a re-run follows the disruption, counted from it, so a run that concluded within
// the delay is re-run only once it has passed.
func TestDisruptionArms_TheReleaseWaitsOutTheRetryDelay(t *testing.T) {
	const delay = 2 * time.Second
	for _, tc := range []struct {
		name     string
		age      time.Duration
		atLeast  time.Duration
		withinOf time.Duration
	}{
		{"concluded within the delay", 0, delay / 2, 0},
		{"concluded after it", time.Minute, 0, delay / 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			p, api, target, clock, _ := jobsFixture(t,
				runJob{name: "lint", runner: "r-lint", conclusion: "failure"},
				runJob{name: "build", runner: "r-build", conclusion: "failure"})
			target.spec.EvictionRetryDelay = delay
			api.conclude()
			pod := evicted(startedWorker("runner-gpu-build"))
			require.NoError(t, p.Client.Create(ctx, pod))

			done, err := p.RecoverEvictedScaleSetWorkers(ctx, target)
			require.NoError(t, err)
			<-done
			clock.advance(tc.age)

			start := time.Now()
			sweepPendingAndWait(t, p, ctx, 1)
			elapsed := time.Since(start)
			assert.Equal(t, []string{"r-build"}, api.accepted())
			assert.GreaterOrEqual(t, elapsed, tc.atLeast, "the release waits out what is left of the delay")
			if tc.withinOf > 0 {
				assert.Less(t, elapsed, tc.withinOf, "a delay already spent is not waited again")
			}
		})
	}
}

// TestDisruptionArms_ARunnerThatHeldNoJobIsWithheld: no failed job of the run ran on the
// evicted worker's runner, so the worker lost nothing of this run and its other failures
// are left alone.
func TestDisruptionArms_ARunnerThatHeldNoJobIsWithheld(t *testing.T) {
	ctx := context.Background()
	p, api, target, _, _ := jobsFixture(t,
		runJob{name: "lint", runner: "r-lint", conclusion: "failure"},
		runJob{name: "build", runner: "r-build", conclusion: "success"})
	api.conclude()
	pod := evicted(startedWorker("runner-gpu-build"))
	pod.Annotations[AnnotationRunnerName] = "r-elsewhere"

	done, err := p.RecoverDisruptedScaleSetWorker(ctx, target, pod)
	require.NoError(t, err)
	<-done
	sweepPendingAndWait(t, p, ctx, 0)

	assert.Empty(t, api.accepted())
	assert.Equal(t, float64(1), testutil.ToFloat64(p.Metrics.EvictionRerunWithheld.WithLabelValues(
		"team-a", "gpu", recoveryCauseEviction, rerunWithheldReasonJobNotFound)))
}

// TestDisruptionArms_AJobWithNoRunnerNamedMayBeTheLostOne: GitHub's list may name no
// runner for a job whose runner it lost, so a failed job without one is not ruled out as
// the worker's, and the run's failed jobs are re-run.
func TestDisruptionArms_AJobWithNoRunnerNamedMayBeTheLostOne(t *testing.T) {
	ctx := context.Background()
	p, api, target, _, _ := jobsFixture(t,
		runJob{name: "lint", runner: "r-lint", conclusion: "failure"},
		runJob{name: "build", runner: "", conclusion: "failure"},
		runJob{name: "matrix", runner: "", conclusion: "cancelled"})
	api.conclude()
	pod := evicted(startedWorker("runner-gpu-build"))

	done, err := p.RecoverDisruptedScaleSetWorker(ctx, target, pod)
	require.NoError(t, err)
	<-done
	sweepPendingAndWait(t, p, ctx, 1)

	assert.Equal(t, []string{"failed-jobs"}, api.accepted())
}

// TestDisruptionArms_ARunOutlastingFifteenMinutesIsReRun: the re-run waits for the run to
// conclude rather than giving up 15 minutes after the disruption.
func TestDisruptionArms_ARunOutlastingFifteenMinutesIsReRun(t *testing.T) {
	ctx := context.Background()
	p, api, target, clock, _ := jobsFixture(t,
		runJob{name: "lint", runner: "r-lint", conclusion: "failure"},
		runJob{name: "build", runner: "r-build", conclusion: "failure"})
	// An arm that called at once would give up on the running run in this window.
	p.EvictionRerunWindow = 100 * time.Millisecond
	pod := evicted(startedWorker("runner-gpu-build"))

	done, err := p.RecoverDisruptedScaleSetWorker(ctx, target, pod)
	require.NoError(t, err)
	<-done
	sweepPendingAndWait(t, p, ctx, 0)

	clock.advance(20 * time.Minute)
	api.conclude()
	sweepPendingAndWait(t, p, ctx, 1)
	assert.Equal(t, []string{"r-build"}, api.accepted())
}

// TestDisruptionArms_AnEvictionBesideAnOutOfMemoryKill: both park in the attempt's one
// entry, so its release re-runs the killed jobs one at a time beside a genuine failure
// rather than every failed job.
func TestDisruptionArms_AnEvictionBesideAnOutOfMemoryKill(t *testing.T) {
	ctx := context.Background()
	p, api, target, clock, _ := jobsFixture(t,
		runJob{name: "lint", runner: "r-lint", conclusion: "failure"},
		runJob{name: "build", runner: "r-build", conclusion: "failure"},
		runJob{name: "test", runner: "r-test", conclusion: "failure"})
	parkKill(p, target, "pod-oom", "test", "r-test")
	pod := evicted(startedWorker("runner-gpu-build"))
	done, err := p.RecoverDisruptedScaleSetWorker(ctx, target, pod)
	require.NoError(t, err)
	<-done
	l := readLedger(t, p, target)
	require.Len(t, l.Pending, 1, "the eviction joins the attempt's entry")

	release(t, p, api, clock, 1)
	assert.Equal(t, []string{"r-test"}, api.accepted(), "the first killed job alone")
	for _, e := range readLedger(t, p, target).Pending {
		assert.Equal(t, []killedWorker{{Job: "build", Runner: "r-build", Disruption: pod.Name}}, e.Workers)
	}
}

// TestDisruptionArms_AnAbandonedRunReRunsItsOwnJob: the abandoned arm's release parks too,
// so the job its worker never started is re-run alone beside one that failed on its own.
func TestDisruptionArms_AnAbandonedRunReRunsItsOwnJob(t *testing.T) {
	ctx := context.Background()
	p, api, target, _, _ := jobsFixture(t,
		runJob{name: "lint", runner: "r-lint", conclusion: "failure"},
		runJob{name: "build", runner: "", conclusion: "cancelled"})
	api.refuseFor = "none"
	api.conclude()
	require.NoError(t, p.recordSelfCancel(ctx, target, "4242", 1, nil))
	p.registerAbandonedRerun(ctx, target, "myorg", "myrepo", "4242", evictionTierScaleSet,
		rerunDisruption{key: "runner-gpu-build", job: "build", failedAttempt: 1}, discardLog)
	bound := scaleSetWorkerPod("runner-gpu-next", identityAnnotations())
	bound.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodScheduled, Status: corev1.ConditionTrue,
		LastTransitionTime: metav1.NewTime(time.Now().Add(time.Minute))}}
	require.NoError(t, p.Client.Create(ctx, bound))

	for _, armed := range p.sweepAbandonedReruns(ctx) {
		<-armed
	}
	assert.Empty(t, api.accepted(), "the release parks rather than calling GitHub")
	sweepPendingAndWait(t, p, ctx, 1)

	assert.Len(t, api.accepted(), 1)
	assert.Equal(t, "failure", api.jobs[0].conclusion, "the job that failed on its own is not re-run")
	assert.Equal(t, "success", api.jobs[1].conclusion, "the abandoned job is")
}

// TestDisruptionArms_AnAbandonedJobThatRanElsewhere: another runner took and finished the
// abandoned job, so the name match does not say what the force-cancel cost, and the run's
// failed jobs are re-run.
func TestDisruptionArms_AnAbandonedJobThatRanElsewhere(t *testing.T) {
	ctx := context.Background()
	p, api, target, _, _ := jobsFixture(t,
		runJob{name: "build", runner: "r-other", conclusion: "success"},
		runJob{name: "test", runner: "r-test", conclusion: "cancelled"})
	api.refuseFor = "none"
	api.conclude()
	require.NoError(t, p.recordSelfCancel(ctx, target, "4242", 1, nil))
	p.registerAbandonedRerun(ctx, target, "myorg", "myrepo", "4242", evictionTierScaleSet,
		rerunDisruption{key: "runner-gpu-build", job: "build", failedAttempt: 1}, discardLog)
	bound := scaleSetWorkerPod("runner-gpu-next", identityAnnotations())
	bound.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodScheduled, Status: corev1.ConditionTrue,
		LastTransitionTime: metav1.NewTime(time.Now().Add(time.Minute))}}
	require.NoError(t, p.Client.Create(ctx, bound))

	for _, armed := range p.sweepAbandonedReruns(ctx) {
		<-armed
	}
	sweepPendingAndWait(t, p, ctx, 1)

	assert.Equal(t, []string{"failed-jobs"}, api.accepted())
}
