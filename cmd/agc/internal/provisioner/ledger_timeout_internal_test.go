package provisioner

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

// writeFate is what the apiserver does with a write whose caller never hears back.
type writeFate string

const (
	fateLanded writeFate = "applied, the answer lost"
	fateLost   writeFate = "never applied"
	fateLate   writeFate = "applied after the caller gave up"
)

var writeFates = []writeFate{fateLanded, fateLost, fateLate}

// hungAPI hangs calls on one ConfigMap until their context ends, as client-go does when
// the apiserver does not answer. It ends an expiringContext itself, so a loaded host cannot
// time out the healthy calls before the hang.
type hungAPI struct {
	mu        sync.Mutex
	configMap string
	onRead    bool
	fate      writeFate
	left      int
	late      func()
	reached   chan struct{}
	testEnded chan struct{}
}

func newHungAPI(t *testing.T) *hungAPI {
	t.Helper()
	h := &hungAPI{reached: make(chan struct{}, 16), testEnded: make(chan struct{})}
	t.Cleanup(func() { close(h.testEnded) })
	return h
}

// hang makes the next n writes of configMap hang, meeting fate.
func (h *hungAPI) hang(configMap string, fate writeFate, n int) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.configMap, h.fate, h.left, h.onRead = configMap, fate, n, false
}

// hangRead makes the next read of configMap hang.
func (h *hungAPI) hangRead(configMap string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.configMap, h.left, h.onRead = configMap, 1, true
}

// deliverLate applies the write fateLate held back, if there is one.
func (h *hungAPI) deliverLate() {
	h.mu.Lock()
	late := h.late
	h.late = nil
	h.mu.Unlock()
	if late != nil {
		late()
	}
}

func (h *hungAPI) take(name string, read bool) (writeFate, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.left == 0 || name != h.configMap || read != h.onRead {
		return "", false
	}
	h.left--
	return h.fate, true
}

func (h *hungAPI) wait(ctx context.Context) error {
	h.reached <- struct{}{}
	if expire, ok := ctx.Value(expireKey{}).(func()); ok {
		expire()
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-h.testEnded:
		return errors.New("the test ended with the call still hung")
	}
}

func (h *hungAPI) write(ctx context.Context, obj client.Object, apply func(context.Context, client.Object) error) error {
	cm, isCM := obj.(*corev1.ConfigMap)
	if !isCM {
		return apply(ctx, obj)
	}
	fate, hung := h.take(cm.Name, false)
	if !hung {
		return apply(ctx, obj)
	}
	sent := cm.DeepCopy()
	switch fate {
	case fateLanded:
		if err := apply(context.WithoutCancel(ctx), sent); err != nil {
			return err
		}
	case fateLate:
		h.mu.Lock()
		h.late = func() { _ = apply(context.WithoutCancel(ctx), sent) }
		h.mu.Unlock()
	}
	return h.wait(ctx)
}

func (h *hungAPI) funcs() interceptor.Funcs {
	return interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if _, isCM := obj.(*corev1.ConfigMap); isCM {
				if _, hung := h.take(key.Name, true); hung {
					return h.wait(ctx)
				}
			}
			return c.Get(ctx, key, obj, opts...)
		},
		Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			return h.write(ctx, obj, func(ctx context.Context, obj client.Object) error { return c.Create(ctx, obj, opts...) })
		},
		Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
			return h.write(ctx, obj, func(ctx context.Context, obj client.Object) error { return c.Update(ctx, obj, opts...) })
		},
	}
}

type expireKey struct{}

// expiringContext passes its deadline when the func it holds under expireKey is called.
type expiringContext struct {
	context.Context
	expired chan struct{}
	once    sync.Once
}

func newExpiringContext(ctx context.Context) (context.Context, context.CancelFunc) {
	return &expiringContext{Context: ctx, expired: make(chan struct{})}, func() {}
}

func (e *expiringContext) Done() <-chan struct{} { return e.expired }

