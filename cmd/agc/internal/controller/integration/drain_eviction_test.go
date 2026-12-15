//go:build integration

package integration_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/actions-gateway/github-actions-gateway/agc/internal/controller"
	"github.com/actions-gateway/github-actions-gateway/agc/internal/provisioner"
	"github.com/actions-gateway/github-actions-gateway/api/v2"
	"github.com/actions-gateway/github-actions-gateway/scaleset"
	"github.com/actions-gateway/github-actions-gateway/scaleset/scalesettest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// What a node drain reaches on each tier. `kubectl drain` POSTs to a pod's eviction
// subresource, and an admitted eviction is a DELETE. envtest runs no kubelet, so an
// evicted pod vanishes with no terminal phase, which is the unrecovered side; the
// recovered side holds the pod with a finalizer while the status a real kubelet
// publishes (deletion mark, then PodFailed with the container exit) is written.
// Criteria: docs/design/07-test-plan.md §7.2, "Node-drain recovery boundary". Design:
// docs/design/04-operational-flows.md §4.3, "Which disruptions are recovered, and
// which are not". Operator-facing: docs/operations/troubleshooting.md, "Draining a
// Worker Auto-Re-Runs the Jobs It Interrupts".

// evictPod POSTs to the pod's eviction subresource, which is precisely what
// `kubectl drain` does for each pod it removes. It deliberately does NOT delete the pod
// directly: the whole question is whether the API path a drain uses reaches eviction
// recovery, and a plain Delete would beg it.
func evictPod(t *testing.T, pod *corev1.Pod) {
	t.Helper()
	err := k8sClient.SubResource("eviction").Create(ctx, pod, &policyv1.Eviction{
		ObjectMeta: metav1.ObjectMeta{Namespace: pod.Namespace, Name: pod.Name},
	})
	require.NoError(t, err, "the eviction subresource must admit the worker pod (no PDB guards worker pods)")
}

// requirePodGone blocks until the pod is absent from the API server.
func requirePodGone(t *testing.T, namespace, name string) {
	t.Helper()
	require.Eventually(t, func() bool {
		var got corev1.Pod
		err := k8sClient.Get(ctx, types.NamespacedName{Namespace: namespace, Name: name}, &got)
		return apierrors.IsNotFound(err)
	}, 20*time.Second, 50*time.Millisecond, "an admitted eviction must remove the worker pod")
}

// startJobOnWorker delivers jobID's JobStarted naming pod's runner and waits for the start
// to be stamped on it. A worker that ran a job has had its start handled; a disruption of
// one whose start has not been waits up to 5 minutes for it.
func startJobOnWorker(t *testing.T, srv *scalesettest.Server, ssID int, jobID string, pod *corev1.Pod) {
	t.Helper()
	require.True(t, srv.StartAssignedJob(ssID, jobID, pod.Annotations[provisioner.AnnotationRunnerName]))
	require.Eventually(t, func() bool {
		if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(pod), pod); err != nil {
			return false
		}
		return pod.Annotations[provisioner.AnnotationStartedJobID] == jobID
	}, 20*time.Second, 50*time.Millisecond, "the job's start must be recorded on its worker")
}

// rerunCounter is a stand-in for the GitHub REST API that counts rerun-failed-jobs
// calls. Both tiers reach GitHub through the same handleEviction → rerunFailedJobs
// path, so one counter is the observable for "recovery fired" on either. A run read
// answers with runAttemptBody.
func rerunCounter(t *testing.T) (*httptest.Server, *atomic.Int64) {
	t.Helper()
	srv, reruns, _ := gitHubCalls(t)
	return srv, reruns
}

// gitHubCalls is rerunCounter that also counts force-cancel calls.
func gitHubCalls(t *testing.T) (srv *httptest.Server, reruns, cancels *atomic.Int64) {
	t.Helper()
	reruns, cancels = new(atomic.Int64), new(atomic.Int64)
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.Contains(r.URL.Path, "rerun-failed-jobs"):
			reruns.Add(1)
		case strings.HasSuffix(r.URL.Path, "/force-cancel"):
			cancels.Add(1)
		case r.Method == http.MethodGet:
			w.WriteHeader(http.StatusOK)
			_ = json.NewEncoder(w).Encode(runAttemptBody(reruns.Load()))
			return
		}
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(map[string]string{})
	}))
	t.Cleanup(srv.Close)
	return srv, reruns, cancels
}

