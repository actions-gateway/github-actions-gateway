package provisioner

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

// killAtFirstGitHubCall makes p a process that dies at its first GitHub call: the call
// blocks until the test ends, so nothing after it is written.
func killAtFirstGitHubCall(t *testing.T, p *Provisioner) (reached <-chan struct{}) {
	t.Helper()
	dead, at := make(chan struct{}), make(chan struct{}, 16)
	p.TokenFunc = func(context.Context) (string, error) {
		at <- struct{}{}
		<-dead
		return "", errors.New("the process is gone")
	}
	t.Cleanup(func() { close(dead) })
	return at
}

// firstReconcile runs a process's recovery steps in the order the reconciler does.
func firstReconcile(t *testing.T, p *Provisioner, target Target, inFlight []OrphanedWorker) {
	t.Helper()
	ctx := context.Background()
	require.NoError(t, p.AdoptPendingReruns(ctx, target))
	scanned, err := p.RecoverEvictedScaleSetWorkers(ctx, target)
	require.NoError(t, err)
	orphans, err := p.RecoverOrphanedScaleSetWorkers(ctx, target, inFlight)
	require.NoError(t, err)
	<-scanned
	<-orphans
}

// startSweeper runs p's sweeper, the Runnable main wires, on a short tick until the test ends.
func startSweeper(t *testing.T, p *Provisioner) {
	t.Helper()
	p.AbandonedRerunSweepInterval = 5 * time.Millisecond
	ctx, cancel := context.WithCancel(context.Background())
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		_ = NewAbandonedRerunSweeper(p).Start(ctx)
	}()
	t.Cleanup(func() { cancel(); <-stopped })
}

// resumeAndRelease runs two sweeps, the one that resumes interrupted recoveries and the
// one that releases what they parked, returning how many were resumed.
func resumeAndRelease(t *testing.T, p *Provisioner) int {
	t.Helper()
	ctx := context.Background()
	resumed := p.sweepInterruptedRecoveries(ctx)
	for _, done := range resumed {
		<-done
	}
	releaseRecovery(t, ctx, p, closedChan())
	return len(resumed)
}

func openClaims(t *testing.T, p *Provisioner, target Target) []string {
	t.Helper()
	claims, err := p.readRecoveryClaims(context.Background(), target)
	require.NoError(t, err)
	var open []string
	for name, c := range claims.Claims {
		if c.Worker != nil {
			open = append(open, name)
		}
	}
	return open
}

