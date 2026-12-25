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
	"github.com/actions-gateway/github-actions-gateway/api/v2"
	"github.com/actions-gateway/github-actions-gateway/scaleset/scalesettest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// TestV2_RunnerSet_ScaleSet_RolloutOverlapActsOnce runs two AGCs on one RunnerSet, the
// state every rolling update of the AGC Deployment passes through. Only the one holding
// the scale set's session acquires, a disruption both observe is re-run once, and the
// successor takes over when the predecessor drains. The AGC Deployment's default
// RollingUpdate strategy depends on it: docs/design/02-architecture.md § 2.2, "Single
// replica, job-level HA".
func TestV2_RunnerSet_ScaleSet_RolloutOverlapActsOnce(t *testing.T) {
	const ns = "v2-rs-ss-overlap"
	const label = "linux-ss-overlap"
	const setName = "ss-overlap"
	createNSForAGC(t, ns)

	srv := scalesettest.New()
	t.Cleanup(srv.Close)
	// The run's attempt never advances, so only the recovery claim stops a second re-run.
	var reruns, cancels atomic.Int64
	gitHub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.Contains(r.URL.Path, "rerun-failed-jobs"):
			reruns.Add(1)
		case strings.HasSuffix(r.URL.Path, "/force-cancel"):
			cancels.Add(1)
		case r.Method == http.MethodGet:
			_ = json.NewEncoder(w).Encode(runAttemptBody(0))
			return
		}
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte("{}"))
	}))
	t.Cleanup(gitHub.Close)
	tweak := func(p *provisioner.Provisioner) {
		p.GitHubAPIURL = gitHub.URL
		p.HTTPClient = gitHub.Client()
		p.AbandonedRerunSweepInterval = 100 * time.Millisecond
	}

	require.NoError(t, k8sClient.Create(ctx, newGatewayForSet("gw", ns, "")))
	require.NoError(t, k8sClient.Create(ctx, newRunnerTemplate("tmpl", ns)))
	rs := newScaleSetRunnerSet(setName, ns, "gw", label, 5)
	rs.Spec.EvictionRetryDelay = &metav1.Duration{Duration: time.Second}
	rs.Spec.MaxEvictionRetries = ptr.To(int32(3))
	// No reap may come due, so a missing pod is a second actor's doing.
	rs.Spec.CompletedPodTTL = &metav1.Duration{Duration: time.Hour}
	rs.Spec.PendingPodDeadline = &metav1.Duration{Duration: time.Hour}
	require.NoError(t, k8sClient.Create(ctx, rs))
	t.Cleanup(func() {
		bg := context.Background()
		_ = k8sClient.Delete(bg, rs)
		_ = k8sClient.Delete(bg, &v2.ActionsGateway{ObjectMeta: metav1.ObjectMeta{Name: "gw", Namespace: ns}})
		_ = k8sClient.Delete(bg, &v2.RunnerTemplate{ObjectMeta: metav1.ObjectMeta{Name: "tmpl", Namespace: ns}})
	})

	workers := func() []corev1.Pod {
		var pods corev1.PodList
		if err := k8sClient.List(ctx, &pods, client.InNamespace(ns),
			client.MatchingLabels{provisioner.LabelRunnerSet: setName}); err != nil {
			return nil
		}
		return pods.Items
	}
	sessionCreates := func() int {
		n := 0
		for _, c := range sessionCalls(srv) {
			if strings.HasPrefix(c, "create-session ") {
				n++
			}
		}
		return n
	}

	stopFirst := startRunnerSetReconcilerWithScaleSet(t, srv, tweak)
	var ssID int
	require.Eventually(t, func() bool {
		id, ok := srv.ScaleSetIDByName(label)
		ssID = id
		return ok
	}, 20*time.Second, 100*time.Millisecond, "the listener must register its scale set")
	waitForSetReadyReason(t, ns, setName, metav1.ConditionTrue, v2.ReasonListenerActive)
	readySince := readySetCondition(t, ns, setName).LastTransitionTime

	_, runningJob := srv.EnqueueJob(ssID)
	running := waitForSoleWorkerPod(t, ns, setName)
	driveToRunning(t, running)
	startJobOnWorker(t, srv, ssID, runningJob, running)

	// The surge pod's orphan scan runs before its first session create, so two refused
	// creates place it past start-up and waiting.
	require.Equal(t, 1, sessionCreates())
	startRunnerSetReconcilerWithScaleSet(t, srv, tweak)
	require.Eventually(t, func() bool { return sessionCreates() >= 3 }, 30*time.Second, 50*time.Millisecond,
		"the second AGC must keep asking for the session the first one holds")

	srv.EnqueueJob(ssID)
	require.Eventually(t, func() bool { return len(workers()) == 2 }, 20*time.Second, 50*time.Millisecond,
		"a job assigned during the overlap must get a worker")

	// Both AGCs watch this pod and both hold the evidence to re-run its job.
	require.NoError(t, k8sClient.Get(ctx, client.ObjectKeyFromObject(running), running))
	running.Status.Phase = corev1.PodFailed
	running.Status.Reason = "Evicted"
	running.Status.ContainerStatuses = []corev1.ContainerStatus{{
		Name:        "runner",
		ContainerID: "containerd://runner",
		State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{
			ExitCode: 137, StartedAt: metav1.Now(), FinishedAt: metav1.Now(),
		}},
	}}
	require.NoError(t, k8sClient.Status().Update(ctx, running))
	require.Eventually(t, func() bool { return reruns.Load() >= 1 }, 30*time.Second, 50*time.Millisecond,
		"an eviction during the overlap must still be recovered")
	assert.Never(t, func() bool { return reruns.Load() > 1 || cancels.Load() > 0 || len(workers()) != 2 },
		5*time.Second, 100*time.Millisecond, "two AGCs must act on each job once")

	stopFirst()
	require.Eventually(t, func() bool { return srv.HasActiveSession(ssID) }, 30*time.Second, 50*time.Millisecond,
		"the second AGC must open the session once the first releases it")
	srv.EnqueueJob(ssID)
	require.Eventually(t, func() bool { return len(workers()) == 3 }, 20*time.Second, 50*time.Millisecond,
		"the second AGC must acquire after the hand-over")
	assert.Never(t, func() bool { return reruns.Load() > 1 || cancels.Load() > 0 || len(workers()) != 3 },
		3*time.Second, 100*time.Millisecond, "the hand-over must not repeat the first AGC's work")
	assert.Equal(t, readySince, readySetCondition(t, ns, setName).LastTransitionTime,
		"Ready must not flap while the second AGC waits for the session")
}