// runAttemptBody is a run read's answer after reruns accepted re-runs: the scale-set
// tier keys its re-run budget on run_attempt and refuses a run without one, and live
// GitHub starts a new attempt for each re-run. The run has concluded, which a parked
// re-run waits for.
func runAttemptBody(reruns int64) map[string]any {
	return map[string]any{"run_attempt": reruns + 1, "status": "completed", "conclusion": "failure"}
}

// holdWithFinalizer pins the pod in the API through its deletion, so the object
// sequence a real kubelet produces on a drained running worker — deletionTimestamp
// first, terminal phase second — can be reproduced on an apiserver that has no kubelet
// to hold the object open. The cleanup removes the finalizer so the pod (and its
// namespace) can be reclaimed.
func holdWithFinalizer(t *testing.T, namespace, name string) {
	t.Helper()
	var pod corev1.Pod
	require.NoError(t, k8sClient.Get(ctx, types.NamespacedName{Namespace: namespace, Name: name}, &pod))
	pod.Finalizers = append(pod.Finalizers, "test.actions-gateway.com/hold")
	require.NoError(t, k8sClient.Update(ctx, &pod))
	t.Cleanup(func() {
		bg := context.Background()
		var fresh corev1.Pod
		if err := k8sClient.Get(bg, types.NamespacedName{Namespace: namespace, Name: name}, &fresh); err != nil {
			return
		}
		fresh.Finalizers = nil
		_ = k8sClient.Update(bg, &fresh)
	})
}

// releaseFinalizer drops the test hold so a pod whose deletion is already requested is
// really removed — the second half of holdWithFinalizer, for a test that needs the pod
// to exist for the claim and then to be gone.
func releaseFinalizer(t *testing.T, namespace, name string) {
	t.Helper()
	var pod corev1.Pod
	require.NoError(t, k8sClient.Get(ctx, types.NamespacedName{Namespace: namespace, Name: name}, &pod))
	pod.Finalizers = nil
	require.NoError(t, k8sClient.Update(ctx, &pod))
}

// publishTerminalFailure writes the terminal status a real kubelet publishes as a
// drained worker's container exits: PodFailed, an empty reason, and a container
// termination record. Note the venue's timestamp shape: envtest pods are unscheduled,
// so their eviction collapses grace to zero and deletionTimestamp equals the request
// time. A real kubelet's mark sits a whole grace period later than the exit a
// SIGTERM-honouring runner records — the offset the detection subtracts back out
// (deletionRequestedAt) and E2E_AGC_ScaleSetRecovery pins on a real cluster.
func publishTerminalFailure(t *testing.T, namespace, name string) {
	t.Helper()
	var pod corev1.Pod
	require.NoError(t, k8sClient.Get(ctx, types.NamespacedName{Namespace: namespace, Name: name}, &pod))
	pod.Status.Phase = corev1.PodFailed
	pod.Status.Reason = ""
	pod.Status.ContainerStatuses = []corev1.ContainerStatus{{
		Name: "runner",
		State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{
			ExitCode:   1,
			FinishedAt: metav1.Now(),
		}},
	}}
	require.NoError(t, k8sClient.Status().Update(ctx, &pod),
		"the drained worker's terminal phase must be writable, or the test cannot pose its question")
}

