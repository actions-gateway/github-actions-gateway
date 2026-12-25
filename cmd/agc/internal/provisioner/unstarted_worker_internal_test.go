package provisioner

import (
	"context"
	"encoding/json"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

// A worker minted for job-a of run 111 whose runner took job-x of run 999 and was evicted
// before that start was handled. Its disruption waits for the start, and only run 999 is
// charged or re-run, however the start and the recovery interleave.

func startOfJobX() ScaleSetJob {
	return ScaleSetJob{JobID: "job-x", RunnerName: "gpu-job-a", Owner: "myorg", Repository: "repo-x", RunID: "999", JobName: "x"}
}

// rerunCounts reads each run's spent re-run budget from target's ledger.
func rerunCounts(t *testing.T, ctx context.Context, p *Provisioner, target Target) map[string]int {
	t.Helper()
	l, _, err := p.readRerunLedger(ctx, target)
	require.NoError(t, err)
	counts := map[string]int{}
	for runID, r := range l.Reruns {
		counts[runID] = r.Count
	}
	return counts
}

func unstartedRunners(t *testing.T, ctx context.Context, p *Provisioner, target Target) []string {
	t.Helper()
	l, _, err := p.readRerunLedger(ctx, target)
	require.NoError(t, err)
	var runners []string
	for runner := range l.Unstarted {
		runners = append(runners, runner)
	}
	return runners
}

// endStartWaits moves p's clock past unstartedWait, then sweeps twice: once to end the
// waits, which parks their re-runs, and once to release those.
func endStartWaits(t *testing.T, ctx context.Context, p *Provisioner) {
	t.Helper()
	p.now = func() time.Time { return time.Now().Add(unstartedWait) }
	for _, ended := range p.sweepPendingReruns(ctx) {
		<-ended
	}
	releaseRecovery(t, ctx, p, closedChan())
}

func TestUnstartedWorker_AStartAfterTheWaitIsRecordedReRunsItsOwnRun(t *testing.T) {
	ctx := context.Background()
	p, target, _, _, paths := recoveryFixture(t, evicted(mintedWorker("job-a", "myorg/repo-a", "111")))

	done, err := p.RecoverEvictedScaleSetWorkers(ctx, target)
	require.NoError(t, err)
	releaseRecovery(t, ctx, p, done)
	assert.Empty(t, reruns(paths), "nothing is re-run before the start says which run lost a job")
	assert.Empty(t, rerunCounts(t, ctx, p, target), "no run is charged before the start")
	assert.Equal(t, []string{"gpu-job-a"}, unstartedRunners(t, ctx, p, target))

	started, err := p.markScaleSetJobStarted(ctx, target, startOfJobX())
	require.NoError(t, err)
	releaseRecovery(t, ctx, p, started)

	assert.Equal(t, []string{"/repos/myorg/repo-x/actions/runs/999/rerun-failed-jobs"}, reruns(paths))
	assert.Equal(t, map[string]int{"999": 1}, rerunCounts(t, ctx, p, target))
	assert.Empty(t, unstartedRunners(t, ctx, p, target))

	// A second delivery of the start, or the wait's end, finds nothing left to recover.
	again, err := p.markScaleSetJobStarted(ctx, target, startOfJobX())
	require.NoError(t, err)
	releaseRecovery(t, ctx, p, again)
	endStartWaits(t, ctx, p)
	assert.Empty(t, reruns(paths))
	assert.Equal(t, map[string]int{"999": 1}, rerunCounts(t, ctx, p, target))
}

func TestUnstartedWorker_AStartHandledBeforeTheRecoveryIsApplied(t *testing.T) {
	ctx := context.Background()
	p, target, _, _, paths := recoveryFixture(t, evicted(mintedWorker("job-a", "myorg/repo-a", "111")))

	// The pod is terminal already, so the start stamps nothing on it.
	started, err := p.markScaleSetJobStarted(ctx, target, startOfJobX())
	require.NoError(t, err)
	<-started

	done, err := p.RecoverEvictedScaleSetWorkers(ctx, target)
	require.NoError(t, err)
	releaseRecovery(t, ctx, p, done)

	assert.Equal(t, []string{"/repos/myorg/repo-x/actions/runs/999/rerun-failed-jobs"}, reruns(paths))
	assert.Equal(t, map[string]int{"999": 1}, rerunCounts(t, ctx, p, target))
	assert.Empty(t, unstartedRunners(t, ctx, p, target))
	assert.Equal(t, "job-x", claimedJobID(t, ctx, p, target, scaleSetPodName("gpu", "job-a")))
}

// TestUnstartedWorker_AStartRacingTheWaitIsRecoveredOnce is the interleaving where the start
// hook read the ledger before the wait was written, and recorded the start after: the
// recovery finds the start on its own read, and the hook's later delivery takes nothing.
func TestUnstartedWorker_AStartRacingTheWaitIsRecoveredOnce(t *testing.T) {
	ctx := context.Background()
	var p *Provisioner
	raced := false
	race := func(obj client.Object) {
		if cm, ok := obj.(*corev1.ConfigMap); ok && !raced && strings.Contains(cm.Data[rerunLedgerDataKey], `"unstarted"`) {
			raced = true
			p.recentStarts.add(client.ObjectKey{Namespace: "team-a", Name: "gpu"}, startOfJobX(), time.Now())
		}
	}
	p, target, _, _, paths := recoveryFixtureWith(t, interceptor.Funcs{
		Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			err := c.Create(ctx, obj, opts...)
			race(obj)
			return err
		},
		Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
			err := c.Update(ctx, obj, opts...)
			race(obj)
			return err
		},
	}, evicted(mintedWorker("job-a", "myorg/repo-a", "111")))

	done, err := p.RecoverEvictedScaleSetWorkers(ctx, target)
	require.NoError(t, err)
	releaseRecovery(t, ctx, p, done)
	require.True(t, raced)
	assert.Equal(t, []string{"/repos/myorg/repo-x/actions/runs/999/rerun-failed-jobs"}, reruns(paths))
	assert.Equal(t, map[string]int{"999": 1}, rerunCounts(t, ctx, p, target))

	again, err := p.markScaleSetJobStarted(ctx, target, startOfJobX())
	require.NoError(t, err)
	releaseRecovery(t, ctx, p, again)
	assert.Empty(t, reruns(paths))
	assert.Equal(t, map[string]int{"999": 1}, rerunCounts(t, ctx, p, target))
}