// TestInterruptedRecovery_IsFinishedByTheNextProcess: the process that claimed a
// disruption dies before its re-run is parked, and the next one re-runs the job.
func TestInterruptedRecovery_IsFinishedByTheNextProcess(t *testing.T) {
	name := scaleSetPodName("gpu", "job1")
	pressure := func() *corev1.Pod { return evicted(scaleSetWorkerPod(name, identityAnnotations())) }
	oom := func() *corev1.Pod {
		pod := oomKilled(scaleSetWorkerPod(name, rightSizedAnnotations("4242")), "2Gi")
		pod.Annotations[AnnotationRunnerName] = "gpu-1"
		pod.Annotations[AnnotationStartedJobID] = "job1"
		return pod
	}
	for _, tc := range []struct {
		name      string
		pod       *corev1.Pod
		podGone   bool
		inFlight  []OrphanedWorker
		wantCause string
	}{
		{"evicted, its pod still listed", pressure(), false, []OrphanedWorker{orphan("job1")}, recoveryCauseEviction},
		{"evicted, its pod gone", pressure(), true, []OrphanedWorker{orphan("job1")}, recoveryCauseEviction},
		{"evicted, its pod gone and its job concluded", pressure(), true, nil, recoveryCauseEviction},
		{"killed for memory, its pod still listed", oom(), false, []OrphanedWorker{orphan("job1")}, recoveryCauseOOM},
		{"killed for memory, its pod gone", oom(), true, []OrphanedWorker{orphan("job1")}, recoveryCauseVanished},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			c, api, srv, target := ledgerFixture(t)
			target.spec.MemoryRetry = throughputRetry()
			require.NoError(t, c.Create(ctx, tc.pod))
			clock := newTestClock()

			first := ledgerProvisioner(c, srv)
			first.now = clock.now
			reached := killAtFirstGitHubCall(t, first)
			_, err := first.RecoverEvictedScaleSetWorkers(ctx, target)
			require.NoError(t, err)
			<-reached
			l := readLedger(t, first, target)
			require.Empty(t, l.Reruns, "the process must die before it reserves the re-run")
			require.Empty(t, l.Pending)

			if tc.podGone {
				require.NoError(t, c.Delete(ctx, tc.pod))
			}
			next := ledgerProvisioner(c, srv)
			next.now = clock.now
			firstReconcile(t, next, target, tc.inFlight)
			clock.advance(interruptedGrace)
			startSweeper(t, next)

			require.Eventually(t, func() bool { return api.reruns.Load() > 0 && len(openClaims(t, next, target)) == 0 },
				20*time.Second, 5*time.Millisecond, "the claimed job must be re-run")
			assert.Equal(t, int64(1), api.reruns.Load())
			assert.Equal(t, map[string]int{"4242": 1}, rerunCounts(t, ctx, next, target))
			assert.Equal(t, float64(1), testutil.ToFloat64(next.Metrics.EvictionRetries.WithLabelValues("team-a", "gpu", tc.wantCause)))
			assert.Len(t, readLedger(t, next, target).MemoryFloors, map[bool]int{true: 1}[tc.pod.Annotations[AnnotationSizingProfile] != ""])
		})
	}
}

// TestInterruptedRecovery_AbandonedWorkerIsForceCancelled: a worker lost before it started
// takes the force-cancel path in the next process too, once.
func TestInterruptedRecovery_AbandonedWorkerIsForceCancelled(t *testing.T) {
	ctx := context.Background()
	f := newAbandonedWaitFixture(t)
	require.NoError(t, f.c.Create(ctx, evictedBeforeStart(scaleSetWorkerPod(scaleSetPodName("gpu", "job1"), identityAnnotations()))))

	first := f.newP()
	reached := killAtFirstGitHubCall(t, first)
	_, err := first.RecoverEvictedScaleSetWorkers(ctx, f.target)
	require.NoError(t, err)
	<-reached

	next := f.newP()
	firstReconcile(t, next, f.target, []OrphanedWorker{orphan("job1")})
	f.clock.advance(interruptedGrace)
	require.Equal(t, 1, resumeAndRelease(t, next))
	assert.Zero(t, resumeAndRelease(t, next))

	forceCancels, _ := f.api.counts()
	assert.Equal(t, 1, forceCancels)
	assert.Len(t, f.parked(t, next), 1, "the re-run waits for capacity")
}

// TestInterruptedRecovery_ReRunsTheStartedJobsRun: a process dies recovering a disruption
// whose start had come, and the next re-runs the run the start named.
func TestInterruptedRecovery_ReRunsTheStartedJobsRun(t *testing.T) {
	ctx := context.Background()
	c, _, srv, target := ledgerFixture(t)
	pod := evicted(mintedWorker("job-a", "myorg/repo-a", "111"))
	require.NoError(t, c.Create(ctx, pod))
	clock := newTestClock()

	first := ledgerProvisioner(c, srv)
	first.now = clock.now
	done, err := first.RecoverEvictedScaleSetWorkers(ctx, target)
	require.NoError(t, err)
	<-done
	require.Len(t, openClaims(t, first, target), 1, "a wait for the start keeps the claim open")

	// A process that finds the claim during the wait leaves it to the wait.
	during := ledgerProvisioner(c, srv)
	during.now = clock.now
	firstReconcile(t, during, target, nil)
	clock.advance(interruptedGrace)
	require.Empty(t, during.sweepInterruptedRecoveries(ctx))
	require.Equal(t, []string{"gpu-job-a"}, unstartedRunners(t, ctx, during, target))

	reached := killAtFirstGitHubCall(t, first)
	_, err = first.markScaleSetJobStarted(ctx, target, startOfJobX())
	require.NoError(t, err)
	<-reached

	next := ledgerProvisioner(c, srv)
	next.now = clock.now
	firstReconcile(t, next, target, nil)
	require.Equal(t, 1, resumeAndRelease(t, next))
	assert.Equal(t, map[string]int{"999": 1}, rerunCounts(t, ctx, next, target))
}