// TestAGC_Drain_ScaleSetWorkerEviction_DoesNotRecover is the no-terminal-phase
// measurement on the scale-set tier. It is deliberately the twin of
// TestV2_RunnerSet_ScaleSet_EvictedWorkerTriggersRerun: same harness, same real
// provisioning path, same worker pod — and the single difference is that the pod
// vanishes via the eviction subresource without ever publishing a terminal phase. That
// is what turns a rerun into no rerun: with no terminal phase there is no reportable
// failure, so the deletion arm (which requires PodFailed with the mark) never fires.
func TestAGC_Drain_ScaleSetWorkerEviction_DoesNotRecover(t *testing.T) {
	const ns = "v2-rs-ss-drain"
	const label = "linux-drain"
	createNSForAGC(t, ns)

	srv := scalesettest.New()
	t.Cleanup(srv.Close)

	fakeGitHub, rerunCalls := rerunCounter(t)

	require.NoError(t, k8sClient.Create(ctx, newGatewayForSet("gw", ns, "")))
	require.NoError(t, k8sClient.Create(ctx, newRunnerTemplate("tmpl", ns)))
	rs := newScaleSetRunnerSet("ss-drain", ns, "gw", label, 3)
	rs.Spec.EvictionRetryDelay = &metav1.Duration{Duration: time.Second}
	rs.Spec.MaxEvictionRetries = ptr.To(int32(2))
	// A long TTL keeps the reaper from deleting the pod out from under the recovery
	// pass, so an absent rerun is the drain path's doing rather than lost evidence.
	rs.Spec.CompletedPodTTL = &metav1.Duration{Duration: time.Hour}
	require.NoError(t, k8sClient.Create(ctx, rs))
	t.Cleanup(func() {
		bg := context.Background()
		_ = k8sClient.Delete(bg, rs)
		_ = k8sClient.Delete(bg, &v2.ActionsGateway{ObjectMeta: metav1.ObjectMeta{Name: "gw", Namespace: ns}})
		_ = k8sClient.Delete(bg, &v2.RunnerTemplate{ObjectMeta: metav1.ObjectMeta{Name: "tmpl", Namespace: ns}})
	})

	startRunnerSetReconcilerWithScaleSet(t, srv, func(p *provisioner.Provisioner) {
		p.GitHubAPIURL = fakeGitHub.URL
		p.HTTPClient = fakeGitHub.Client()
		p.AbandonedRerunSweepInterval = 100 * time.Millisecond
	})

	var ssID int
	require.Eventually(t, func() bool {
		id, ok := srv.ScaleSetIDByName(label)
		ssID = id
		return ok
	}, 20*time.Second, 100*time.Millisecond, "the listener must register its scale set")
	waitForSetReadyReason(t, ns, "ss-drain", metav1.ConditionTrue, v2.ReasonListenerActive)

	srv.EnqueueJob(ssID)

	var pod corev1.Pod
	require.Eventually(t, func() bool {
		var pods corev1.PodList
		if err := k8sClient.List(ctx, &pods, client.InNamespace(ns),
			client.MatchingLabels{provisioner.LabelRunnerSet: "ss-drain"}); err != nil {
			return false
		}
		for i := range pods.Items {
			if strings.HasPrefix(pods.Items[i].Name, "runner-") {
				pod = pods.Items[i]
				return true
			}
		}
		return false
	}, 20*time.Second, 50*time.Millisecond, "a worker pod must be provisioned for the assigned job")

	// The recoverable identity is present — this pod is exactly the one the eviction
	// twin re-runs. Only the exit path differs.
	require.NotEmpty(t, pod.Annotations[provisioner.AnnotationRunID],
		"the assignment's workflowRunId must have reached the pod, or no rerun could fire either way")

	evictPod(t, &pod)
	requirePodGone(t, ns, pod.Name)

	// An evicted-by-API pod that published no terminal phase is not in the recovery
	// scan's list, and the deletion arm requires PodFailed, so the watch path refuses
	// it too. The eviction API also stamps the same DisruptionTarget condition a
	// preemption does, with its own reason, so this is the boundary a detector keyed on
	// the condition type alone would cross; the drain path is gated on the deletion mark
	// at terminal publish, which this pod never reaches.
	assert.Never(t, func() bool { return rerunCalls.Load() > 0 }, 3*time.Second, 100*time.Millisecond,
		"a scale-set worker deleted without ever publishing a terminal phase must not reach "+
			"disruption recovery: there is no reportable failure to re-run")
}

