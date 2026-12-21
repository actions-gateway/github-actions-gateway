package provisioner

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
)

// An abandoned run's wait is released only by a worker placed with at least the
// abandoned worker's CPU and memory requests, and a worker removed unschedulable while
// it requested a raised memory floor is reported.

func requests(cpu, memory string) corev1.ResourceList {
	out := corev1.ResourceList{}
	if cpu != "" {
		out[corev1.ResourceCPU] = resource.MustParse(cpu)
	}
	if memory != "" {
		out[corev1.ResourceMemory] = resource.MustParse(memory)
	}
	return out
}

// sized gives pod's runner container the requests r.
func sized(pod *corev1.Pod, r corev1.ResourceList) *corev1.Pod {
	pod.Spec.Containers = []corev1.Container{{Name: runnerContainer, Image: "runner:test",
		Resources: corev1.ResourceRequirements{Requests: r}}}
	return pod
}

func (f *abandonedWaitFixture) abandonSized(p *Provisioner, needs corev1.ResourceList) {
	p.forceCancelAbandonedRun(context.Background(), f.target, "myorg", "myrepo", "4242", evictionTierScaleSet,
		discardLog, rerunDisruption{key: "pod-a", job: "build", needs: needs})
}

func (f *abandonedWaitFixture) placeSized(t *testing.T, name string, r corev1.ResourceList) {
	t.Helper()
	pod := sized(workerPod(name, "gpu", f.clock.now()), r)
	pod.Namespace = "team-a"
	require.NoError(t, f.c.Create(context.Background(), pod))
}

// TestAbandonedWait_ReleasedOnlyByAWorkerAtLeastAsLarge: the wait records the abandoned
// worker's requests in the ledger, a restarted AGC adopts them, and only a placed worker
// covering both CPU and memory releases it.
func TestAbandonedWait_ReleasedOnlyByAWorkerAtLeastAsLarge(t *testing.T) {
	needs := requests("2", "12672Mi")
	for _, tc := range []struct {
		name    string
		placed  corev1.ResourceList
		podWide corev1.ResourceList
		release bool
	}{
		{name: "smaller on memory", placed: requests("2", "4Gi")},
		{name: "larger on CPU, smaller on memory", placed: requests("4", "12Gi")},
		{name: "larger on memory, smaller on CPU", placed: requests("1", "16Gi")},
		{name: "no requests at all", placed: corev1.ResourceList{}},
		{name: "equal", placed: requests("2", "12672Mi"), release: true},
		{name: "larger on both", placed: requests("3", "16Gi"), release: true},
		{name: "pod-level requests cover it", placed: requests("1", "1Gi"), podWide: requests("2", "13Gi"), release: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			f := newAbandonedWaitFixture(t)
			f.abandonSized(f.newP(), needs)
			assert.Equal(t, needs, f.parked(t, f.newP())["4242"].Requests, "the ledger holds the abandoned worker's size")

			after := f.newP()
			require.NoError(t, after.AdoptPendingReruns(ctx, f.target))
			f.clock.advance(time.Minute)
			pod := sized(workerPod("placed", "gpu", f.clock.now()), tc.placed)
			pod.Namespace = "team-a"
			if tc.podWide != nil {
				pod.Spec.Resources = &corev1.ResourceRequirements{Requests: tc.podWide}
			}
			require.NoError(t, f.c.Create(ctx, pod))
			f.clock.advance(time.Minute)

			if !tc.release {
				sweepAndWait(t, after, ctx, 0)
				_, reruns := f.api.counts()
				assert.Zero(t, reruns, "a worker that would not hold the abandoned one proves nothing for it")
				assert.Contains(t, f.parked(t, after), "4242", "the wait stands")
				return
			}
			sweepAndWait(t, after, ctx, 1)
			sweepPendingAndWait(t, after, ctx, 1)
			_, reruns := f.api.counts()
			assert.Equal(t, 1, reruns)
		})
	}
}