// TestInterruptedRecovery_AClaimAfterTheNextProcessStartedIsFinished: in a rollout the old
// process can claim a disruption after the new one's first reconcile.
func TestInterruptedRecovery_AClaimAfterTheNextProcessStartedIsFinished(t *testing.T) {
	ctx := context.Background()
	c, api, srv, target := ledgerFixture(t)
	clock := newTestClock()
	old, next := ledgerProvisioner(c, srv), ledgerProvisioner(c, srv)
	old.now, next.now = clock.now, clock.now
	firstReconcile(t, next, target, nil)
	require.Zero(t, resumeAndRelease(t, next))

	require.NoError(t, c.Create(ctx, evicted(scaleSetWorkerPod(scaleSetPodName("gpu", "job1"), identityAnnotations()))))
	clock.advance(interruptedWatch)
	reached := killAtFirstGitHubCall(t, old)
	_, err := old.RecoverEvictedScaleSetWorkers(ctx, target)
	require.NoError(t, err)
	<-reached

	require.Zero(t, resumeAndRelease(t, next), "a fresh claim is left to the process that made it")
	clock.advance(interruptedGrace)
	require.Equal(t, 1, resumeAndRelease(t, next))
	assert.Equal(t, int64(1), api.reruns.Load())

	require.Zero(t, resumeAndRelease(t, next))
	sets, _ := next.interrupted.snapshot()
	assert.Empty(t, sets, "a set with nothing left to finish is not read past its watch")
}

// TestInterruptedRecovery_AnEndedRecoveryIsNotRepeated: what a process re-ran, withheld, or
// parked is not acted on again by the next one.
func TestInterruptedRecovery_AnEndedRecoveryIsNotRepeated(t *testing.T) {
	name := scaleSetPodName("gpu", "job1")
	worker := func() *corev1.Pod { return scaleSetWorkerPod(name, identityAnnotations()) }
	for _, tc := range []struct {
		name string
		pod  *corev1.Pod
		// reopen leaves the claim as a failed write of its end does.
		reopen     bool
		wantReruns int64
	}{
		{"re-run", evicted(worker()), false, 1},
		{"re-run, its claim's end not written", evicted(worker()), true, 1},
		{"withheld for its own limit", limitEvicted(worker(), "Pod ephemeral local storage usage exceeds the total limit of containers 1Gi. "), false, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			c, api, srv, target := ledgerFixture(t)
			require.NoError(t, c.Create(ctx, ran(tc.pod)))
			clock := newTestClock()
			first := ledgerProvisioner(c, srv)
			first.now = clock.now
			done, err := first.RecoverEvictedScaleSetWorkers(ctx, target)
			require.NoError(t, err)
			releaseRecovery(t, ctx, first, done)
			require.Equal(t, tc.wantReruns, api.reruns.Load())
			require.Empty(t, openClaims(t, first, target), "a recovery that ended ends its claim")
			if tc.reopen {
				require.NoError(t, first.updateRecoveryClaims(ctx, target, func(l *recoveryClaimLedger, _ time.Time) (bool, error) {
					cl := l.Claims[name]
					cl.Worker = claimedWorkerOf(tc.pod)
					l.Claims[name] = cl
					return true, nil
				}))
			}

			next := ledgerProvisioner(c, srv)
			next.now = clock.now
			clock.advance(interruptedGrace)
			firstReconcile(t, next, target, nil)
			assert.Zero(t, resumeAndRelease(t, next))
			assert.Equal(t, tc.wantReruns, api.reruns.Load())
			assert.Empty(t, openClaims(t, next, target))
		})
	}
}