// TestAGC_Drain_ScaleSetWorkerTerminalWithMark_Recovers is the scale-set half of
// drained-worker recovery: the drained worker's terminal phase publishes while its
// deletion is in flight, the reconciler's worker-pod watch admits the phase change,
// and the recovery scan finds the Failed-with-mark pod inside its teardown window,
// claims it, and re-runs the interrupted run off the identity annotations.
func TestAGC_Drain_ScaleSetWorkerTerminalWithMark_Recovers(t *testing.T) {
	const ns = "v2-rs-ss-drain-mark"
	const label = "linux-drain-mark"
	createNSForAGC(t, ns)

	srv := scalesettest.New()
	t.Cleanup(srv.Close)

	fakeGitHub, rerunCalls := rerunCounter(t)

	require.NoError(t, k8sClient.Create(ctx, newGatewayForSet("gw", ns, "")))
	require.NoError(t, k8sClient.Create(ctx, newRunnerTemplate("tmpl", ns)))
	rs := newScaleSetRunnerSet("ss-drain-mark", ns, "gw", label, 3)
	rs.Spec.EvictionRetryDelay = &metav1.Duration{Duration: time.Second}
	rs.Spec.MaxEvictionRetries = ptr.To(int32(2))
	rs.Spec.CompletedPodTTL = &metav1.Duration{Duration: time.Hour}
	require.NoError(t, k8sClient.Create(ctx, rs))
	t.Cleanup(func() {
		bg := context.Background()
		_ = k8sClient.Delete(bg, rs)
		_ = k8sClient.Delete(bg, &v2.ActionsGateway{ObjectMeta: metav1.ObjectMeta{Name: "gw", Namespace: ns}})
		_ = k8sClient.Delete(bg, &v2.RunnerTemplate{ObjectMeta: metav1.ObjectMeta{Name: "tmpl", Namespace: ns}})
	})

	startRunnerSetReconcilerWithScaleSet(t, srv, func(p *provisioner.Provisioner) {
		p.GitHubAPIURL = fakeGitHub.URL
		p.HTTPClient = fakeGitHub.Client()
		p.AbandonedRerunSweepInterval = 100 * time.Millisecond
	})

	var ssID int
	require.Eventually(t, func() bool {
		id, ok := srv.ScaleSetIDByName(label)
		ssID = id
		return ok
	}, 20*time.Second, 100*time.Millisecond, "the listener must register its scale set")
	waitForSetReadyReason(t, ns, "ss-drain-mark", metav1.ConditionTrue, v2.ReasonListenerActive)

	_, jobID := srv.EnqueueJob(ssID)

	var pod corev1.Pod
	require.Eventually(t, func() bool {
		var pods corev1.PodList
		if err := k8sClient.List(ctx, &pods, client.InNamespace(ns),
			client.MatchingLabels{provisioner.LabelRunnerSet: "ss-drain-mark"}); err != nil {
			return false
		}
		for i := range pods.Items {
			if strings.HasPrefix(pods.Items[i].Name, "runner-") {
				pod = pods.Items[i]
				return true
			}
		}
		return false
	}, 20*time.Second, 50*time.Millisecond, "a worker pod must be provisioned for the assigned job")

	require.NotEmpty(t, pod.Annotations[provisioner.AnnotationRunID],
		"the assignment's workflowRunId must have reached the pod, or no rerun could fire either way")
	startJobOnWorker(t, srv, ssID, jobID, &pod)

	// The kubelet's sequence, reproduced: mark first, terminal phase second (with the
	// container exit the scan orders the mark against).
	holdWithFinalizer(t, ns, pod.Name)
	evictPod(t, &pod)
	publishTerminalFailure(t, ns, pod.Name)

	// The measurement.
	require.Eventually(t, func() bool { return rerunCalls.Load() >= 1 }, 30*time.Second, 100*time.Millisecond,
		"a drained scale-set worker whose terminal phase published with the deletion mark "+
			"must have its run re-run automatically")

	// At-most-once across the reconciles the teardown window produces.
	assert.Never(t, func() bool { return rerunCalls.Load() > 1 }, 5*time.Second, 100*time.Millisecond,
		"one drain must spend exactly one slot of the run's retry budget, however many "+
			"reconciles observe the terminating pod")

	// The claim annotation is what enforces that, including across a restart or a
	// second replica.
	var claimed corev1.Pod
	require.NoError(t, k8sClient.Get(ctx, types.NamespacedName{Namespace: ns, Name: pod.Name}, &claimed))
	assert.Contains(t, claimed.Annotations, provisioner.AnnotationEvictionHandledAt,
		"the drained pod must carry the handled stamp, or a later reconcile would re-run its job again")
}