func (e *expiringContext) Err() error {
	select {
	case <-e.expired:
		return context.DeadlineExceeded
	default:
		return e.Context.Err()
	}
}

func (e *expiringContext) Value(key any) any {
	if _, ok := key.(expireKey); ok {
		return func() { e.once.Do(func() { close(e.expired) }) }
	}
	return e.Context.Value(key)
}

// stallTimeout is a real timeout, for the test that has to wait one out.
const stallTimeout = 3 * time.Second

// TestLedgerWrites_AHungCallDoesNotStallAnotherSet hangs one set's ledger call on the
// reconcile path's context, which has no deadline, and updates another set's ledger.
func TestLedgerWrites_AHungCallDoesNotStallAnotherSet(t *testing.T) {
	claim := func(p *Provisioner, target Target) error {
		return p.claimDisruptionRecovery(context.Background(), target, "runner-"+target.Key().Name, "", recoveryCauseDeletion, nil)
	}
	reserve := func(p *Provisioner, target Target) error {
		return p.recordSelfCancel(context.Background(), target, "1", 1)
	}
	for _, tc := range []struct {
		name   string
		cm     string
		update func(*Provisioner, Target) error
		read   bool
	}{
		{"claims, hung on the read", scaleSetRecoveryClaimsConfigMapName("gpu"), claim, true},
		{"claims, hung on the write", scaleSetRecoveryClaimsConfigMapName("gpu"), claim, false},
		{"failure ledger, hung on the read", scaleSetRerunLedgerConfigMapName("gpu"), reserve, true},
		{"failure ledger, hung on the write", scaleSetRerunLedgerConfigMapName("gpu"), reserve, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			api := newHungAPI(t)
			p, hung, _, _, _ := recoveryFixtureWith(t, api.funcs())
			p.ledgerWriteContext = func(ctx context.Context) (context.Context, context.CancelFunc) {
				return context.WithTimeout(ctx, stallTimeout)
			}
			other := &stubTarget{key: client.ObjectKey{Namespace: "team-a", Name: "cpu"}, spec: hung.spec}
			if tc.read {
				api.hangRead(tc.cm)
			} else {
				api.hang(tc.cm, fateLost, 1)
			}

			hungErr, otherErr := make(chan error, 1), make(chan error, 1)
			go func() { hungErr <- tc.update(p, hung) }()
			<-api.reached
			go func() { otherErr <- tc.update(p, other) }()

			select {
			case err := <-otherErr:
				require.NoError(t, err, "the other set's update must land")
			case <-time.After(10 * stallTimeout):
				t.Fatal("one set's hung ledger call still stalls another set's update")
			}
			err := <-hungErr
			require.ErrorIs(t, err, errLedgerTimedOut)
			require.ErrorIs(t, err, context.DeadlineExceeded)
		})
	}
}

// timeoutFixture is a set with one disrupted worker, on a process old enough that its
// startup watch for another process's open claims is over.
type timeoutFixture struct {
	*Provisioner
	api    *hungAPI
	target *stubTarget
	clock  *testClock
	reruns func() int64
	paths  chan string
}

func newTimeoutFixture(t *testing.T, pod *corev1.Pod) timeoutFixture {
	t.Helper()
	ctx := context.Background()
	api := newHungAPI(t)
	p, target, _, count, paths := recoveryFixtureWith(t, api.funcs(), pod)
	p.ledgerWriteContext = newExpiringContext
	p.EvictionRerunRetryInterval = time.Millisecond
	clock := newTestClock()
	clock.advance(time.Since(clock.now()))
	p.now = clock.now
	require.NoError(t, p.AdoptPendingReruns(ctx, target))
	clock.advance(interruptedWatch)
	require.Empty(t, p.sweepInterruptedRecoveries(ctx))
	sets, _ := p.interrupted.snapshot()
	require.Empty(t, sets, "the startup watch must be over, or it hides a claim nothing else finishes")
	return timeoutFixture{Provisioner: p, api: api, target: target, clock: clock, reruns: count.Load, paths: paths}
}