// TestUnstartedWorker_AGoneWorkersStartIsMatchedByRunner: a drained worker is deleted before
// its start comes, so only the ledger's runner key can match it.
func TestUnstartedWorker_AGoneWorkersStartIsMatchedByRunner(t *testing.T) {
	ctx := context.Background()
	victim := evicted(mintedWorker("job-a", "myorg/repo-a", "111"))
	p, target, _, _, paths := recoveryFixture(t, victim)

	done, err := p.RecoverEvictedScaleSetWorkers(ctx, target)
	require.NoError(t, err)
	releaseRecovery(t, ctx, p, done)
	require.NoError(t, p.Client.Delete(ctx, victim))

	started, err := p.markScaleSetJobStarted(ctx, target, startOfJobX())
	require.NoError(t, err)
	releaseRecovery(t, ctx, p, started)

	assert.Equal(t, []string{"/repos/myorg/repo-x/actions/runs/999/rerun-failed-jobs"}, reruns(paths))
	assert.Equal(t, map[string]int{"999": 1}, rerunCounts(t, ctx, p, target))
	assert.Equal(t, "job-x", claimedJobID(t, ctx, p, target, scaleSetPodName("gpu", "job-a")))
}

// TestUnstartedWorker_AJobHeldElsewhereStillWaitsForTheStart: the job the worker was created
// for runs on another worker, and the runner had taken job-c of the same run.
func TestUnstartedWorker_AJobHeldElsewhereStillWaitsForTheStart(t *testing.T) {
	ctx := context.Background()
	host := mintedWorker("job-b", "myorg/repo-a", "111")
	host.Annotations[AnnotationStartedJobID] = "job-a"
	p, target, _, _, paths := recoveryFixture(t, evicted(mintedWorker("job-a", "myorg/repo-a", "111")), host)

	done, err := p.RecoverEvictedScaleSetWorkers(ctx, target)
	require.NoError(t, err)
	releaseRecovery(t, ctx, p, done)
	started, err := p.markScaleSetJobStarted(ctx, target, ScaleSetJob{
		JobID: "job-c", RunnerName: "gpu-job-a", Owner: "myorg", Repository: "repo-a", RunID: "111", JobName: "c",
	})
	require.NoError(t, err)
	releaseRecovery(t, ctx, p, started)

	assert.Equal(t, []string{"/repos/myorg/repo-a/actions/runs/111/rerun-failed-jobs"}, reruns(paths))
	assert.Equal(t, map[string]int{"111": 1}, rerunCounts(t, ctx, p, target))
}

