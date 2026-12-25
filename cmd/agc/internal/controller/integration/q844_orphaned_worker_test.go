//go:build integration

package integration_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/actions-gateway/github-actions-gateway/agc/internal/provisioner"
	"github.com/actions-gateway/github-actions-gateway/agc/internal/scalesetlistener"
	"github.com/actions-gateway/github-actions-gateway/api/v2"
	"github.com/actions-gateway/github-actions-gateway/scaleset/scalesettest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// A scale-set worker that was already gone when the AGC came back. The restart is the
// scenario: one manager generation writes the in-flight record to the per-RunnerSet
// guard ConfigMap, it is stopped, the pod goes while nothing is watching, and a
// second generation has only the ConfigMap to go on. Criteria:
// docs/design/07-test-plan.md §7.2, "Restart-safe disruption recovery". Design:
// docs/design/04-operational-flows.md §4.3, "Why preemption deletes rather than
// evicts". Operator-facing: docs/operations/troubleshooting.md.

// orphanFixture is one scale-set RunnerSet wired to a fake broker and a counting
// stand-in for rerun-failed-jobs, which survive a manager generation being stopped and
// another started — the two halves an AGC restart keeps.
type orphanFixture struct {
	ns, setName, label string
	srv                *scalesettest.Server
	gitHub             *httptest.Server
	reruns             *atomic.Int64
	ssID               int
}

// newOrphanFixture creates the namespace, gateway, template and RunnerSet, and the
// broker and GitHub fakes. It starts no manager: each test decides how many generations
// to run and what happens between them.
func newOrphanFixture(t *testing.T, ns, setName, label string) *orphanFixture {
	t.Helper()
	createNSForAGC(t, ns)

	srv := scalesettest.New()
	t.Cleanup(srv.Close)
	gitHub, reruns := rerunCounter(t)

	require.NoError(t, k8sClient.Create(ctx, newGatewayForSet("gw", ns, "")))
	require.NoError(t, k8sClient.Create(ctx, newRunnerTemplate("tmpl", ns)))
	rs := newScaleSetRunnerSet(setName, ns, "gw", label, 3)
	// One second is the CRD's floor; the recovery waits it out before calling GitHub.
	rs.Spec.EvictionRetryDelay = &metav1.Duration{Duration: time.Second}
	rs.Spec.MaxEvictionRetries = ptr.To(int32(2))
	// An hour, so nothing here is reaped: the discriminator is whether the worker pod is
	// there, and the reaper is the one thing in the AGC that would remove one.
	rs.Spec.CompletedPodTTL = &metav1.Duration{Duration: time.Hour}
	require.NoError(t, k8sClient.Create(ctx, rs))
	t.Cleanup(func() {
		bg := context.Background()
		_ = k8sClient.Delete(bg, rs)
		_ = k8sClient.Delete(bg, &v2.ActionsGateway{ObjectMeta: metav1.ObjectMeta{Name: "gw", Namespace: ns}})
		_ = k8sClient.Delete(bg, &v2.RunnerTemplate{ObjectMeta: metav1.ObjectMeta{Name: "tmpl", Namespace: ns}})
	})

	return &orphanFixture{ns: ns, setName: setName, label: label, srv: srv, gitHub: gitHub, reruns: reruns}
}

// startAGC brings up one manager generation against the fixture's fakes and returns its
// stop function. Each generation gets a fresh Provisioner, which is what makes the
// once-per-process orphan scan run again — the restart the mechanism is built for.
func (f *orphanFixture) startAGC(t *testing.T) func() {
	t.Helper()
	stop := startRunnerSetReconcilerWithScaleSet(t, f.srv, func(p *provisioner.Provisioner) {
		p.GitHubAPIURL = f.gitHub.URL
		p.HTTPClient = f.gitHub.Client()
		p.AbandonedRerunSweepInterval = 100 * time.Millisecond
	})
	require.Eventually(t, func() bool {
		id, ok := f.srv.ScaleSetIDByName(f.label)
		f.ssID = id
		return ok
	}, 20*time.Second, 100*time.Millisecond, "the listener must register its scale set")
	waitForSetReadyReason(t, f.ns, f.setName, metav1.ConditionTrue, v2.ReasonListenerActive)
	return stop
}

// storedInFlight reads the in-flight records out of the RunnerSet's guard ConfigMap, the
// way a restarted AGC does. It addresses the ConfigMap by name rather than by the
// RunnerSet label: the set's recovery-claim ledger carries the same label, so a
// label list returns two objects in an order nothing pins.
func (f *orphanFixture) storedInFlight(t *testing.T) []scalesetlistener.InFlightJob {
	t.Helper()
	var cm corev1.ConfigMap
	err := k8sClient.Get(ctx, types.NamespacedName{Namespace: f.ns, Name: "scaleset-guards-" + f.setName}, &cm)
	if apierrors.IsNotFound(err) {
		return nil
	}
	require.NoError(t, err)
	var state scalesetlistener.GuardState
	require.NoError(t, json.Unmarshal([]byte(cm.Data["guards.json"]), &state))
	return state.InFlight
}