func (f timeoutFixture) scan(t *testing.T) {
	t.Helper()
	done, err := f.RecoverEvictedScaleSetWorkers(context.Background(), f.target)
	require.NoError(t, err)
	<-done
}

// settle runs what follows a timed-out write in a live AGC: the write that lands late, the
// next reconcile's scan, and the sweeper past every wait.
func (f timeoutFixture) settle(t *testing.T) {
	t.Helper()
	f.api.deliverLate()
	f.scan(t)
	for range 2 {
		f.clock.advance(interruptedGrace)
		resumeAndRelease(t, f.Provisioner)
	}
	for range 2 {
		f.clock.advance(unstartedWait)
		resumeAndRelease(t, f.Provisioner)
	}
}

// TestLedgerWrites_AreBoundedByDefault: an update on a context with no deadline gets one.
func TestLedgerWrites_AreBoundedByDefault(t *testing.T) {
	p, target, _, _, _ := recoveryFixtureWith(t, interceptor.Funcs{
		Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			deadline, ok := ctx.Deadline()
			assert.True(t, ok, "%s is written with no deadline", obj.GetName())
			assert.LessOrEqual(t, time.Until(deadline), ledgerWriteTimeout)
			return c.Create(ctx, obj, opts...)
		},
	})
	require.NoError(t, p.claimDisruptionRecovery(context.Background(), target, "w", "", recoveryCauseDeletion, nil))
	require.NoError(t, p.recordSelfCancel(context.Background(), target, "1", 1))
}

// TestLedgerTimeout_ATimedOutClaimIsRecoveredOnce: the reconcile scan's claim times out,
// and whatever became of the write, the disruption is re-run once.
func TestLedgerTimeout_ATimedOutClaimIsRecoveredOnce(t *testing.T) {
	for _, fate := range writeFates {
		t.Run(string(fate), func(t *testing.T) {
			t.Parallel()
			f := newTimeoutFixture(t, evicted(scaleSetWorkerPod(scaleSetPodName("gpu", "job1"), identityAnnotations())))
			f.api.hang(scaleSetRecoveryClaimsConfigMapName("gpu"), fate, 1)
			f.scan(t)
			require.Len(t, f.api.reached, 1, "the claim must have hung")
			require.Zero(t, f.reruns())

			f.settle(t)
			assert.Equal(t, int64(1), f.reruns())
			assert.Equal(t, map[string]int{"4242": 1}, rerunCounts(t, context.Background(), f.Provisioner, f.target))
			assert.Empty(t, openClaims(t, f.Provisioner, f.target))
		})
	}
}

// TestLedgerTimeout_ATimedOutReservationIsMadeOnce: the claimed recovery's reservation
// times out, and the retry takes the slot the first call took, if it took one.
func TestLedgerTimeout_ATimedOutReservationIsMadeOnce(t *testing.T) {
	for _, fate := range writeFates {
		t.Run(string(fate), func(t *testing.T) {
			t.Parallel()
			pod := evicted(scaleSetWorkerPod(scaleSetPodName("gpu", "job1"), identityAnnotations()))
			f := newTimeoutFixture(t, pod)
			f.api.hang(scaleSetRerunLedgerConfigMapName("gpu"), fate, 1)
			f.scan(t)
			require.Len(t, f.api.reached, 1, "the reservation must have hung")

			f.settle(t)
			assert.Equal(t, int64(1), f.reruns())
			assert.Equal(t, map[string]int{"4242": 1}, rerunCounts(t, context.Background(), f.Provisioner, f.target))
			assert.Equal(t, float64(1), testutil.ToFloat64(f.Metrics.EvictionRetries.WithLabelValues("team-a", "gpu", recoveryCauseEviction)))
			assert.NotContains(t, f.target.events, "EvictionRerunFailed")
		})
	}
}