func TestUnstartedWorker_NoStartBesideAJobHeldElsewhereIsReported(t *testing.T) {
	ctx := context.Background()
	host := mintedWorker("job-b", "myorg/repo-b", "222")
	host.Annotations[AnnotationStartedJobID] = "job-a"
	p, target, _, _, paths := recoveryFixture(t, evicted(mintedWorker("job-a", "myorg/repo-a", "111")), host)

	done, err := p.RecoverEvictedScaleSetWorkers(ctx, target)
	require.NoError(t, err)
	releaseRecovery(t, ctx, p, done)
	assert.NotContains(t, target.events, "EvictionRecoveryNoJobStarted", "reported only once the wait ends")
	endStartWaits(t, ctx, p)

	assert.Empty(t, reruns(paths))
	assert.Empty(t, rerunCounts(t, ctx, p, target))
	assert.Empty(t, unstartedRunners(t, ctx, p, target))
	assert.Contains(t, target.events, "EvictionRecoveryNoJobStarted")
}

func TestUnstartedWorker_NoStartRecoversTheJobItWasCreatedFor(t *testing.T) {
	ctx := context.Background()
	p, target, _, rerunCount, paths := recoveryFixture(t, evicted(mintedWorker("job-a", "myorg/repo-a", "111")))

	done, err := p.RecoverEvictedScaleSetWorkers(ctx, target)
	require.NoError(t, err)
	releaseRecovery(t, ctx, p, done)
	endStartWaits(t, ctx, p)
	endStartWaits(t, ctx, p)

	assert.Equal(t, []string{"/repos/myorg/repo-a/actions/runs/111/rerun-failed-jobs"}, reruns(paths))
	assert.Equal(t, int64(1), rerunCount.Load())
	assert.Equal(t, map[string]int{"111": 1}, rerunCounts(t, ctx, p, target))
	assert.NotContains(t, target.events, "EvictionRecoveryNoJobStarted")
}

// TestUnstartedWorker_ARunConcludedDuringTheWaitIsReRunOnce: the fixture's runs read as
// concluded from the first read, so the start finds its run concluded already and the
// parked re-run is released on the next sweep, once, with no wait of its own.
func TestUnstartedWorker_ARunConcludedDuringTheWaitIsReRunOnce(t *testing.T) {
	ctx := context.Background()
	p, target, _, rerunCount, paths := recoveryFixture(t, evicted(mintedWorker("job-a", "myorg/repo-a", "111")))

	done, err := p.RecoverEvictedScaleSetWorkers(ctx, target)
	require.NoError(t, err)
	releaseRecovery(t, ctx, p, done)
	p.now = func() time.Time { return time.Now().Add(unstartedWait - time.Minute) }
	started, err := p.markScaleSetJobStarted(ctx, target, startOfJobX())
	require.NoError(t, err)
	releaseRecovery(t, ctx, p, started)
	assert.Equal(t, []string{"/repos/myorg/repo-x/actions/runs/999/rerun-failed-jobs"}, reruns(paths))

	endStartWaits(t, ctx, p)
	endStartWaits(t, ctx, p)
	assert.Equal(t, int64(1), rerunCount.Load(), "the wait's end and later sweeps re-run nothing more")
	assert.Equal(t, map[string]int{"999": 1}, rerunCounts(t, ctx, p, target))
}

// restarted is a second AGC process over p's cluster and GitHub, with its own clock.
func restarted(p *Provisioner, clock *atomic.Int64) *Provisioner {
	q := NewProvisioner(p.Client, p.Metrics, nil)
	q.TokenFunc, q.GitHubAPIURL, q.HTTPClient = p.TokenFunc, p.GitHubAPIURL, p.HTTPClient
	q.now = func() time.Time { return time.Unix(0, clock.Load()) }
	return q
}

// sweepTwice ends what is due in p's sweep, then releases the re-runs that parked.
func sweepTwice(t *testing.T, ctx context.Context, p *Provisioner) {
	t.Helper()
	for _, ended := range p.sweepPendingReruns(ctx) {
		<-ended
	}
	releaseRecovery(t, ctx, p, closedChan())
}