// TestAGC_Preemption_ScaleSetWorker_IsRecovered is the preemption twin of the drain test
// above, and the two together are the whole scope statement: same harness, same real
// provisioning path, same worker pod, same graceful removal — and, for a worker that had
// started, the ONE difference is the reason on the DisruptionTarget condition. That single substitution is what turns
// no rerun into a rerun, which is exactly the claim (`PreemptionByScheduler` has one
// writer, so it is safe to recover on where a bare deletionTimestamp is not).
//
// What this venue can and cannot settle. envtest runs an apiserver but no scheduler, so
// nothing here can preempt anything; the condition is stamped by hand, with the shape
// E2E_AGC_WorkerPreemption measured a real kube-scheduler writing. What it does settle
// is everything downstream of the marker on a REAL apiserver: the worker-pod watch
// waking the reconciler on a non-phase-changing update, the recovery scan finding a
// terminating pod, the optimistic-lock claim landing on it, and the identity coming off
// its annotations.
func TestAGC_Preemption_ScaleSetWorker_IsRecovered(t *testing.T) {
	fakeGitHub, rerunCalls := rerunCounter(t)
	pod, startJob := provisionPreemptionVictim(t, "v2-rs-ss-preempt", "linux-preempt", "ss-preempt", fakeGitHub)
	startJob()

	// The substitution, on a worker whose container had started: one never started is
	// force-cancelled instead, which the never-started test below pins.
	markStarted(t, &pod)
	markPreempted(t, &pod)

	// The measurement.
	require.Eventually(t, func() bool { return rerunCalls.Load() >= 1 }, 30*time.Second, 100*time.Millisecond,
		"a preempted scale-set worker's run must be re-run automatically; without it, oversubscription "+
			"costs a manual re-run for every displaced job")

	// At-most-once across the many reconciles the pod's remaining lifetime produces.
	assert.Never(t, func() bool { return rerunCalls.Load() > 1 }, 5*time.Second, 100*time.Millisecond,
		"one preemption must spend exactly one slot of the run's retry budget, however many "+
			"reconciles observe the victim")

	// The claim annotation is what enforces that, including across a restart or a second
	// replica, so it must actually be on the pod rather than implied by the count.
	var claimed corev1.Pod
	require.NoError(t, k8sClient.Get(ctx, types.NamespacedName{Namespace: pod.Namespace, Name: pod.Name}, &claimed))
	assert.Contains(t, claimed.Annotations, provisioner.AnnotationEvictionHandledAt,
		"the preempted pod must carry the handled stamp, or a later reconcile would re-run its job again")
}

// TestAGC_Preemption_ScaleSetWorkerNeverStarted_IsCancelledNotReRun: a victim preempted
// before its container started takes the abandoned arm, so its run is force-cancelled and
// no rerun-failed-jobs is posted for the preemption.
func TestAGC_Preemption_ScaleSetWorkerNeverStarted_IsCancelledNotReRun(t *testing.T) {
	fakeGitHub, rerunCalls, cancelCalls := gitHubCalls(t)
	pod, _ := provisionPreemptionVictim(t, "v2-rs-ss-preempt-pending", "linux-preempt-pending", "ss-preempt-pending", fakeGitHub)

	markPreempted(t, &pod)

	require.Eventually(t, func() bool { return cancelCalls.Load() >= 1 }, 30*time.Second, 100*time.Millisecond,
		"a scale-set worker preempted before it started must have its run force-cancelled")
	assert.Never(t, func() bool { return rerunCalls.Load() > 0 }, 3*time.Second, 100*time.Millisecond,
		"a never-started victim's run must not be re-run before it is concluded")
}