// TestLedgerTimeout_ATimedOutWaitRecoversTheStartedJobOnce: recording a disruption to wait
// for its runner's start times out, and only the job the start names is re-run.
func TestLedgerTimeout_ATimedOutWaitRecoversTheStartedJobOnce(t *testing.T) {
	for _, fate := range writeFates {
		t.Run(string(fate), func(t *testing.T) {
			t.Parallel()
			f := newTimeoutFixture(t, evicted(mintedWorker("job-a", "myorg/repo-a", "111")))
			f.api.hang(scaleSetRerunLedgerConfigMapName("gpu"), fate, 1)
			f.scan(t)
			require.Len(t, f.api.reached, 1, "the wait's write must have hung")

			f.api.deliverLate()
			started, err := f.markScaleSetJobStarted(context.Background(), f.target, startOfJobX())
			require.NoError(t, err)
			<-started
			f.settle(t)
			assert.Equal(t, []string{"/repos/myorg/repo-x/actions/runs/999/rerun-failed-jobs"}, reruns(f.paths))
			assert.Equal(t, map[string]int{"999": 1}, rerunCounts(t, context.Background(), f.Provisioner, f.target))
		})
	}
}

// TestLedgerTimeout_ATimedOutWaitEndsWithoutAStart: the same timeout where no start ever
// comes ends in the re-run of the job the worker was created for.
func TestLedgerTimeout_ATimedOutWaitEndsWithoutAStart(t *testing.T) {
	for _, fate := range writeFates {
		t.Run(string(fate), func(t *testing.T) {
			t.Parallel()
			f := newTimeoutFixture(t, evicted(mintedWorker("job-a", "myorg/repo-a", "111")))
			f.api.hang(scaleSetRerunLedgerConfigMapName("gpu"), fate, 1)
			f.scan(t)
			require.Len(t, f.api.reached, 1, "the wait's write must have hung")

			f.settle(t)
			assert.Equal(t, []string{"/repos/myorg/repo-a/actions/runs/111/rerun-failed-jobs"}, reruns(f.paths))
			assert.Equal(t, map[string]int{"111": 1}, rerunCounts(t, context.Background(), f.Provisioner, f.target))
			assert.Empty(t, openClaims(t, f.Provisioner, f.target))
		})
	}
}

// TestLedgerTimeout_ATimedOutTakeRecoversTheStartedJobOnce: the start's removal of the
// disruption waiting for it times out, and the started job is still re-run once.
func TestLedgerTimeout_ATimedOutTakeRecoversTheStartedJobOnce(t *testing.T) {
	for _, fate := range writeFates {
		t.Run(string(fate), func(t *testing.T) {
			t.Parallel()
			f := newTimeoutFixture(t, evicted(mintedWorker("job-a", "myorg/repo-a", "111")))
			f.scan(t)
			require.Equal(t, []string{"gpu-job-a"}, unstartedRunners(t, context.Background(), f.Provisioner, f.target))

			f.api.hang(scaleSetRerunLedgerConfigMapName("gpu"), fate, 1)
			started, err := f.markScaleSetJobStarted(context.Background(), f.target, startOfJobX())
			require.NoError(t, err)
			<-started
			require.Len(t, f.api.reached, 1, "the take must have hung")

			f.settle(t)
			assert.Equal(t, []string{"/repos/myorg/repo-x/actions/runs/999/rerun-failed-jobs"}, reruns(f.paths))
			assert.Equal(t, map[string]int{"999": 1}, rerunCounts(t, context.Background(), f.Provisioner, f.target))
			assert.Empty(t, openClaims(t, f.Provisioner, f.target))
		})
	}
}