func TestUnstartedWorker_AWaitSurvivesARestartAndTakesItsStart(t *testing.T) {
	ctx := context.Background()
	first, target, _, rerunCount, paths := recoveryFixture(t, evicted(mintedWorker("job-a", "myorg/repo-a", "111")))
	done, err := first.RecoverEvictedScaleSetWorkers(ctx, target)
	require.NoError(t, err)
	releaseRecovery(t, ctx, first, done)

	var clock atomic.Int64
	clock.Store(time.Now().UnixNano())
	p := restarted(first, &clock)
	require.NoError(t, p.AdoptPendingReruns(ctx, target))
	started, err := p.markScaleSetJobStarted(ctx, target, startOfJobX())
	require.NoError(t, err)
	releaseRecovery(t, ctx, p, started)

	assert.Equal(t, []string{"/repos/myorg/repo-x/actions/runs/999/rerun-failed-jobs"}, reruns(paths))
	assert.Equal(t, int64(1), rerunCount.Load())
	assert.Equal(t, map[string]int{"999": 1}, rerunCounts(t, ctx, p, target))
}

// TestUnstartedWorker_ARestartedAGCWaitsFromItsFirstScan: an AGC back after the wait would
// have ended gives its listener the wait again before falling back.
func TestUnstartedWorker_ARestartedAGCWaitsFromItsFirstScan(t *testing.T) {
	ctx := context.Background()
	first, target, _, rerunCount, paths := recoveryFixture(t, evicted(mintedWorker("job-a", "myorg/repo-a", "111")))
	done, err := first.RecoverEvictedScaleSetWorkers(ctx, target)
	require.NoError(t, err)
	releaseRecovery(t, ctx, first, done)

	var clock atomic.Int64
	clock.Store(time.Now().Add(unstartedWait + time.Minute).UnixNano())
	p := restarted(first, &clock)
	require.NoError(t, p.AdoptPendingReruns(ctx, target))
	scan, err := p.RecoverEvictedScaleSetWorkers(ctx, target)
	require.NoError(t, err)
	<-scan
	sweepTwice(t, ctx, p)
	assert.Empty(t, reruns(paths), "the wait counts from this process's first scan")
	assert.Equal(t, []string{"gpu-job-a"}, unstartedRunners(t, ctx, p, target))

	clock.Add(int64(unstartedWait))
	sweepTwice(t, ctx, p)
	assert.Equal(t, []string{"/repos/myorg/repo-a/actions/runs/111/rerun-failed-jobs"}, reruns(paths))
	assert.Equal(t, int64(1), rerunCount.Load())
	assert.Empty(t, unstartedRunners(t, ctx, p, target))
}

// TestUnstartedWorker_AWaitEndsAtItsCapWithoutAScan: a set this process never scans still
// has its wait ended before the ledger's prune could drop the entry without a word.
func TestUnstartedWorker_AWaitEndsAtItsCapWithoutAScan(t *testing.T) {
	ctx := context.Background()
	first, target, _, _, paths := recoveryFixture(t, evicted(mintedWorker("job-a", "myorg/repo-a", "111")))
	done, err := first.RecoverEvictedScaleSetWorkers(ctx, target)
	require.NoError(t, err)
	releaseRecovery(t, ctx, first, done)

	var clock atomic.Int64
	clock.Store(time.Now().Add(unstartedWait + time.Minute).UnixNano())
	p := restarted(first, &clock)
	require.NoError(t, p.AdoptPendingReruns(ctx, target))
	sweepTwice(t, ctx, p)
	assert.Empty(t, reruns(paths), "an unscanned set's wait is not over before its cap")

	clock.Store(time.Now().Add(unstartedWaitCap).UnixNano())
	sweepTwice(t, ctx, p)
	assert.Equal(t, []string{"/repos/myorg/repo-a/actions/runs/111/rerun-failed-jobs"}, reruns(paths))
}

func TestUnstartedWorker_AnOwnLimitEvictionIsWithheldOnTheStartsRun(t *testing.T) {
	ctx := context.Background()
	victim := evicted(mintedWorker("job-a", "myorg/repo-a", "111"))
	victim.Status.Message = "Pod ephemeral local storage usage exceeds the total limit of containers 1Gi."
	p, target, _, _, paths := recoveryFixture(t, victim)

	done, err := p.RecoverEvictedScaleSetWorkers(ctx, target)
	require.NoError(t, err)
	releaseRecovery(t, ctx, p, done)
	started, err := p.markScaleSetJobStarted(ctx, target, startOfJobX())
	require.NoError(t, err)
	releaseRecovery(t, ctx, p, started)

	assert.Empty(t, reruns(paths))
	require.NotEmpty(t, target.messages)
	assert.Contains(t, target.messages[len(target.messages)-1], "run 999")
}

