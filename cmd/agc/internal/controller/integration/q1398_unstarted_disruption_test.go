//go:build integration

package integration_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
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

// TestV2_RunnerSet_ScaleSet_DisruptionBeforeItsStartReRunsTheStartedRun: a worker created for
// job A is drained before its runner's JobStarted is handled, and is gone by the time the
// start arrives naming job B of another run. Only B's run is re-run, matched through the real
// listener's Started hook by the runner's name alone.
func TestV2_RunnerSet_ScaleSet_DisruptionBeforeItsStartReRunsTheStartedRun(t *testing.T) {
	const ns, set, label = "v2-rs-ss-q1398", "ss-q1398", "linux-q1398"
	createNSForAGC(t, ns)
	srv := scalesettest.New()
	t.Cleanup(srv.Close)

	var mu sync.Mutex
	var reruns []string
	fakeGitHub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/rerun-failed-jobs") {
			mu.Lock()
			reruns = append(reruns, r.URL.Path)
			mu.Unlock()
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]string{})
			return
		}
		mu.Lock()
		n := int64(len(reruns))
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
		_ = json.NewEncoder(w).Encode(runAttemptBody(n))
	}))
	t.Cleanup(fakeGitHub.Close)
	rerunPaths := func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), reruns...)
	}

	require.NoError(t, k8sClient.Create(ctx, newGatewayForSet("gw", ns, "")))
	require.NoError(t, k8sClient.Create(ctx, newRunnerTemplate("tmpl", ns)))
	rs := newScaleSetRunnerSet(set, ns, "gw", label, 3)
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
	waitForSetReadyReason(t, ns, set, metav1.ConditionTrue, v2.ReasonListenerActive)

	jobA := srv.Enqueue(ssID)
	jobB := srv.Enqueue(ssID)
	require.NotEqual(t, jobA.WorkflowRunID, jobB.WorkflowRunID, "the two jobs must belong to different runs")
	var victim corev1.Pod
	require.Eventually(t, func() bool {
		var pods corev1.PodList
		if err := k8sClient.List(ctx, &pods, client.InNamespace(ns), client.MatchingLabels{provisioner.LabelRunnerSet: set}); err != nil {
			return false
		}
		for i := range pods.Items {
			if pods.Items[i].Annotations[provisioner.AnnotationRunID] == strconv.FormatInt(jobA.WorkflowRunID, 10) {
				victim = pods.Items[i]
				return true
			}
		}
		return false
	}, 20*time.Second, 50*time.Millisecond, "a worker must be provisioned for job A")
	runner := victim.Annotations[provisioner.AnnotationRunnerName]
	require.NotEmpty(t, runner)

	holdWithFinalizer(t, ns, victim.Name)
	evictPod(t, &victim)
	publishTerminalFailure(t, ns, victim.Name)
	require.Eventually(t, func() bool {
		var got corev1.Pod
		if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(&victim), &got); err != nil {
			return false
		}
		_, claimed := got.Annotations[provisioner.AnnotationEvictionHandledAt]
		return claimed
	}, 20*time.Second, 50*time.Millisecond, "the drained worker must be claimed")
	assert.Never(t, func() bool { return len(rerunPaths()) > 0 }, 2*time.Second, 100*time.Millisecond,
		"nothing is re-run before the start says which run the runner held")

	releaseFinalizer(t, ns, victim.Name)
	requirePodGone(t, ns, victim.Name)
	require.True(t, srv.StartAssignedJob(ssID, jobB.JobID, runner))

	wantB := "/repos/" + jobB.OwnerName + "/" + jobB.RepositoryName + "/actions/runs/" +
		strconv.FormatInt(jobB.WorkflowRunID, 10) + "/rerun-failed-jobs"
	require.Eventually(t, func() bool { return len(rerunPaths()) >= 1 }, 30*time.Second, 100*time.Millisecond,
		"the start must recover the drained worker on the run it names")
	assert.Never(t, func() bool { return len(rerunPaths()) > 1 }, 3*time.Second, 100*time.Millisecond,
		"one disruption is re-run once")
	assert.Equal(t, []string{wantB}, rerunPaths(), "job A's run lost nothing on this worker")
}