// TestLedgerTimeout_ATimedOutUnknownKillIsReportedOnce: claiming an out-of-memory kill with
// no job start times out, and the operator is told of it once.
func TestLedgerTimeout_ATimedOutUnknownKillIsReportedOnce(t *testing.T) {
	for _, fate := range writeFates {
		t.Run(string(fate), func(t *testing.T) {
			t.Parallel()
			pod := oomKilled(scaleSetWorkerPod(scaleSetPodName("gpu", "job1"), rightSizedAnnotations("4242")), "2Gi")
			pod.Annotations[AnnotationRunnerName] = "gpu-1"
			pod.Status.ContainerStatuses[0].State.Terminated.FinishedAt = metav1.Now()
			f := newTimeoutFixture(t, pod)
			f.scan(t)
			f.clock.advance(startWait)

			f.api.hang(scaleSetRecoveryClaimsConfigMapName("gpu"), fate, 1)
			f.scan(t)
			require.Len(t, f.api.reached, 1, "the claim must have hung")
			f.settle(t)
			assert.Equal(t, []string{"EvictionRecoveryIdentityUnknown"}, f.target.events)
			assert.Zero(t, f.reruns())
		})
	}
}

// TestLedgerTimeout_AClaimTimedOutDuringASweepIsStillWatched: the claim times out while a
// sweep is ending the set's watch, and is still recovered with its pod gone.
func TestLedgerTimeout_AClaimTimedOutDuringASweepIsStillWatched(t *testing.T) {
	for _, fate := range []writeFate{fateLanded, fateLate} {
		t.Run(string(fate), func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			pod := evicted(scaleSetWorkerPod(scaleSetPodName("gpu", "job1"), identityAnnotations()))
			f := newTimeoutFixture(t, pod)
			// The sweep reads the failure ledger for an open claim, after it copied the watch.
			require.NoError(t, f.claimDisruptionRecovery(ctx, f.target, "old", "", recoveryCauseDeletion, &claimedWorker{RunID: "7"}))
			_, _, err := f.reserveScaleSetRerun(ctx, f.target, "7", &rerunDisruption{key: "old", failedAttempt: 1}, recoveryCauseDeletion, 2, nil)
			require.NoError(t, err)
			f.watchInterrupted(f.target)
			f.clock.advance(interruptedWatch)

			var during sync.Once
			f.APIReader = interceptor.NewClient(f.Client.(client.WithWatch), interceptor.Funcs{
				Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					if key.Name == scaleSetRerunLedgerConfigMapName("gpu") {
						during.Do(func() {
							f.api.hang(scaleSetRecoveryClaimsConfigMapName("gpu"), fate, 1)
							f.scan(t)
							f.api.deliverLate()
							require.NoError(t, f.Client.Delete(ctx, pod.DeepCopy()))
						})
					}
					return c.Get(ctx, key, obj, opts...)
				},
			})
			f.sweepInterruptedRecoveries(ctx)
			require.Len(t, f.api.reached, 1, "the claim must have hung")
			require.Contains(t, openClaims(t, f.Provisioner, f.target), pod.Name)

			f.settle(t)
			assert.Equal(t, int64(1), f.reruns())
			assert.Empty(t, openClaims(t, f.Provisioner, f.target))
		})
	}
}