// TestUnstartedWorker_AStartRetargetsATerminalWorkersClaim is a kill the out-of-memory
// class does not wait for: its claim names no job until the start says which one it held.
func TestUnstartedWorker_AStartRetargetsATerminalWorkersClaim(t *testing.T) {
	ctx := context.Background()
	victim := evicted(mintedWorker("job-a", "myorg/repo-a", "111"))
	p, target, _, _, _ := recoveryFixture(t, victim)
	require.NoError(t, p.claimDisruptionRecovery(ctx, target, victim.Name, "", recoveryCauseOOM, nil))

	started, err := p.markScaleSetJobStarted(ctx, target, startOfJobX())
	require.NoError(t, err)
	<-started

	assert.Equal(t, "job-x", claimedJobID(t, ctx, p, target, victim.Name))
	claimed := p.recoveryAlreadyClaimed(ctx, target, map[string]bool{"job-a": true, "job-x": true})
	assert.Equal(t, map[string]bool{"job-x": true}, claimed, "the created-for job is no longer counted as recovered")
}

func TestUnstartedWorker_TheCreatedForJobLeavesTheClaimAlone(t *testing.T) {
	ctx := context.Background()
	victim := evicted(mintedWorker("job-a", "myorg/repo-a", "111"))
	p, target, _, _, _ := recoveryFixture(t, victim)
	require.NoError(t, p.claimDisruptionRecovery(ctx, target, victim.Name, "", recoveryCauseOOM, nil))

	require.NoError(t, p.retargetRecoveryClaim(ctx, target, victim.Name, ScaleSetJob{JobID: "job-a"}))
	assert.Empty(t, claimedJobID(t, ctx, p, target, victim.Name))
}

func TestUnstartedWorker_SurvivesAnOlderWritersRewrite(t *testing.T) {
	raw := `{"version":1,"minWriterVersion":1,"unstarted":{"gpu-job-a":{"expiresAt":"2030-01-01T00:00:00Z","disruption":"p","futureField":7}}}`
	l, err := decodeRerunLedger(raw)
	require.NoError(t, err)
	require.Equal(t, "p", l.Unstarted["gpu-job-a"].Disruption)
	out, err := json.Marshal(l)
	require.NoError(t, err)
	assert.Contains(t, string(out), `"futureField":7`)
}

func claimedJobID(t *testing.T, ctx context.Context, p *Provisioner, target Target, podName string) string {
	t.Helper()
	var cm corev1.ConfigMap
	require.NoError(t, p.Client.Get(ctx, client.ObjectKey{Namespace: "team-a", Name: scaleSetRecoveryClaimsConfigMapName(target.Key().Name)}, &cm))
	ledger, err := decodeRecoveryClaims(cm.Data[recoveryClaimDataKey])
	require.NoError(t, err)
	c, held := ledger.Claims[podName]
	require.True(t, held, "no claim for %s", podName)
	return c.JobID
}

// TestUnstartedWorker_AStartOnATerminatingWorkerTakesItsWait: a preemption victim is still
// Running when its start arrives, so the start is stamped on it and must take the wait too.
func TestUnstartedWorker_AStartOnATerminatingWorkerTakesItsWait(t *testing.T) {
	ctx := context.Background()
	victim := preempted(mintedWorker("job-a", "myorg/repo-a", "111"))
	require.Equal(t, corev1.PodRunning, victim.Status.Phase, "the victim must still be terminating, or this is the terminal case")
	p, target, _, rerunCount, paths := recoveryFixture(t, victim)

	done, err := p.RecoverEvictedScaleSetWorkers(ctx, target)
	require.NoError(t, err)
	releaseRecovery(t, ctx, p, done)
	require.Equal(t, []string{"gpu-job-a"}, unstartedRunners(t, ctx, p, target))

	started, err := p.markScaleSetJobStarted(ctx, target, startOfJobX())
	require.NoError(t, err)
	releaseRecovery(t, ctx, p, started)

	assert.Equal(t, []string{"/repos/myorg/repo-x/actions/runs/999/rerun-failed-jobs"}, reruns(paths),
		"re-run on the start, not at the wait's end")
	assert.Empty(t, unstartedRunners(t, ctx, p, target))
	assert.Equal(t, "job-x", claimedJobID(t, ctx, p, target, victim.Name))
	var got corev1.Pod
	require.NoError(t, p.Client.Get(ctx, client.ObjectKeyFromObject(victim), &got))
	assert.Equal(t, "job-x", got.Annotations[AnnotationStartedJobID], "the start is still recorded on the pod")

	endStartWaits(t, ctx, p)
	assert.Equal(t, int64(1), rerunCount.Load())
	assert.Equal(t, map[string]int{"999": 1}, rerunCounts(t, ctx, p, target))
}