// markStarted publishes a running runner container, as a kubelet does once the worker
// starts; envtest has no kubelet to do it.
func markStarted(t *testing.T, pod *corev1.Pod) {
	t.Helper()
	var fresh corev1.Pod
	require.NoError(t, k8sClient.Get(ctx, types.NamespacedName{Namespace: pod.Namespace, Name: pod.Name}, &fresh))
	fresh.Status.Phase = corev1.PodRunning
	fresh.Status.ContainerStatuses = []corev1.ContainerStatus{{
		Name:        "runner",
		ContainerID: "containerd://runner",
		State:       corev1.ContainerState{Running: &corev1.ContainerStateRunning{StartedAt: metav1.Now()}},
	}}
	require.NoError(t, k8sClient.Status().Update(ctx, &fresh), "the worker's started container must be writable")
	*pod = fresh
}

// provisionPreemptionVictim provisions one scale-set worker in ns through the real
// provisioning path, its re-run and force-cancel calls aimed at fakeGitHub, and returns
// it with a func that starts its job on it.
func provisionPreemptionVictim(t *testing.T, ns, label, name string, fakeGitHub *httptest.Server) (corev1.Pod, func()) {
	t.Helper()
	createNSForAGC(t, ns)

	srv := scalesettest.New()
	t.Cleanup(srv.Close)

	require.NoError(t, k8sClient.Create(ctx, newGatewayForSet("gw", ns, "")))
	require.NoError(t, k8sClient.Create(ctx, newRunnerTemplate("tmpl", ns)))
	rs := newScaleSetRunnerSet(name, ns, "gw", label, 3)
	rs.Spec.EvictionRetryDelay = &metav1.Duration{Duration: time.Second}
	rs.Spec.MaxEvictionRetries = ptr.To(int32(2))
	rs.Spec.CompletedPodTTL = &metav1.Duration{Duration: time.Hour}
	require.NoError(t, k8sClient.Create(ctx, rs))
	t.Cleanup(func() {
		bg := context.Background()
		_ = k8sClient.Delete(bg, rs)
		_ = k8sClient.Delete(bg, &v2.ActionsGateway{ObjectMeta: metav1.ObjectMeta{Name: "gw", Namespace: ns}})
		_ = k8sClient.Delete(bg, &v2.RunnerTemplate{ObjectMeta: metav1.ObjectMeta{Name: "tmpl", Namespace: ns}})
	})

	startRunnerSetReconcilerWithScaleSet(t, srv, func(p *provisioner.Provisioner) {
		p.GitHubAPIURL = fakeGitHub.URL
		p.HTTPClient = fakeGitHub.Client()
		p.AbandonedRerunSweepInterval = 100 * time.Millisecond
	})

	var ssID int
	require.Eventually(t, func() bool {
		id, ok := srv.ScaleSetIDByName(label)
		ssID = id
		return ok
	}, 20*time.Second, 100*time.Millisecond, "the listener must register its scale set")
	waitForSetReadyReason(t, ns, name, metav1.ConditionTrue, v2.ReasonListenerActive)

	_, jobID := srv.EnqueueJob(ssID)

	var pod corev1.Pod
	require.Eventually(t, func() bool {
		var pods corev1.PodList
		if err := k8sClient.List(ctx, &pods, client.InNamespace(ns),
			client.MatchingLabels{provisioner.LabelRunnerSet: name}); err != nil {
			return false
		}
		for i := range pods.Items {
			if strings.HasPrefix(pods.Items[i].Name, "runner-") {
				pod = pods.Items[i]
				return true
			}
		}
		return false
	}, 20*time.Second, 50*time.Millisecond, "a worker pod must be provisioned for the assigned job")

	require.NotEmpty(t, pod.Annotations[provisioner.AnnotationRunID],
		"the assignment's workflowRunId must have reached the pod, or no rerun could fire either way")
	return pod, func() { startJobOnWorker(t, srv, ssID, jobID, &pod) }
}