// TestInterruptedRecovery_ItsOwnIsLeftRunning: a process does not resume a recovery it is
// still running, however old the claim.
func TestInterruptedRecovery_ItsOwnIsLeftRunning(t *testing.T) {
	ctx := context.Background()
	c, _, srv, target := ledgerFixture(t)
	require.NoError(t, c.Create(ctx, evicted(scaleSetWorkerPod(scaleSetPodName("gpu", "job1"), identityAnnotations()))))
	clock := newTestClock()
	p := ledgerProvisioner(c, srv)
	p.now = clock.now
	require.NoError(t, p.AdoptPendingReruns(ctx, target))
	reached := killAtFirstGitHubCall(t, p)
	_, err := p.RecoverEvictedScaleSetWorkers(ctx, target)
	require.NoError(t, err)
	<-reached

	clock.advance(interruptedGrace)
	require.Len(t, openClaims(t, p, target), 1)
	assert.Empty(t, p.sweepInterruptedRecoveries(ctx))
}

// stopAfter is c for a process told to stop once a write to the ConfigMap named after has
// landed: stop runs, and every later call on a cancelled context fails as a real one does.
func stopAfter(c client.Client, after string, stop func()) client.Client {
	landed := func(ctx context.Context, o client.Object, write func() error) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		err := write()
		if _, ok := o.(*corev1.ConfigMap); ok && err == nil && o.GetName() == after {
			stop()
		}
		return err
	}
	return interceptor.NewClient(c.(client.WithWatch), interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, o client.Object, opts ...client.GetOption) error {
			if err := ctx.Err(); err != nil {
				return err
			}
			return c.Get(ctx, key, o, opts...)
		},
		List: func(ctx context.Context, c client.WithWatch, l client.ObjectList, opts ...client.ListOption) error {
			if err := ctx.Err(); err != nil {
				return err
			}
			return c.List(ctx, l, opts...)
		},
		Create: func(ctx context.Context, c client.WithWatch, o client.Object, opts ...client.CreateOption) error {
			return landed(ctx, o, func() error { return c.Create(ctx, o, opts...) })
		},
		Update: func(ctx context.Context, c client.WithWatch, o client.Object, opts ...client.UpdateOption) error {
			return landed(ctx, o, func() error { return c.Update(ctx, o, opts...) })
		},
	})
}

// stoppableTarget resolves only on a live context, as the reconciler's target does.
type stoppableTarget struct{ *stubTarget }

func (s stoppableTarget) Resolve(ctx context.Context) (*ResolvedSpec, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return s.stubTarget.Resolve(ctx)
}