// recoveryClaimed reports whether podName's recovery is recorded in the RunnerSet's
// recovery-claim ledger — the durable at-most-once record that outlives both the pod
// and the AGC process.
func (f *orphanFixture) recoveryClaimed(t *testing.T, podName string) bool {
	t.Helper()
	var cm corev1.ConfigMap
	err := k8sClient.Get(ctx, types.NamespacedName{
		Namespace: f.ns, Name: "scaleset-recovery-claims-" + f.setName,
	}, &cm)
	if apierrors.IsNotFound(err) {
		return false
	}
	require.NoError(t, err)
	var ledger struct {
		Claims map[string]json.RawMessage `json:"claims"`
	}
	require.NoError(t, json.Unmarshal([]byte(cm.Data["recovery-claims.json"]), &ledger))
	_, held := ledger.Claims[podName]
	return held
}

// ageRecoveryClaims moves every recovery claim back by age, past the time an AGC leaves a
// claim to the process that made it.
func (f *orphanFixture) ageRecoveryClaims(t *testing.T, age time.Duration) {
	t.Helper()
	var cm corev1.ConfigMap
	require.NoError(t, k8sClient.Get(ctx, types.NamespacedName{Namespace: f.ns, Name: "scaleset-recovery-claims-" + f.setName}, &cm))
	var ledger struct {
		Claims map[string]map[string]any `json:"claims"`
	}
	require.NoError(t, json.Unmarshal([]byte(cm.Data["recovery-claims.json"]), &ledger))
	for _, c := range ledger.Claims {
		c["claimedAt"] = time.Now().Add(-age).UTC().Format(time.RFC3339Nano)
	}
	b, err := json.Marshal(ledger)
	require.NoError(t, err)
	cm.Data["recovery-claims.json"] = string(b)
	require.NoError(t, k8sClient.Update(ctx, &cm))
}