// markPreempted stamps the DisruptionTarget condition kube-scheduler writes on a
// preemption victim. envtest has no scheduler, so this is the hand-written stand-in for
// the one thing this venue cannot produce; E2E_AGC_WorkerPreemption pins that a real
// scheduler writes exactly this.
//
// The pod is deliberately NOT deleted afterwards. A real victim stays readable for its
// whole termination grace period, and that window is precisely what the recovery scan
// runs in — deleting here would test a race the scheduler does not actually impose.
func markPreempted(t *testing.T, pod *corev1.Pod) {
	t.Helper()
	var fresh corev1.Pod
	require.NoError(t, k8sClient.Get(ctx, types.NamespacedName{Namespace: pod.Namespace, Name: pod.Name}, &fresh))
	fresh.Status.Conditions = append(fresh.Status.Conditions, corev1.PodCondition{
		Type:               corev1.DisruptionTarget,
		Status:             corev1.ConditionTrue,
		Reason:             corev1.PodReasonPreemptionByScheduler,
		Message:            "Pod was preempted by a higher-priority pod",
		LastTransitionTime: metav1.Now(),
	})
	require.NoError(t, k8sClient.Status().Update(ctx, &fresh),
		"the preemption marker must be writable, or the test cannot pose its question")
}

// TestAGC_Drain_ScaleSetWorkerRecovers_WhileTheReconcileQueueIsHeld: the recovery scan
// reads the informer cache at the top of a reconcile, so a drained pod's few-second
// window is reachable by the scan only if a reconcile begins inside it. Here a second
// RunnerSet whose listener bootstrap never returns parks the controller's single
// reconcile worker (MaxConcurrentReconciles defaults to 1, and the bootstrap's GitHub
// I/O runs inside Reconcile) for the whole drain. The drained worker must be claimed
// and its run re-run off the worker-pod watch event; the reconcile count is the
// control, and it must not move.
func TestAGC_Drain_ScaleSetWorkerRecovers_WhileTheReconcileQueueIsHeld(t *testing.T) {
	const ns = "v2-rs-ss-drain-held"
	const label = "linux-drain-held"
	const holdingSet = "ss-hold"
	createNSForAGC(t, ns)

	srv := scalesettest.New()
	t.Cleanup(srv.Close)

	fakeGitHub, rerunCalls := rerunCounter(t)

	// The bootstrap that never returns. Every request the holding set's protocol client
	// makes blocks here until released, so its Reconcile parks the worker on the first
	// GitHub call of ensureScaleSet. entered says the park has happened; release is
	// closed before the manager stops so the parked reconcile can return.
	entered := make(chan struct{})
	release := make(chan struct{})
	var enteredOnce, releaseOnce sync.Once
	releaseHold := func() { releaseOnce.Do(func() { close(release) }) }
	holder := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		enteredOnce.Do(func() { close(entered) })
		select {
		case <-release:
		case <-r.Context().Done():
		}
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	t.Cleanup(func() {
		releaseHold()
		holder.Close()
	})

	require.NoError(t, k8sClient.Create(ctx, newGatewayForSet("gw", ns, "")))
	require.NoError(t, k8sClient.Create(ctx, newRunnerTemplate("tmpl", ns)))
	rs := newScaleSetRunnerSet("ss-drain-held", ns, "gw", label, 3)
	rs.Spec.EvictionRetryDelay = &metav1.Duration{Duration: time.Second}
	rs.Spec.MaxEvictionRetries = ptr.To(int32(2))
	rs.Spec.CompletedPodTTL = &metav1.Duration{Duration: time.Hour}
	require.NoError(t, k8sClient.Create(ctx, rs))
	t.Cleanup(func() {
		bg := context.Background()
		_ = k8sClient.Delete(bg, rs)
		_ = k8sClient.Delete(bg, &v2.ActionsGateway{ObjectMeta: metav1.ObjectMeta{Name: "gw", Namespace: ns}})
		_ = k8sClient.Delete(bg, &v2.RunnerTemplate{ObjectMeta: metav1.ObjectMeta{Name: "tmpl", Namespace: ns}})
	})

	shared := scaleSetClientsFor(srv)
	r, _ := startRunnerSetReconcilerWithScaleSetClients(t, func(set *v2.RunnerSet, gw *v2.ActionsGateway) (*scaleset.Client, error) {
		if set.Name != holdingSet {
			return shared(set, gw)
		}
		return scaleset.New(scaleset.Config{
			TokenProvider: stubProvider{},
			ConfigURL:     "https://github.com/acme",
			APIBase:       holder.URL,
			HTTPClient:    holder.Client(),
			PollClient:    holder.Client(),
		})
	}, func(r *controller.RunnerSetReconciler) {
		p := r.Provisioner
		p.GitHubAPIURL = fakeGitHub.URL
		p.HTTPClient = fakeGitHub.Client()
		p.AbandonedRerunSweepInterval = 100 * time.Millisecond
	})

	var ssID int
	require.Eventually(t, func() bool {
		id, ok := srv.ScaleSetIDByName(label)
		ssID = id
		return ok
	}, 20*time.Second, 100*time.Millisecond, "the listener must register its scale set")
	waitForSetReadyReason(t, ns, "ss-drain-held", metav1.ConditionTrue, v2.ReasonListenerActive)

	_, jobID := srv.EnqueueJob(ssID)

	var pod corev1.Pod
	require.Eventually(t, func() bool {
		var pods corev1.PodList
		if err := k8sClient.List(ctx, &pods, client.InNamespace(ns),
			client.MatchingLabels{provisioner.LabelRunnerSet: "ss-drain-held"}); err != nil {
			return false
		}
		for i := range pods.Items {
			if strings.HasPrefix(pods.Items[i].Name, "runner-") {
				pod = pods.Items[i]
				return true
			}
		}
		return false
	}, 20*time.Second, 50*time.Millisecond, "a worker pod must be provisioned for the assigned job")
	require.NotEmpty(t, pod.Annotations[provisioner.AnnotationRunID],
		"the assignment's workflowRunId must have reached the pod, or no rerun could fire either way")
	startJobOnWorker(t, srv, ssID, jobID, &pod)

	// Park the worker: the holding set resolves the same referents and then blocks in
	// its listener bootstrap.
	hold := newScaleSetRunnerSet(holdingSet, ns, "gw", "linux-hold", 1)
	require.NoError(t, k8sClient.Create(ctx, hold))
	t.Cleanup(func() { _ = k8sClient.Delete(context.Background(), hold) })
	select {
	case <-entered:
	case <-time.After(20 * time.Second):
		t.Fatal("the holding set's bootstrap never reached its stub, so nothing is parking the reconcile worker")
	}
	reconciles := r.ReconcileCountForTest()

	// The kubelet's sequence, reproduced: mark first, terminal phase second — with the
	// only reconcile worker parked.
	holdWithFinalizer(t, ns, pod.Name)
	evictPod(t, &pod)
	publishTerminalFailure(t, ns, pod.Name)

	// The measurement: the claim lands off the phase-change event.
	require.Eventually(t, func() bool {
		var got corev1.Pod
		if err := k8sClient.Get(ctx, types.NamespacedName{Namespace: ns, Name: pod.Name}, &got); err != nil {
			return false
		}
		_, claimed := got.Annotations[provisioner.AnnotationEvictionHandledAt]
		return claimed
	}, 10*time.Second, 50*time.Millisecond,
		"a drained scale-set worker must be claimed off the worker-pod watch while the reconcile queue is held")

	// The control: no reconcile began between the drain and the claim, so the scan
	// cannot have made it. Read after the claim, because the count only proves the park
	// held for the span it brackets.
	require.Equal(t, reconciles, r.ReconcileCountForTest(),
		"a reconcile ran while the worker was meant to be parked, so this test did not pose its question")

	require.Eventually(t, func() bool { return rerunCalls.Load() >= 1 }, 30*time.Second, 100*time.Millisecond,
		"the claimed drain must be re-run automatically")

	// Let the parked reconcile return, and every reconcile the drain enqueued behind it
	// run its scan over the claimed pod: at-most-once holds across both paths.
	releaseHold()
	assert.Never(t, func() bool { return rerunCalls.Load() > 1 }, 5*time.Second, 100*time.Millisecond,
		"one drain must spend exactly one slot of the run's retry budget, whichever path observed it")
}