// TestAbandonedWait_WithNoRecordedSizeAnyWorkerReleasesIt: a wait an older AGC parked
// carries no requests, and keeps the rule it was parked under.
func TestAbandonedWait_WithNoRecordedSizeAnyWorkerReleasesIt(t *testing.T) {
	ctx := context.Background()
	f := newAbandonedWaitFixture(t)
	f.abandonSized(f.newP(), nil)
	assert.Nil(t, f.parked(t, f.newP())["4242"].Requests)

	after := f.newP()
	require.NoError(t, after.AdoptPendingReruns(ctx, f.target))
	f.clock.advance(time.Minute)
	f.placeSized(t, "tiny", requests("100m", "64Mi"))
	f.clock.advance(time.Minute)
	sweepAndWait(t, after, ctx, 1)
	sweepPendingAndWait(t, after, ctx, 1)

	_, reruns := f.api.counts()
	assert.Equal(t, 1, reruns)
}

// TestAbandonedWait_ExpiryNamesTheSizeNoWorkerReached: the Event a sized wait expires
// with says a worker at least as large was what never came.
func TestAbandonedWait_ExpiryNamesTheSizeNoWorkerReached(t *testing.T) {
	ctx := context.Background()
	f := newAbandonedWaitFixture(t)
	p := f.newP()
	f.abandonSized(p, requests("2", "12672Mi"))
	f.clock.advance(time.Minute)
	f.placeSized(t, "small", requests("2", "4Gi"))
	f.clock.advance(defaultAbandonedRerunWaitWindow)
	sweepAndWait(t, p, ctx, 0)

	require.Contains(t, f.target.events, "AbandonedRunRerunExpired")
	assert.Contains(t, f.target.messages[len(f.target.messages)-1],
		"requesting at least as much as the abandoned one (cpu 2, memory 12672Mi)")
}

// raisedReap is the reaped worker of job "build" of run 111, unschedulable, its runner
// requesting memory.
func raisedReap(memory string) *corev1.Pod {
	pod := sized(reapedWorkerOf("job-a"), requests("", memory))
	pod.Annotations[annotationJobName] = "build"
	pod.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodScheduled, Status: corev1.ConditionFalse,
		Reason: corev1.PodReasonUnschedulable, Message: "0/9 nodes are available: 9 Insufficient memory."}}
	return pod
}

// TestReap_AnUnplacedRaiseIsReported: the reaper removing a worker that never placed
// while it requested a raised floor records an Event naming the raise, the scheduler's
// message and maxRequests.memory, and the run's wait carries the worker's size.
func TestReap_AnUnplacedRaiseIsReported(t *testing.T) {
	floor := func(requestsFollow bool) memoryFloor {
		return memoryFloor{Pod: "killed", Container: runnerContainer, KilledLimit: resource.MustParse("12369Mi"),
			Limit: resource.MustParse("12672Mi"), RequestsFollow: requestsFollow}
	}
	for _, tc := range []struct {
		name   string
		floor  *memoryFloor
		pod    *corev1.Pod
		report bool
	}{
		{name: "raised and unschedulable", floor: new(floor(true)), pod: raisedReap("12672Mi"), report: true},
		{name: "no floor", pod: raisedReap("12672Mi")},
		{name: "the raise left the request alone", floor: new(floor(false)), pod: raisedReap("12672Mi")},
		{name: "not above the killed limit", floor: new(floor(true)), pod: raisedReap("12369Mi")},
		{name: "never judged unschedulable", floor: new(floor(true)), pod: func() *corev1.Pod {
			p := raisedReap("12672Mi")
			p.Status.Conditions = nil
			return p
		}()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			api := &runningRunAPI{jobs: jobsStuckOnly, jobsStatus: http.StatusOK}
			f := abandonedFixtureOn(t, api)
			if tc.floor != nil {
				_, err := f.p.recordMemoryFloor(ctx, f.target, "111", "build", *tc.floor)
				require.NoError(t, err)
			}

			<-f.p.RecoverAbandonedScaleSetWorker(ctx, f.target, tc.pod)

			assert.Len(t, api.cancels(), 1, "the run is force-cancelled either way")
			if !tc.report {
				assert.NotContains(t, f.target.events, "RaisedMemoryUnplaced")
				return
			}
			require.Equal(t, []string{"RaisedMemoryUnplaced"}, f.target.events)
			msg := f.target.messages[0]
			assert.Contains(t, msg, "12672Mi from 12369Mi")
			assert.Contains(t, msg, "0/9 nodes are available: 9 Insufficient memory.")
			assert.Contains(t, msg, "spec.sizing.maxRequests.memory")
			l, _, err := f.p.readRerunLedger(ctx, f.target)
			require.NoError(t, err)
			assert.Equal(t, requests("", "12672Mi"), l.Abandoned["111"].Requests)
		})
	}
}