// TestInterruptedRecovery_AStopAfterTheClaimLosesNothing: the context a recovery starts on
// is cancelled as the AGC is told to stop, which must neither fail the recovery nor end its
// claim with nothing re-run.
func TestInterruptedRecovery_AStopAfterTheClaimLosesNothing(t *testing.T) {
	oom := oomKilled(scaleSetWorkerPod(scaleSetPodName("gpu", "job1"), rightSizedAnnotations("4242")), "2Gi")
	oom.Annotations[AnnotationRunnerName], oom.Annotations[AnnotationStartedJobID] = "gpu-1", "job1"
	waits := func() *corev1.Pod { return evicted(mintedWorker("job-a", "myorg/repo-a", "111")) }
	claims, ledger := scaleSetRecoveryClaimsConfigMapName("gpu"), scaleSetRerunLedgerConfigMapName("gpu")
	for _, tc := range []struct {
		name string
		pod  *corev1.Pod
		// after is the ConfigMap whose write the stop follows.
		after string
		// started: the recovery stopped is the one its runner's start begins.
		started bool
		// want is the run re-run, "" where the disruption must still wait for a start.
		want string
	}{
		{"killed for memory", oom, claims, false, "4242"},
		{"about to wait for its runner's start", waits(), claims, false, ""},
		{"its runner's start came", waits(), ledger, true, "999"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, stop := context.WithCancel(context.Background())
			defer stop()
			c, _, srv, target := ledgerFixture(t)
			target.spec.MemoryRetry = throughputRetry()
			require.NoError(t, c.Create(ctx, tc.pod))
			clock := newTestClock()

			first := ledgerProvisioner(c, srv)
			first.now = clock.now
			if tc.started {
				waiting, err := first.RecoverEvictedScaleSetWorkers(ctx, target)
				require.NoError(t, err)
				<-waiting
			}
			first.Client = stopAfter(c, tc.after, stop)
			recovered, err := first.RecoverEvictedScaleSetWorkers(ctx, stoppableTarget{target})
			require.NoError(t, err)
			<-recovered
			if tc.started {
				started, err := first.markScaleSetJobStarted(ctx, stoppableTarget{target}, startOfJobX())
				require.NoError(t, err)
				<-started
			}
			require.Error(t, ctx.Err(), "the stop must land inside the recovery")

			next := ledgerProvisioner(c, srv)
			next.now = clock.now
			firstReconcile(t, next, target, nil)
			clock.advance(interruptedGrace)
			resumeAndRelease(t, next)
			live := context.Background()
			if tc.want == "" {
				assert.Equal(t, []string{"gpu-job-a"}, unstartedRunners(t, live, next, target))
				assert.Empty(t, rerunCounts(t, live, next, target))
				return
			}
			assert.Equal(t, map[string]int{tc.want: 1}, rerunCounts(t, live, next, target))
		})
	}
}

// unresolvedTarget fails to resolve while err is set.
type unresolvedTarget struct {
	*stubTarget
	err error
}

func (u *unresolvedTarget) Resolve(ctx context.Context) (*ResolvedSpec, error) {
	if u.err != nil {
		return nil, u.err
	}
	return u.stubTarget.Resolve(ctx)
}

// TestInterruptedRecovery_AnUnresolvedSetIsRetried: a set whose template cannot be resolved
// keeps its claim open, past the watch, until it can.
func TestInterruptedRecovery_AnUnresolvedSetIsRetried(t *testing.T) {
	ctx := context.Background()
	c, api, srv, target := ledgerFixture(t)
	clock := newTestClock()
	p := ledgerProvisioner(c, srv)
	p.now = clock.now
	pod := evicted(scaleSetWorkerPod(scaleSetPodName("gpu", "job1"), identityAnnotations()))
	require.NoError(t, p.claimDisruptionRecovery(ctx, target, pod.Name, "", recoveryCauseEviction, claimedWorkerOf(pod)))
	unresolved := &unresolvedTarget{stubTarget: target, err: errors.New("template not found")}
	require.NoError(t, p.AdoptPendingReruns(ctx, unresolved))
	clock.advance(interruptedWatch)

	require.Zero(t, resumeAndRelease(t, p))
	unresolved.err = nil
	require.Equal(t, 1, resumeAndRelease(t, p))
	assert.Equal(t, int64(1), api.reruns.Load())
}

func TestPruneRecoveryClaims_KeepsOpenClaimsLonger(t *testing.T) {
	now := newTestClock().now()
	l := &recoveryClaimLedger{Claims: map[string]recoveryClaim{
		"ended":        {ClaimedAt: now.Add(-recoveryClaimTTL - time.Second)},
		"open":         {ClaimedAt: now.Add(-recoveryClaimTTL - time.Second), Worker: &claimedWorker{}},
		"open-expired": {ClaimedAt: now.Add(-openRecoveryClaimTTL - time.Second), Worker: &claimedWorker{}},
	}}
	pruneRecoveryClaims(l, now)
	assert.Equal(t, []string{"open"}, slices.Collect(maps.Keys(l.Claims)))

	for i := range maxRecoveryClaims {
		l.Claims[fmt.Sprintf("newer-%d", i)] = recoveryClaim{ClaimedAt: now}
	}
	pruneRecoveryClaims(l, now)
	assert.Len(t, l.Claims, maxRecoveryClaims)
	assert.Contains(t, l.Claims, "open", "the cap drops an ended claim before an older open one")
}