// worker blocks until the set has a worker pod and returns it.
func (f *orphanFixture) worker(t *testing.T) corev1.Pod {
	t.Helper()
	var pod corev1.Pod
	require.Eventually(t, func() bool {
		var pods corev1.PodList
		if err := k8sClient.List(ctx, &pods, client.InNamespace(f.ns),
			client.MatchingLabels{provisioner.LabelRunnerSet: f.setName}); err != nil {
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
	return pod
}

// TestAGC_ScaleSet_WorkerLostWhileTheAGCWasDownIsRecovered is the property the
// orphaned-worker scan exists for, played out in order: a worker is running and
// recorded, the AGC goes away, the worker is destroyed and its job concludes failed at
// GitHub — which is what the SIGTERM relay does on a preemption — and the AGC comes
// back to a pod that is gone and a conclusion that says nothing about why.
//
// Without the persisted in-flight record the second generation would have nothing to
// read and the run would need a manual re-run.
func TestAGC_ScaleSet_WorkerLostWhileTheAGCWasDownIsRecovered(t *testing.T) {
	f := newOrphanFixture(t, "v2-rs-ss-vanished", "ss-vanished", "linux-vanished")

	stopFirst := f.startAGC(t)
	job := f.srv.Enqueue(f.ssID)
	pod := f.worker(t)
	require.Eventually(t, func() bool { return len(f.storedInFlight(t)) == 1 }, 20*time.Second,
		100*time.Millisecond, "the run behind the live worker must reach the guard ConfigMap")
	stopFirst()

	// The disruption, with nothing watching. The relay's conclusion is what stops the
	// assignment replaying, so the record is the only trace left that this run ever had
	// a worker.
	before := f.reruns.Load()
	require.NoError(t, k8sClient.Delete(ctx, &pod))
	requirePodGone(t, f.ns, pod.Name)
	require.True(t, f.srv.CompleteAssignedJob(f.ssID, job.JobID, "failed"),
		"the relay concludes the preempted job failed at GitHub")

	f.startAGC(t)

	assert.Eventually(t, func() bool { return f.reruns.Load() > before }, 30*time.Second,
		200*time.Millisecond,
		"a restarted AGC must re-run the run whose worker went away while it was down")
}

// TestAGC_ScaleSet_RecoveredDrainIsNotReRunAfterARestart: the at-most-once record has
// to outlive the pod and the process. A drain recovered while the AGC is up leaves an
// in-flight entry that only the job's conclusion retires, and here it never arrives,
// so to the restarted AGC's orphan scan the entry looks like a worker lost unobserved.
// The recovery-claim ledger is what stops a second re-run. The narrower race the
// ledger was built for, a claim landing after the kubelet removed the object, is
// pinned in the provisioner's tests, because envtest cannot schedule that window.
func TestAGC_ScaleSet_RecoveredDrainIsNotReRunAfterARestart(t *testing.T) {
	f := newOrphanFixture(t, "v2-rs-ss-claimed", "ss-claimed", "linux-claimed")

	stopFirst := f.startAGC(t)
	job := f.srv.Enqueue(f.ssID)
	pod := f.worker(t)
	require.Eventually(t, func() bool { return len(f.storedInFlight(t)) == 1 }, 20*time.Second,
		100*time.Millisecond, "the run behind the live worker must reach the guard ConfigMap")
	startJobOnWorker(t, f.srv, f.ssID, job.JobID, &pod)

	// The drain, with the AGC watching: the kubelet's sequence, mark then terminal phase.
	holdWithFinalizer(t, f.ns, pod.Name)
	evictPod(t, &pod)
	publishTerminalFailure(t, f.ns, pod.Name)

	require.Eventually(t, func() bool { return f.reruns.Load() == 1 }, 30*time.Second,
		100*time.Millisecond, "the drained worker's run must be re-run once")
	require.True(t, f.recoveryClaimed(t, pod.Name),
		"the recovery must be recorded durably, or nothing later can tell it happened")

	// The pod goes, taking its eviction-handled stamp with it — which is exactly why
	// that stamp could not be the record.
	releaseFinalizer(t, f.ns, pod.Name)
	requirePodGone(t, f.ns, pod.Name)
	require.Len(t, f.storedInFlight(t), 1,
		"the in-flight record must still be there, or the restart below poses no question")

	stopFirst()
	f.startAGC(t)

	assert.Never(t, func() bool { return f.reruns.Load() > 1 }, 15*time.Second, 200*time.Millisecond,
		"a disruption already recovered must not be re-run again by the restarted AGC's orphan scan")
}

// TestAGC_ScaleSet_InterruptedRecoveryIsFinishedAfterARestart: an AGC claims a drained
// worker and stops while GitHub is not answering, before its re-run is parked. The pod is
// gone and the claim is held, so only the claim can tell the next AGC what to finish.
func TestAGC_ScaleSet_InterruptedRecoveryIsFinishedAfterARestart(t *testing.T) {
	f := newOrphanFixture(t, "v2-rs-ss-interrupted", "ss-interrupted", "linux-interrupted")

	var reads atomic.Int64
	outage := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		reads.Add(1)
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	t.Cleanup(outage.Close)
	gitHub := f.gitHub
	f.gitHub = outage
	stopFirst := f.startAGC(t)
	job := f.srv.Enqueue(f.ssID)
	pod := f.worker(t)
	startJobOnWorker(t, f.srv, f.ssID, job.JobID, &pod)

	holdWithFinalizer(t, f.ns, pod.Name)
	evictPod(t, &pod)
	publishTerminalFailure(t, f.ns, pod.Name)
	require.Eventually(t, func() bool { return f.recoveryClaimed(t, pod.Name) && reads.Load() > 0 }, 30*time.Second,
		100*time.Millisecond, "the first AGC must claim the drained worker and get no answer from GitHub")
	stopFirst()
	releaseFinalizer(t, f.ns, pod.Name)
	requirePodGone(t, f.ns, pod.Name)
	f.ageRecoveryClaims(t, 2*time.Minute)

	f.gitHub = gitHub
	f.startAGC(t)

	require.Eventually(t, func() bool { return f.reruns.Load() == 1 }, 30*time.Second, 100*time.Millisecond,
		"the restarted AGC must finish the recovery the first one claimed")
	assert.Never(t, func() bool { return f.reruns.Load() > 1 }, 3*time.Second, 200*time.Millisecond)
}

// TestAGC_ScaleSet_LiveWorkerSurvivesARestart is the control, and the one that makes the
// test above mean something. Same record, same restart, same scan — the worker pod is
// simply still there, which is what a job that is still running and a job that genuinely
// failed both look like. Re-running either would be the retry loop the design refuses.
func TestAGC_ScaleSet_LiveWorkerSurvivesARestart(t *testing.T) {
	f := newOrphanFixture(t, "v2-rs-ss-live", "ss-live", "linux-live")

	stopFirst := f.startAGC(t)
	f.srv.Enqueue(f.ssID)
	f.worker(t)
	require.Eventually(t, func() bool { return len(f.storedInFlight(t)) == 1 }, 20*time.Second,
		100*time.Millisecond, "the run behind the live worker must reach the guard ConfigMap")
	stopFirst()

	before := f.reruns.Load()
	f.startAGC(t)

	assert.Never(t, func() bool { return f.reruns.Load() > before }, 10*time.Second,
		200*time.Millisecond, "a job whose worker is still running is owed no re-run")
	assert.Len(t, f.storedInFlight(t), 1,
		"and its record stays, so a later disruption is still recoverable")
}