// TestLedgerTimeout_ATimedOutReleaseStillReRunsTheRest: recording the re-run of one killed
// matrix leg times out, and what is left of the run is re-run as without the timeout.
func TestLedgerTimeout_ATimedOutReleaseStillReRunsTheRest(t *testing.T) {
	const none writeFate = "no timeout"
	for _, tc := range []struct {
		name   string
		more   []runJob
		killed []string
		want   []string
	}{
		{"cancelled siblings", nil, []string{"a"}, []string{"r-a", "failed-jobs"}},
		{"another matrix that lost a leg", []runJob{
			{name: "x", runner: "r-x", conclusion: "failure"},
			{name: "y", runner: "r-y", conclusion: "cancelled"},
			{name: "gatex", runner: "r-gatex", conclusion: "failure", needs: []string{"x", "y"}, gate: true},
		}, []string{"a", "x"}, []string{"r-a", "r-x", "failed-jobs"}},
	} {
		for _, fate := range append([]writeFate{none}, writeFates...) {
			t.Run(tc.name+", "+string(fate), func(t *testing.T) {
				t.Parallel()
				p, runs, target, clock, _ := jobsFixture(t, matrixJobs("cancelled", "cancelled", tc.more...)...)
				target.spec.MaxEvictionRetries = 3
				for _, job := range tc.killed {
					parkKill(p, target, "pod-"+job, job, "r-"+job)
				}
				api := newHungAPI(t)
				p.Client = interceptor.NewClient(p.Client.(client.WithWatch), api.funcs())
				p.ledgerWriteContext = newExpiringContext
				p.EvictionRerunRetryInterval = time.Millisecond
				var once sync.Once
				p.Client = interceptor.NewClient(p.Client.(client.WithWatch), interceptor.Funcs{
					Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
						cm, isCM := obj.(*corev1.ConfigMap)
						if isCM && fate != none && strings.Contains(cm.Data[rerunLedgerDataKey], `"startedAttempt"`) {
							once.Do(func() { api.hang(cm.Name, fate, 1) })
						}
						return c.Update(ctx, obj, opts...)
					},
				})
				for range 6 {
					runs.conclude()
					clock.advance(10 * time.Minute)
					for _, done := range p.sweepPendingReruns(context.Background()) {
						<-done
					}
					api.deliverLate()
				}
				if fate != none {
					require.Len(t, api.reached, 1, "the release's write must have hung")
				}
				assert.Equal(t, tc.want, runs.accepted())
				assert.Empty(t, readLedger(t, p, target).Pending)
				assert.Empty(t, target.events)
			})
		}
	}
}

// TestLedgerTimeout_ATimedOutExpiryIsReportedOnce: ending an abandoned run's wait times out,
// and the operator is told once that the run was not re-run.
func TestLedgerTimeout_ATimedOutExpiryIsReportedOnce(t *testing.T) {
	for _, fate := range writeFates {
		t.Run(string(fate), func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			f := newAbandonedWaitFixture(t)
			p := f.newP()
			f.abandon(p)
			require.Len(t, f.parked(t, p), 1)
			f.target.events = nil
			api := newHungAPI(t)
			p.Client = interceptor.NewClient(p.Client.(client.WithWatch), api.funcs())
			p.ledgerWriteContext = newExpiringContext
			f.clock.advance(defaultAbandonedRerunWaitWindow)

			api.hang(scaleSetRerunLedgerConfigMapName("gpu"), fate, 1)
			for range 3 {
				sweepAndWait(t, p, ctx, 0)
				api.deliverLate()
			}
			require.Len(t, api.reached, 1, "ending the wait must have hung")
			assert.Equal(t, []string{"AbandonedRunRerunExpired"}, f.target.events)
			assert.Equal(t, float64(1), testutil.ToFloat64(p.Metrics.AbandonedRunRerunWaits.WithLabelValues("team-a", "gpu", abandonedRerunOutcomeExpired)))
			assert.Empty(t, f.parked(t, p))
		})
	}
}

// TestAbandonedWait_ExpiryIsReportedByTheProcessThatEndsIt: a wait another process ended is
// not reported again.
func TestAbandonedWait_ExpiryIsReportedByTheProcessThatEndsIt(t *testing.T) {
	ctx := context.Background()
	f := newAbandonedWaitFixture(t)
	first, second := f.newP(), f.newP()
	f.abandon(first)
	require.NoError(t, second.AdoptPendingReruns(ctx, f.target))
	require.Len(t, second.pendingAbandonedRerunKeys(), 1)
	f.target.events = nil
	f.clock.advance(defaultAbandonedRerunWaitWindow)
	sweepAndWait(t, first, ctx, 0)
	sweepAndWait(t, second, ctx, 0)
	assert.Equal(t, []string{"AbandonedRunRerunExpired"}, f.target.events)
	assert.Empty(t, second.pendingAbandonedRerunKeys())
}
