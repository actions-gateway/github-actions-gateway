package provisioner

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/actions-gateway/github-actions-gateway/agc/internal/runnercore"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

// Eviction recovery on the scale-set tier. The capability existed only on
// classic, where provision() watches the pod it created and still holds the acquired
// payload's run identity. The scale-set tier has neither, so identity is stamped on the
// worker pod at creation and the owning reconciler drives detection —
// RecoverEvictedScaleSetWorkers. These tests pin both halves plus the properties that
// keep the mechanism from firing twice or firing on the wrong tier.

// evictionRecoveryMetrics builds unregistered counters for the eviction paths.
func evictionRecoveryMetrics() *runnercore.Metrics {
	return &runnercore.Metrics{
		EvictionRetries: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "t_q417_eviction_retries_total",
		}, []string{"namespace", "runner_group", "cause"}),
		EvictionRetriesExhausted: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "t_q417_eviction_retries_exhausted_total",
		}, []string{"namespace", "runner_group", "cause"}),
		EvictionRecoveryIdentityUnknown: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "t_q417_eviction_recovery_identity_unknown_total",
		}, []string{"namespace", "runner_group", "cause"}),
		EvictionRecoveryEvidenceLost: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "t_q809_eviction_recovery_evidence_lost_total",
		}, []string{"namespace", "runner_group", "cause"}),
		EvictionRerunWithheld: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "t_q1177_eviction_rerun_withheld_total",
		}, []string{"namespace", "runner_group", "cause", "reason"}),
		AutoRetryPaused: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "t_q1245_auto_retry_paused",
		}, []string{"namespace", "runner_group", "cause"}),
		AbandonedRunForceCancels: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "t_q1230_abandoned_run_force_cancels_total",
		}, []string{"namespace", "runner_group", "outcome"}),
	}
}

// scaleSetWorkerPod builds a worker pod as ProvisionScaleSetWorker would have created
// it: the owner label, the scale-set tier marker, and the run-identity annotations.
func scaleSetWorkerPod(name string, annotations map[string]string) *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: "team-a",
			Labels: map[string]string{
				LabelRunnerSet:           "gpu",
				LabelAcquisitionProtocol: AcquisitionProtocolScaleSet,
			},
			Annotations: annotations,
		},
		Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "runner", Image: "runner:test"}}},
	}
}

// evicted marks a pod as the kubelet does when it evicts it under node pressure. A pod
// with no container status is given a runner that ran, since one that never started is
// the abandoned arm's (evictedBeforeStart).
func evicted(pod *corev1.Pod) *corev1.Pod {
	pod.Status.Phase = corev1.PodFailed
	pod.Status.Reason = podReasonEvicted
	return ran(pod)
}

// evictedBeforeStart is evicted for a worker none of whose containers started.
func evictedBeforeStart(pod *corev1.Pod) *corev1.Pod {
	pod.Status.Phase = corev1.PodFailed
	pod.Status.Reason = podReasonEvicted
	return pod
}

// ran gives a pod with no container status a runner container that started.
func ran(pod *corev1.Pod) *corev1.Pod {
	if len(pod.Status.ContainerStatuses) == 0 {
		pod.Status.ContainerStatuses = []corev1.ContainerStatus{{
			Name:        "runner",
			ContainerID: "containerd://runner",
			State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{
				ExitCode: 137, StartedAt: metav1.NewTime(time.Unix(1_700_000_000, 0)),
			}},
		}}
	}
	return pod
}

// identityAnnotations is the run identity a scale-set assignment carrying full
// JobMessageBase fields produces on the worker pod.
func identityAnnotations() map[string]string {
	return map[string]string{
		AnnotationRunID:      "4242",
		AnnotationRepository: "myorg/myrepo",
	}
}

// recoveryFixture wires a Provisioner against a fake client and a counting stand-in for
// the rerun-failed-jobs endpoint, returning the paths it was called with.
func recoveryFixture(t *testing.T, pods ...*corev1.Pod) (*Provisioner, *stubTarget, *runnercore.Metrics, *atomic.Int64, chan string) {
	t.Helper()
	return recoveryFixtureWith(t, interceptor.Funcs{}, pods...)
}

// recoveryFixtureWith is recoveryFixture with the fake client's calls intercepted, for
// the apiserver races the claim path has to classify.
func recoveryFixtureWith(t *testing.T, ic interceptor.Funcs, pods ...*corev1.Pod) (*Provisioner, *stubTarget, *runnercore.Metrics, *atomic.Int64, chan string) {
	t.Helper()

	// One run state per run ID, answering as GitHub does: an accepted re-run starts the
	// next attempt, which refuses another re-run while it is in progress.
	var (
		runsMu sync.Mutex
		runs   = map[string]*ledgerRunAPI{}
	)
	rerunCount := &atomic.Int64{}
	paths := make(chan string, 8)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, runID, _ := strings.Cut(strings.TrimSuffix(r.URL.Path, "/rerun-failed-jobs"), "/runs/")
		runsMu.Lock()
		run, ok := runs[runID]
		if !ok {
			run = &ledgerRunAPI{conclusion: "failure", attempt: 1}
			runs[runID] = run
		}
		runsMu.Unlock()
		if !run.handle(w, r) {
			return
		}
		rerunCount.Add(1)
		select {
		case paths <- r.URL.Path:
		default:
		}
	}))
	t.Cleanup(srv.Close)

	builder := fake.NewClientBuilder().WithScheme(clientgoscheme.Scheme)
	for _, pod := range pods {
		builder = builder.WithObjects(pod)
	}
	fc := builder.WithInterceptorFuncs(ic).Build()

	m := evictionRecoveryMetrics()
	p := NewProvisioner(fc, m, nil)
	p.TokenFunc = func(context.Context) (string, error) { return "tok", nil }
	p.GitHubAPIURL = srv.URL
	p.HTTPClient = srv.Client()

	target := &stubTarget{
		key: client.ObjectKey{Namespace: "team-a", Name: "gpu"},
		spec: &ResolvedSpec{
			WorkerImage:        "runner:test",
			MaxEvictionRetries: 2,
			// Zero delay keeps the test fast; the delay itself is handleEviction's,
			// already covered by the classic tests.
			EvictionRetryDelay: 0,
		},
	}
	return p, target, m, rerunCount, paths
}

// releaseRecovery waits for a recovery, then runs one pending sweep and waits for what it
// releases: a disruption arm parks its re-run until the sweep finds the run concluded.
func releaseRecovery(t *testing.T, ctx context.Context, p *Provisioner, done <-chan struct{}) {
	t.Helper()
	<-done
	for _, released := range p.sweepPendingReruns(ctx) {
		select {
		case <-released:
		case <-time.After(10 * time.Second):
			t.Fatal("a released re-run never finished")
		}
	}
}

// TestRecoverEvictedScaleSetWorkers_RerunsTheEvictedRun is the headline behaviour: an
// evicted scale-set worker gets its run re-run automatically.
// It asserts the run named in the API call comes from the pod's own
// annotations — the only place this tier records it.
func TestRecoverEvictedScaleSetWorkers_RerunsTheEvictedRun(t *testing.T) {
	ctx := context.Background()
	p, target, m, rerunCount, paths := recoveryFixture(t,
		evicted(scaleSetWorkerPod("runner-gpu-job1", identityAnnotations())))

	done, err := p.RecoverEvictedScaleSetWorkers(ctx, target)
	require.NoError(t, err)
	releaseRecovery(t, ctx, p, done)

	require.Equal(t, int64(1), rerunCount.Load(), "the evicted run must be re-run exactly once")
	select {
	case path := <-paths:
		assert.Equal(t, "/repos/myorg/myrepo/actions/runs/4242/rerun-failed-jobs", path)
	default:
		t.Fatal("rerun API path was not recorded")
	}

	assert.Equal(t, float64(1),
		testutil.ToFloat64(m.EvictionRetries.WithLabelValues("team-a", "gpu", recoveryCauseEviction)))

	// The pod is claimed, which is what makes the next reconcile skip it.
	var pod corev1.Pod
	require.NoError(t, p.Client.Get(ctx, client.ObjectKey{Namespace: "team-a", Name: "runner-gpu-job1"}, &pod))
	handled, ok := pod.Annotations[AnnotationEvictionHandledAt]
	require.True(t, ok, "the evicted pod must be stamped as handled")
	_, perr := time.Parse(time.RFC3339, handled)
	assert.NoError(t, perr, "the handled stamp must be a parseable RFC 3339 time")
}

// TestRecoverEvictedScaleSetWorkers_AtMostOncePerPod is the property that makes the
// mechanism safe to run every reconcile. The reconciler sees the same terminal pod for
// as long as completedPodTTL retains it, so without the set-once claim each reconcile
// would spend another slot of the run's retry budget on one eviction.
func TestRecoverEvictedScaleSetWorkers_AtMostOncePerPod(t *testing.T) {
	ctx := context.Background()
	p, target, _, rerunCount, _ := recoveryFixture(t,
		evicted(scaleSetWorkerPod("runner-gpu-job1", identityAnnotations())))

	for i := 0; i < 3; i++ {
		done, err := p.RecoverEvictedScaleSetWorkers(ctx, target)
		require.NoError(t, err)
		releaseRecovery(t, ctx, p, done)
	}

	assert.Equal(t, int64(1), rerunCount.Load(),
		"repeated reconciles of one evicted pod must produce exactly one re-run")
}

// TestRecoverEvictedScaleSetWorkers_IgnoresClassicWorkers guards the double-report the
// design constraint calls out. A classic worker's eviction is already handled inline by
// the provision() goroutine that owns it; if this pass also fired on classic pods, one
// eviction would consume two slots of the run's budget.
func TestRecoverEvictedScaleSetWorkers_IgnoresClassicWorkers(t *testing.T) {
	ctx := context.Background()
	classic := evicted(scaleSetWorkerPod("runner-gpu-classic", identityAnnotations()))
	delete(classic.Labels, LabelAcquisitionProtocol)

	p, target, _, rerunCount, _ := recoveryFixture(t, classic)

	done, err := p.RecoverEvictedScaleSetWorkers(ctx, target)
	require.NoError(t, err)
	releaseRecovery(t, ctx, p, done)

	assert.Equal(t, int64(0), rerunCount.Load(),
		"a worker with no scale-set tier marker is the classic path's to recover")
	var pod corev1.Pod
	require.NoError(t, p.Client.Get(ctx, client.ObjectKey{Namespace: "team-a", Name: "runner-gpu-classic"}, &pod))
	assert.NotContains(t, pod.Annotations, AnnotationEvictionHandledAt)
}

// TestRecoverEvictedScaleSetWorkers_IgnoresNonEvictionOutcomes pins the phase/reason
// test. A pod that failed for any reason other than a kubelet eviction ran its job and
// reported its own outcome, so re-running it would both double-report and burn budget.
func TestRecoverEvictedScaleSetWorkers_IgnoresNonEvictionOutcomes(t *testing.T) {
	ctx := context.Background()

	failedNotEvicted := scaleSetWorkerPod("runner-gpu-failed", identityAnnotations())
	failedNotEvicted.Status.Phase = corev1.PodFailed
	failedNotEvicted.Status.Reason = "" // an ordinary non-zero runner exit

	succeeded := scaleSetWorkerPod("runner-gpu-ok", identityAnnotations())
	succeeded.Status.Phase = corev1.PodSucceeded

	running := scaleSetWorkerPod("runner-gpu-live", identityAnnotations())
	running.Status.Phase = corev1.PodRunning

	p, target, _, rerunCount, _ := recoveryFixture(t, failedNotEvicted, succeeded, running)

	done, err := p.RecoverEvictedScaleSetWorkers(ctx, target)
	require.NoError(t, err)
	releaseRecovery(t, ctx, p, done)

	assert.Equal(t, int64(0), rerunCount.Load(),
		"only PodFailed/Evicted is a kubelet eviction; nothing else may trigger a re-run")
}

// TestRecoverEvictedScaleSetWorkers_IdentityUnknownIsSurfaced covers the one failure
// mode that makes the whole mechanism inert: an assignment that carried no workflow-run
// identity leaves nothing to re-run. It must be loud — a counter and an owner Event —
// rather than a silent no-op that looks indistinguishable from "no evictions happened".
func TestRecoverEvictedScaleSetWorkers_IdentityUnknownIsSurfaced(t *testing.T) {
	ctx := context.Background()
	p, target, m, rerunCount, _ := recoveryFixture(t,
		evicted(scaleSetWorkerPod("runner-gpu-noid", nil)))

	done, err := p.RecoverEvictedScaleSetWorkers(ctx, target)
	require.NoError(t, err)
	releaseRecovery(t, ctx, p, done)

	assert.Equal(t, int64(0), rerunCount.Load(), "there is no run to re-run")
	assert.Equal(t, float64(1),
		testutil.ToFloat64(m.EvictionRecoveryIdentityUnknown.WithLabelValues("team-a", "gpu", recoveryCauseEviction)))
	assert.Contains(t, target.events, "EvictionRecoveryIdentityUnknown")

	// Claimed anyway: the verdict is final for this pod, so later reconciles must not
	// re-adjudicate it and re-emit the same warning every time.
	var pod corev1.Pod
	require.NoError(t, p.Client.Get(ctx, client.ObjectKey{Namespace: "team-a", Name: "runner-gpu-noid"}, &pod))
	assert.Contains(t, pod.Annotations, AnnotationEvictionHandledAt)
}

// TestRecoverEvictedScaleSetWorkers_RerunURLRejectsAdversarialRepository verifies that an
// owner or repository read back off a worker pod never reaches the GitHub API unless it
// is a valid name: the annotation is the only input the re-run URL is built from.
func TestRecoverEvictedScaleSetWorkers_RerunURLRejectsAdversarialRepository(t *testing.T) {
	cases := []struct {
		name       string
		repository string
		reruns     int64
	}{
		// The control: a valid name is re-run, so a zero below is the validation.
		{"valid owner and repo", "myorg/myrepo", 1},
		// ".." passes a dots-allowed character class but must be rejected by the
		// alphanumeric-first requirement to prevent path traversal.
		{"path traversal via dot-dot owner", "../myrepo", 0},
		{"path traversal via dot-dot repo", "myorg/..", 0},
		{"semicolon in owner", "my;org/myrepo", 0},
		{"space in repo name", "myorg/my repo", 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			p, target, _, rerunCount, _ := recoveryFixture(t,
				evicted(scaleSetWorkerPod("runner-gpu-adv", map[string]string{
					AnnotationRunID:      "4242",
					AnnotationRepository: tc.repository,
				})))

			done, err := p.RecoverEvictedScaleSetWorkers(ctx, target)
			require.NoError(t, err)
			releaseRecovery(t, ctx, p, done)

			assert.Equal(t, tc.reruns, rerunCount.Load(),
				"re-run API calls for repository %q", tc.repository)
		})
	}
}

// TestRecoverEvictedScaleSetWorkers_OneAttemptIsOneRerun pins the merge: three
// evicted workers of one run attempt cost one re-run and one budget slot, because
// rerun-failed-jobs re-runs every failed job of the attempt at once. Unmerged, each
// reserves a slot and runs its own loop, so the second lands another re-run once the
// first concludes and the third finds the budget exhausted. Deleting the merge branch
// of reserveScaleSetRerun turns this red with exactly that shape.
func TestRecoverEvictedScaleSetWorkers_OneAttemptIsOneRerun(t *testing.T) {
	ctx := context.Background()
	pods := []*corev1.Pod{
		evicted(scaleSetWorkerPod("runner-gpu-a", identityAnnotations())),
		evicted(scaleSetWorkerPod("runner-gpu-b", identityAnnotations())),
		evicted(scaleSetWorkerPod("runner-gpu-c", identityAnnotations())),
	}
	p, target, m, _, _ := recoveryFixture(t, pods...)
	target.spec.MaxEvictionRetries = 2
	p.EvictionRerunRetryInterval = time.Millisecond
	// The run stays in progress until all three disruptions are recorded, as GitHub
	// holds it until every disrupted job concludes.
	api := &ledgerRunAPI{conclusion: "failure", attempt: 1, holdUntil: func() bool {
		l, _, err := p.readRerunLedger(ctx, target)
		if err != nil || l.Reruns["4242"] == nil || l.Reruns["4242"].Attempts["1"] == nil {
			return false
		}
		return len(l.Reruns["4242"].Attempts["1"].Disruptions) == len(pods)
	}}
	srv := api.server(t)
	p.GitHubAPIURL, p.HTTPClient = srv.URL, srv.Client()

	done, err := p.RecoverEvictedScaleSetWorkers(ctx, target)
	require.NoError(t, err)
	releaseRecovery(t, ctx, p, done)

	assert.Equal(t, int64(1), api.reruns.Load(), "one attempt's disruptions share one re-run")
	assert.Equal(t, float64(1),
		testutil.ToFloat64(m.EvictionRetries.WithLabelValues("team-a", "gpu", recoveryCauseEviction)),
		"one slot reserved; the other two merged")
	assert.Equal(t, float64(0),
		testutil.ToFloat64(m.EvictionRetriesExhausted.WithLabelValues("team-a", "gpu", recoveryCauseEviction)))
	assert.NotContains(t, target.events, "EvictionRetriesExhausted")

	l, _, err := p.readRerunLedger(ctx, target)
	require.NoError(t, err)
	require.Contains(t, l.Reruns, "4242")
	assert.Equal(t, 1, l.Reruns["4242"].Count)
	assert.ElementsMatch(t, []string{"runner-gpu-a", "runner-gpu-b", "runner-gpu-c"},
		l.Reruns["4242"].Attempts["1"].Disruptions, "the re-run records every disruption it covered")
}

// TestRecoverEvictedScaleSetWorkers_NoEvictedPodsIsCheap asserts the common path returns
// a usable closed channel and never resolves the spec — this runs on every reconcile of
// every ScaleSet RunnerSet, so it must cost one cached List and nothing more.
func TestRecoverEvictedScaleSetWorkers_NoEvictedPodsIsCheap(t *testing.T) {
	ctx := context.Background()
	p, target, _, rerunCount, _ := recoveryFixture(t,
		scaleSetWorkerPod("runner-gpu-live", identityAnnotations()))
	target.spec = nil // Resolve would nil-panic if it were consulted

	done, err := p.RecoverEvictedScaleSetWorkers(ctx, target)
	require.NoError(t, err)
	<-done // must not block

	assert.Equal(t, int64(0), rerunCount.Load())
}

// TestDisruptionOf_NamesTheJobForTheAlreadyRerunCheck: the runner is named only where a
// start was recorded for it, since a pre-registered runner that took no job is on none.
// A parked re-run is given it either way.
func TestDisruptionOf_NamesTheJobForTheAlreadyRerunCheck(t *testing.T) {
	created := metav1.NewTime(time.Now().Add(-time.Hour).Truncate(time.Second))
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "pod-a", CreationTimestamp: created,
		Annotations: map[string]string{annotationJobName: "build", AnnotationRunnerName: "gpu-1"}}}
	assert.Equal(t, rerunDisruption{key: "pod-a", job: "build", workerRunner: "gpu-1", assignedAt: created.Time}, disruptionOf(pod))

	pod.Annotations[AnnotationStartedJobID] = "job-1"
	assert.Equal(t, rerunDisruption{key: "pod-a", job: "build", runner: "gpu-1", workerRunner: "gpu-1", assignedAt: created.Time}, disruptionOf(pod))
}

// TestRecoverEvictedScaleSetWorkers_AHumansReRunIsLeftAlone is the late scan: the evicted
// pod outlived an AGC outage during which somebody re-ran its run, and that attempt
// failed on its own, so a re-run would retry a genuine failure.
func TestRecoverEvictedScaleSetWorkers_AHumansReRunIsLeftAlone(t *testing.T) {
	now := time.Now()
	api := &futilityAPI{run: secondAttempt(now, nil), jobs: []map[string]any{ranInAttempt(now, "build", "gpu-new", "failure")}}
	pod := evicted(scaleSetWorkerPod("pod-a", identityAnnotations()))
	pod.CreationTimestamp = metav1.NewTime(now.Add(-time.Hour))
	pod.Annotations[AnnotationRunnerName] = "gpu-old"
	pod.Annotations[AnnotationStartedJobID] = "job-1"
	p, target := futilityFixture(t, api)
	target.spec = &ResolvedSpec{MaxEvictionRetries: 2}
	require.NoError(t, p.Client.Create(context.Background(), pod))

	done, err := p.RecoverEvictedScaleSetWorkers(context.Background(), target)
	require.NoError(t, err)
	releaseRecovery(t, context.Background(), p, done)

	assertWithheld(t, p, target, api, recoveryCauseEviction, rerunWithheldReasonAlreadyRerun, false)
}

// TestProvisionScaleSetWorker_StampsIdentityAndTier is the other half of the port: a
// scale-set worker pod must carry the run identity and the tier marker, because the pod
// is the only durable record either one has. Without this, recovery has nothing to read.
func TestProvisionScaleSetWorker_StampsIdentityAndTier(t *testing.T) {
	ctx := context.Background()
	fc := fake.NewClientBuilder().WithScheme(clientgoscheme.Scheme).Build()
	p := NewProvisioner(fc, nil, nil)
	target := &stubTarget{
		key:  client.ObjectKey{Namespace: "team-a", Name: "gpu"},
		spec: &ResolvedSpec{WorkerImage: "runner:test"},
	}

	require.NoError(t, p.ProvisionScaleSetWorker(ctx, target, ScaleSetJob{
		JobID:      "job-uuid-1",
		JITConfig:  "eyJ4IjoxfQ==",
		Owner:      "myorg",
		Repository: "myrepo",
		RunID:      "4242",
		JobName:    "build",
	}))

	var pod corev1.Pod
	require.NoError(t, p.Client.Get(ctx, client.ObjectKey{
		Namespace: "team-a", Name: scaleSetPodName("gpu", "job-uuid-1"),
	}, &pod))

	assert.Equal(t, AcquisitionProtocolScaleSet, pod.Labels[LabelAcquisitionProtocol])
	assert.Equal(t, "4242", pod.Annotations[AnnotationRunID])
	assert.Equal(t, "myorg/myrepo", pod.Annotations[AnnotationRepository],
		"the protocol splits owner and repo; the annotation is the joined owner/repo the REST API takes")
	assert.Equal(t, "build", pod.Annotations[annotationJobName])
}

// TestProvisionScaleSetWorker_ProvisionsWithoutIdentity guards the degrade path: an
// assignment with no identity still gets a worker and still runs its job. Only automatic
// eviction recovery is lost, and RecoverEvictedScaleSetWorkers reports that loss.
func TestProvisionScaleSetWorker_ProvisionsWithoutIdentity(t *testing.T) {
	ctx := context.Background()
	fc := fake.NewClientBuilder().WithScheme(clientgoscheme.Scheme).Build()
	p := NewProvisioner(fc, nil, nil)
	target := &stubTarget{
		key:  client.ObjectKey{Namespace: "team-a", Name: "gpu"},
		spec: &ResolvedSpec{WorkerImage: "runner:test"},
	}

	require.NoError(t, p.ProvisionScaleSetWorker(ctx, target, ScaleSetJob{
		JobID:     "job-uuid-2",
		JITConfig: "eyJ4IjoxfQ==",
	}))

	var pod corev1.Pod
	require.NoError(t, p.Client.Get(ctx, client.ObjectKey{
		Namespace: "team-a", Name: scaleSetPodName("gpu", "job-uuid-2"),
	}, &pod))
	assert.Equal(t, AcquisitionProtocolScaleSet, pod.Labels[LabelAcquisitionProtocol])
	assert.NotContains(t, pod.Annotations, AnnotationRunID)
}

// TestClaimDisruptionRecovery_LedgerRejectsTheSecondClaimant is the test the
// at-most-once property now rests on. Two AGC replicas reconciling the same RunnerSet
// both read the pod before either writes, so both see an unadjudicated disruption; the
// recovery-claim ledger is what stops both from calling rerun-failed-jobs. It replaced
// the pod's own optimistic lock because the lock has to outlive a pod two of the
// recovery arms delete.
func TestClaimDisruptionRecovery_LedgerRejectsTheSecondClaimant(t *testing.T) {
	ctx := context.Background()
	p, target, _, _, _ := recoveryFixture(t)

	require.NoError(t, p.claimDisruptionRecovery(ctx, target, "runner-gpu-race", "", recoveryCauseDeletion, nil),
		"the first claim must win")

	err := p.claimDisruptionRecovery(ctx, target, "runner-gpu-race", "", recoveryCauseDeletion, nil)
	require.Error(t, err, "the second claim must be rejected, not silently applied")
	assert.ErrorIs(t, err, errRecoveryClaimHeld,
		"a lost claim must be errRecoveryClaimHeld so the caller recognises it and skips: got %v", err)

	// A different pod of the same owner is a different disruption and must still claim.
	require.NoError(t, p.claimDisruptionRecovery(ctx, target, "runner-gpu-other", "", recoveryCauseDeletion, nil))
}

// TestClaimDisruptionRecovery_SurvivesAConcurrentLedgerWrite pins the retry the ledger
// needs: the two detection paths are routinely
// concurrent, so the optimistic lock raises a Conflict that is another CLAIM rather
// than a rival for this pod. Re-reading and re-applying is what keeps the second pod's
// disruption recoverable.
func TestClaimDisruptionRecovery_SurvivesAConcurrentLedgerWrite(t *testing.T) {
	ctx := context.Background()
	var updates atomic.Int64
	p, target, _, _, _ := recoveryFixtureWith(t, interceptor.Funcs{
		Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
			if cm, ok := obj.(*corev1.ConfigMap); ok && updates.Add(1) == 1 {
				return apierrors.NewConflict(
					corev1.Resource("configmaps"), cm.Name, errors.New("the object has been modified"))
			}
			return c.Update(ctx, obj, opts...)
		},
	})
	require.NoError(t, p.claimDisruptionRecovery(ctx, target, "runner-gpu-first", "", recoveryCauseDeletion, nil))
	require.NoError(t, p.claimDisruptionRecovery(ctx, target, "runner-gpu-second", "", recoveryCauseDeletion, nil),
		"a conflict from another claim must be retried, not read as this pod being claimed")
	assert.Greater(t, updates.Load(), int64(1), "the conflicting update must actually have been retried")
}

// TestClaimDisruptionRecovery_ConcurrentClaimsAllLand is the shape a node drain takes:
// every worker the node held is disrupted in one instant, both detection paths see each
// of them, and they all read and write one per-RunnerSet ledger. Twenty concurrent
// claimants provoke the compare-and-swap rather than injecting it, and every claim must
// still be there at the end — a claim that could not be recorded is a run reported as
// needing a manual re-run, which is the outcome this whole mechanism exists to remove.
//
// It is the test that found claimMu: with the retry budget alone, eight claimants was
// already enough to exhaust it.
func TestClaimDisruptionRecovery_ConcurrentClaimsAllLand(t *testing.T) {
	ctx := context.Background()
	p, target, _, _, _ := recoveryFixture(t)

	const claimants = 20
	var wg sync.WaitGroup
	errs := make([]error, claimants)
	for i := range claimants {
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs[i] = p.claimDisruptionRecovery(ctx, target, fmt.Sprintf("runner-gpu-%d", i), "", recoveryCauseDeletion, nil)
		}()
	}
	wg.Wait()
	for i, err := range errs {
		require.NoError(t, err, "claimant %d must land its claim", i)
	}

	var cm corev1.ConfigMap
	require.NoError(t, p.Client.Get(ctx, client.ObjectKey{
		Namespace: "team-a", Name: scaleSetRecoveryClaimsConfigMapName("gpu"),
	}, &cm))
	ledger, err := decodeRecoveryClaims(cm.Data[recoveryClaimDataKey])
	require.NoError(t, err)
	assert.Len(t, ledger.Claims, claimants,
		"every concurrent claim must survive; a missing one is a disruption two claimants can both recover")
}

// TestClaimDisruptionRecovery_OutlastsAnotherReplicasBurst is a drain that coincides
// with a rolling update: two replicas share one ledger, and claimMu serialises only a
// replica's own claims, so the other replica's back-to-back burst wins a round of the
// compare-and-swap with every write. The claim here loses a dozen rounds, each to a
// landed claim, and must still land.
func TestClaimDisruptionRecovery_OutlastsAnotherReplicasBurst(t *testing.T) {
	ctx := context.Background()
	const burst = 12
	rival, target, _, _, _ := recoveryFixture(t)
	require.NoError(t, rival.claimDisruptionRecovery(ctx, target, "runner-gpu-rival-seed", "", recoveryCauseDeletion, nil))

	var updates, landed atomic.Int64
	shared, ok := rival.Client.(client.WithWatch)
	require.True(t, ok, "the fixture's fake client must be wrappable")
	p := NewProvisioner(interceptor.NewClient(shared, interceptor.Funcs{
		Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
			if _, isCM := obj.(*corev1.ConfigMap); isCM {
				updates.Add(1)
				// The rival's next claim lands between this replica's read and its
				// write, so the apiserver's own resourceVersion check refuses it.
				if n := landed.Add(1); n <= burst {
					if err := rival.claimDisruptionRecovery(ctx, target, fmt.Sprintf("runner-gpu-rival-%d", n), "", recoveryCauseDeletion, nil); err != nil {
						return err
					}
				}
			}
			return c.Update(ctx, obj, opts...)
		},
	}), evictionRecoveryMetrics(), nil)

	require.NoError(t, p.claimDisruptionRecovery(ctx, target, "runner-gpu-mine", "", recoveryCauseDeletion, nil),
		"every conflict was another replica's progress, so the claim must keep retrying")
	assert.Equal(t, int64(burst+1), updates.Load(), "each rival claim must have cost this replica one lost round")

	var cm corev1.ConfigMap
	require.NoError(t, shared.Get(ctx, client.ObjectKey{
		Namespace: "team-a", Name: scaleSetRecoveryClaimsConfigMapName("gpu"),
	}, &cm))
	ledger, err := decodeRecoveryClaims(cm.Data[recoveryClaimDataKey])
	require.NoError(t, err)
	assert.Len(t, ledger.Claims, burst+2, "the seed, the rival's burst and this replica's claim must all survive")
	assert.Contains(t, ledger.Claims, "runner-gpu-mine")
}

// TestClaimDisruptionRecovery_ConflictsEndWithTheContext pins the deadline a caller can
// put on the uncounted retry: a claim still conflicting when its context ends gives up
// with the context's error.
func TestClaimDisruptionRecovery_ConflictsEndWithTheContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	const cancelAt = 20
	var updates atomic.Int64
	p, target, _, _, _ := recoveryFixtureWith(t, interceptor.Funcs{
		Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
			cm, isCM := obj.(*corev1.ConfigMap)
			if !isCM {
				return c.Update(ctx, obj, opts...)
			}
			switch n := updates.Add(1); {
			case n == cancelAt:
				cancel()
			case n > cancelAt+5:
				return errors.New("the claim kept writing after its context ended")
			}
			return apierrors.NewConflict(corev1.Resource("configmaps"), cm.Name, errors.New("the object has been modified"))
		},
	})
	require.NoError(t, p.claimDisruptionRecovery(context.Background(), target, "runner-gpu-seed", "", recoveryCauseDeletion, nil))

	err := p.claimDisruptionRecovery(ctx, target, "runner-gpu-contended", "", recoveryCauseDeletion, nil)
	require.ErrorIs(t, err, context.Canceled)
	assert.Equal(t, int64(cancelAt), updates.Load(), "the claim must stop at the first round after its context ends")
}

// TestPruneRecoveryClaims_BoundsTheLedger pins both bounds the ledger carries, because
// it is the one thing in this mechanism that grows with the number of disruptions
// rather than with the number of RunnerSets: an entry past its TTL goes, and the oldest
// go once the cap is reached whatever their age.
func TestPruneRecoveryClaims_BoundsTheLedger(t *testing.T) {
	now := time.Date(2026, 9, 13, 12, 0, 0, 0, time.UTC)

	ledger := &recoveryClaimLedger{Claims: map[string]recoveryClaim{
		"fresh": {ClaimedAt: now.Add(-time.Minute)},
		"stale": {ClaimedAt: now.Add(-recoveryClaimTTL - time.Minute)},
	}}
	pruneRecoveryClaims(ledger, now)
	assert.Contains(t, ledger.Claims, "fresh")
	assert.NotContains(t, ledger.Claims, "stale", "a claim past the TTL must be reclaimed")

	over := &recoveryClaimLedger{Claims: map[string]recoveryClaim{}}
	for i := range maxRecoveryClaims + 10 {
		over.Claims[fmt.Sprintf("runner-%04d", i)] = recoveryClaim{ClaimedAt: now.Add(-time.Duration(i) * time.Second)}
	}
	pruneRecoveryClaims(over, now)
	require.Len(t, over.Claims, maxRecoveryClaims, "the cap must bound the ledger regardless of the TTL")
	assert.Contains(t, over.Claims, "runner-0000", "the newest claim must survive the cap")
	assert.NotContains(t, over.Claims, fmt.Sprintf("runner-%04d", maxRecoveryClaims+9),
		"the oldest claim must be the one dropped")
}

// drainedWorker builds the deletion arm's drain shape: a scale-set worker
// deleted while running, whose container then recorded an exit — the drain shape
// externallyDeletedBeforeTerminal admits.
func drainedWorker(name string) *corev1.Pod {
	pod := scaleSetWorkerPod(name, identityAnnotations())
	deletedAt := metav1.NewTime(time.Now().Add(-40 * time.Second))
	grace := int64(30)
	pod.DeletionTimestamp = &deletedAt
	pod.DeletionGracePeriodSeconds = &grace
	pod.Finalizers = []string{"test.actions-gateway.com/hold"} // a fake client rejects a deletionTimestamp without one
	pod.Status.Phase = corev1.PodFailed
	pod.Status.ContainerStatuses = []corev1.ContainerStatus{{
		Name: "runner",
		State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{
			ExitCode:   1,
			FinishedAt: metav1.NewTime(deletedAt.Add(-25 * time.Second)),
		}},
	}}
	return pod
}

// TestRecoverEvictedScaleSetWorkers_PodGoneBeforeTheStampIsStillRecovered is the
// headline of the recovery-claim ledger: the
// kubelet finished tearing the drained pod down between the cached List and the write
// back to it. That does not end the recovery
// — the claim is in the ledger, taken before the pod is touched, and the
// evidence was read off the informer before the pod went.
func TestRecoverEvictedScaleSetWorkers_PodGoneBeforeTheStampIsStillRecovered(t *testing.T) {
	ctx := context.Background()
	p, target, m, rerunCount, _ := recoveryFixtureWith(t, interceptor.Funcs{
		Patch: func(_ context.Context, _ client.WithWatch, obj client.Object, _ client.Patch, _ ...client.PatchOption) error {
			return apierrors.NewNotFound(corev1.Resource("pods"), obj.GetName())
		},
	}, drainedWorker("runner-gpu-vanished"))

	done, err := p.RecoverEvictedScaleSetWorkers(ctx, target)
	require.NoError(t, err)
	releaseRecovery(t, ctx, p, done)

	assert.Equal(t, int64(1), rerunCount.Load(),
		"a drain whose pod went away before the marker could be stamped must still be re-run")
	assert.Equal(t, float64(0),
		testutil.ToFloat64(m.EvictionRecoveryEvidenceLost.WithLabelValues("team-a", "gpu", recoveryCauseDeletion)),
		"a recovered disruption must not also be reported as unrecoverable")
	assert.NotContains(t, target.events, "EvictionRecoveryEvidenceLost")
}

// TestRecoverEvictedScaleSetWorkers_ConcurrentPodWriteDoesNotCostTheRerun covers the
// concurrent write: the kubelet publishing the terminal phase is guaranteed to be racing,
// because that transition is the edge that triggers the reconcile. A
// Conflict against the pod's optimistic lock must not be read as "already claimed
// elsewhere": the pod
// write arbitrates nothing, so any failure of it is advisory.
func TestRecoverEvictedScaleSetWorkers_ConcurrentPodWriteDoesNotCostTheRerun(t *testing.T) {
	ctx := context.Background()
	p, target, _, rerunCount, _ := recoveryFixtureWith(t, interceptor.Funcs{
		Patch: func(_ context.Context, _ client.WithWatch, obj client.Object, _ client.Patch, _ ...client.PatchOption) error {
			return apierrors.NewConflict(
				corev1.Resource("pods"), obj.GetName(), errors.New("the object has been modified"))
		},
	}, drainedWorker("runner-gpu-drained"))

	done, err := p.RecoverEvictedScaleSetWorkers(ctx, target)
	require.NoError(t, err)
	releaseRecovery(t, ctx, p, done)

	assert.Equal(t, int64(1), rerunCount.Load(),
		"a write to the pod raised by a writer that is not a claimant must not cost the disruption its re-run")
}

// TestRecoverEvictedScaleSetWorkers_ClaimHeldElsewhereStillSkips is the half the
// recovery must not lose: a disruption another replica has already claimed is the race
// the ledger exists to lose, and re-running would spend a second slot of the run's
// retry budget on one disruption.
func TestRecoverEvictedScaleSetWorkers_ClaimHeldElsewhereStillSkips(t *testing.T) {
	ctx := context.Background()
	p, target, _, rerunCount, _ := recoveryFixture(t, drainedWorker("runner-gpu-raced"))

	// The other replica's claim, landed before this scan reaches the pod.
	require.NoError(t, p.claimDisruptionRecovery(ctx, target, "runner-gpu-raced", "", recoveryCauseDeletion, nil))

	done, err := p.RecoverEvictedScaleSetWorkers(ctx, target)
	require.NoError(t, err)
	releaseRecovery(t, ctx, p, done)

	assert.Equal(t, int64(0), rerunCount.Load(),
		"the replica that lost the claim must not also re-run the job")
}

// TestRecoverEvictedScaleSetWorkers_UnrecordableClaimIsSurfaced is what is left of the
// evidence-lost report. A disruption whose claim cannot be written durably is the only
// remaining way one goes unrecovered, and acting on it anyway would let a second
// claimant spend another slot of the run's budget — so it must be loud, exactly as an
// unknown identity is. The counter and the Event are unchanged, because what an
// operator does about it is unchanged.
func TestRecoverEvictedScaleSetWorkers_UnrecordableClaimIsSurfaced(t *testing.T) {
	ctx := context.Background()
	p, target, m, rerunCount, _ := recoveryFixtureWith(t, interceptor.Funcs{
		Create: func(_ context.Context, _ client.WithWatch, obj client.Object, _ ...client.CreateOption) error {
			if cm, ok := obj.(*corev1.ConfigMap); ok {
				return apierrors.NewInternalError(fmt.Errorf("etcd is unavailable for %s", cm.Name))
			}
			return nil
		},
	}, drainedWorker("runner-gpu-unrecordable"))

	done, err := p.RecoverEvictedScaleSetWorkers(ctx, target)
	require.NoError(t, err)
	releaseRecovery(t, ctx, p, done)

	assert.Equal(t, int64(0), rerunCount.Load(), "an unclaimable disruption must not be re-run")
	assert.Equal(t, float64(1),
		testutil.ToFloat64(m.EvictionRecoveryEvidenceLost.WithLabelValues("team-a", "gpu", recoveryCauseDeletion)))
	assert.Contains(t, target.events, "EvictionRecoveryEvidenceLost")
	assert.NotContains(t, target.events, "EvictionRecoveryIdentityUnknown",
		"the identity was fine; only the claim could not be recorded")
}

// TestRecoverEvictedScaleSetWorkers_UnparseableLedgerRefusesRatherThanDoubleRuns pins
// the one reading that must not fail open. A ledger nobody can parse arbitrates
// nothing, so treating it as empty would re-run every disruption once per claimant.
func TestRecoverEvictedScaleSetWorkers_UnparseableLedgerRefusesRatherThanDoubleRuns(t *testing.T) {
	ctx := context.Background()
	p, target, m, rerunCount, _ := recoveryFixture(t, drainedWorker("runner-gpu-corrupt"))
	require.NoError(t, p.Client.Create(ctx, &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: "team-a",
			Name:      scaleSetRecoveryClaimsConfigMapName("gpu"),
		},
		Data: map[string]string{recoveryClaimDataKey: "{not json"},
	}))

	done, err := p.RecoverEvictedScaleSetWorkers(ctx, target)
	require.NoError(t, err)
	releaseRecovery(t, ctx, p, done)

	assert.Equal(t, int64(0), rerunCount.Load(), "an unreadable ledger must not be read as unclaimed")
	assert.Equal(t, float64(1),
		testutil.ToFloat64(m.EvictionRecoveryEvidenceLost.WithLabelValues("team-a", "gpu", recoveryCauseDeletion)))
}

// TestRunIdentityFromPod rejects every partial identity. A run is addressed by all three
// of owner, repo, and run_id, so a missing or malformed piece must yield "unknown"
// rather than a request built from a guess.
func TestRunIdentityFromPod(t *testing.T) {
	tests := []struct {
		name        string
		annotations map[string]string
		wantOK      bool
		wantOwner   string
		wantRepo    string
		wantRunID   string
	}{
		{
			name:        "complete",
			annotations: map[string]string{AnnotationRunID: "7", AnnotationRepository: "o/r"},
			wantOK:      true, wantOwner: "o", wantRepo: "r", wantRunID: "7",
		},
		{name: "no annotations", annotations: nil},
		{
			name:        "run id only",
			annotations: map[string]string{AnnotationRunID: "7"},
		},
		{
			name:        "repository only",
			annotations: map[string]string{AnnotationRepository: "o/r"},
		},
		{
			// A run_id of 0 is what an absent workflowRunId decodes to; it addresses no
			// run, so it must be treated as unknown rather than posted to GitHub.
			name:        "zero run id",
			annotations: map[string]string{AnnotationRunID: "0", AnnotationRepository: "o/r"},
		},
		{
			name:        "repository without owner",
			annotations: map[string]string{AnnotationRunID: "7", AnnotationRepository: "justrepo"},
		},
		{
			name:        "repository with empty owner",
			annotations: map[string]string{AnnotationRunID: "7", AnnotationRepository: "/r"},
		},
		{
			name:        "repository with empty name",
			annotations: map[string]string{AnnotationRunID: "7", AnnotationRepository: "o/"},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Annotations: tc.annotations}}
			owner, repo, runID, ok := runIdentityFromPod(pod)
			assert.Equal(t, tc.wantOK, ok)
			assert.Equal(t, tc.wantOwner, owner)
			assert.Equal(t, tc.wantRepo, repo)
			assert.Equal(t, tc.wantRunID, runID)
		})
	}
}

// cleanupDeletedWorker builds the shape the deletion arm exists to REJECT: a scale-set
// worker whose container exited on its own and which was deleted afterwards. It is
// externally deleted, terminal and unclaimed — every precondition the drain arm shares —
// so the only thing separating it from a real drain is the ordering of the delete
// against the exit.
func cleanupDeletedWorker(name string) *corev1.Pod {
	pod := drainedWorker(name)
	requested := pod.DeletionTimestamp.Add(-time.Duration(*pod.DeletionGracePeriodSeconds) * time.Second)
	pod.Status.ContainerStatuses[0].State.Terminated.FinishedAt = metav1.NewTime(requested.Add(-10 * time.Second))
	return pod
}

// debugLogger points p's logger at a buffer at Debug verbosity and returns a reader over
// what it captured.
func debugLogger(p *Provisioner) func() string {
	var buf bytes.Buffer
	var mu sync.Mutex
	p.Log = slog.New(slog.NewJSONHandler(&lockedWriter{w: &buf, mu: &mu}, &slog.HandlerOptions{Level: slog.LevelDebug}))
	return func() string {
		mu.Lock()
		defer mu.Unlock()
		return buf.String()
	}
}

type lockedWriter struct {
	w  *bytes.Buffer
	mu *sync.Mutex
}

func (l *lockedWriter) Write(b []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.w.Write(b)
}

// TestRecoverEvictedScaleSetWorkers_DeclinedDisruptionIsLogged pins the declined-scan log line: a
// scan that judged a terminating worker and declined must say so, because an
// unrecovered pod looks identical whether a scan judged it or no scan ever saw it. The
// e2e drain spec re-stages on the second and fails on the first, and before this line
// both were the same silence — three sightings on main and in the merge queue were
// unattributable to either.
func TestRecoverEvictedScaleSetWorkers_DeclinedDisruptionIsLogged(t *testing.T) {
	ctx := context.Background()
	p, target, _, rerunCount, _ := recoveryFixture(t, cleanupDeletedWorker("runner-gpu-cleanup"))
	logged := debugLogger(p)

	done, err := p.RecoverEvictedScaleSetWorkers(ctx, target)
	require.NoError(t, err)
	releaseRecovery(t, ctx, p, done)

	assert.Equal(t, int64(0), rerunCount.Load(), "a job that failed on its own must not be re-run")
	assert.Contains(t, logged(), "did not qualify as a recoverable disruption")
	assert.Contains(t, logged(), "runner-gpu-cleanup")
}

// TestRecoverEvictedScaleSetWorkers_DeclineIsNotLoggedForNonCandidates keeps the line
// above narrow. It fires only for the ambiguous shape; every pod the scan skips for a
// reason already visible elsewhere stays silent, so the e2e spec's "no verdict" reading
// means what it says and an operator's Debug log does not fill with reaped workers.
func TestRecoverEvictedScaleSetWorkers_DeclineIsNotLoggedForNonCandidates(t *testing.T) {
	reapedByAGC := func() *corev1.Pod {
		pod := cleanupDeletedWorker("runner-gpu-reaped")
		pod.Annotations[AnnotationDeletionReason] = "completed_ttl"
		return pod
	}
	alreadyClaimed := func() *corev1.Pod {
		pod := cleanupDeletedWorker("runner-gpu-claimed")
		pod.Annotations[AnnotationEvictionHandledAt] = time.Now().UTC().Format(time.RFC3339)
		return pod
	}
	stillRunning := func() *corev1.Pod {
		pod := cleanupDeletedWorker("runner-gpu-running")
		pod.Status.Phase = corev1.PodRunning
		return pod
	}
	recoverable := func() *corev1.Pod { return drainedWorker("runner-gpu-drained") }

	for _, tc := range []struct {
		name string
		pod  func() *corev1.Pod
	}{
		{"the AGC's own reap", reapedByAGC},
		{"a recovery already claimed", alreadyClaimed},
		{"a worker still terminating", stillRunning},
		{"a genuine drain, which is recovered instead", recoverable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			p, target, _, _, _ := recoveryFixture(t, tc.pod())
			logged := debugLogger(p)

			done, err := p.RecoverEvictedScaleSetWorkers(ctx, target)
			require.NoError(t, err)
			releaseRecovery(t, ctx, p, done)

			assert.NotContains(t, logged(), "did not qualify as a recoverable disruption")
		})
	}
}

// TestRecoverDisruptedScaleSetWorker_RerunsOffTheEvent is the event path's headline: the pod a
// worker-pod watch event carries is claimed and its run re-run with no reconcile
// listing it. The scan is deliberately never called here, so the rerun can only have
// come off the event path.
func TestRecoverDisruptedScaleSetWorker_RerunsOffTheEvent(t *testing.T) {
	ctx := context.Background()
	pod := drainedWorker("runner-gpu-drained")
	p, target, m, rerunCount, paths := recoveryFixture(t, pod)

	done, err := p.RecoverDisruptedScaleSetWorker(ctx, target, pod.DeepCopy())
	require.NoError(t, err)
	releaseRecovery(t, ctx, p, done)

	assert.Equal(t, int64(1), rerunCount.Load(), "the drained worker's run must be re-run off the event alone")
	assert.Contains(t, <-paths, "/runs/4242/rerun-failed-jobs", "the run comes off the pod's own annotations")
	assert.Equal(t, float64(1), testutil.ToFloat64(m.EvictionRetries.WithLabelValues("team-a", "gpu", recoveryCauseDeletion)))

	var claimed corev1.Pod
	require.NoError(t, p.Client.Get(ctx, client.ObjectKeyFromObject(pod), &claimed))
	assert.Contains(t, claimed.Annotations, AnnotationEvictionHandledAt,
		"the event path claims through the same annotation, or the scan would re-run the job again")
}

// TestRecoverDisruptedScaleSetWorker_IgnoresWhatIsNotADisruption keeps the event path
// as narrow as the scan: it judges with the same arms, so a classic worker, a scale-set
// worker still running, and a recovery already claimed all pass through untouched.
func TestRecoverDisruptedScaleSetWorker_IgnoresWhatIsNotADisruption(t *testing.T) {
	classic := func() *corev1.Pod {
		pod := drainedWorker("runner-classic")
		delete(pod.Labels, LabelAcquisitionProtocol)
		return pod
	}
	running := func() *corev1.Pod {
		pod := scaleSetWorkerPod("runner-running", identityAnnotations())
		pod.Status.Phase = corev1.PodRunning
		return pod
	}
	claimed := func() *corev1.Pod {
		pod := drainedWorker("runner-claimed")
		pod.Annotations[AnnotationEvictionHandledAt] = time.Now().UTC().Format(time.RFC3339)
		return pod
	}
	for _, tc := range []struct {
		name string
		pod  func() *corev1.Pod
	}{
		{"a classic worker", classic},
		{"a worker still running", running},
		{"a recovery already claimed", claimed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			pod := tc.pod()
			p, target, _, rerunCount, _ := recoveryFixture(t, pod)

			done, err := p.RecoverDisruptedScaleSetWorker(ctx, target, pod.DeepCopy())
			require.NoError(t, err)
			releaseRecovery(t, ctx, p, done)

			assert.Equal(t, int64(0), rerunCount.Load())
		})
	}
}

// TestRecoverDisruptedScaleSetWorker_AtMostOnceWithTheScan pins the property that lets
// the two detection paths coexist: a pod both of them see is recovered once, in either
// order. The second arrival is handed the pod as it was before the claim — the stale
// copy an informer event or a cached List really delivers — and loses on the
// optimistic lock rather than by luck.
func TestRecoverDisruptedScaleSetWorker_AtMostOnceWithTheScan(t *testing.T) {
	for _, tc := range []struct {
		name  string
		order []string
	}{
		{"event then scan", []string{"event", "scan"}},
		{"scan then event", []string{"scan", "event"}},
		// Two deliveries of one pod (Failed, then Failed with a deletion timestamp)
		// hand the event path the same disruption twice.
		{"event then event", []string{"event", "event"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			pod := drainedWorker("runner-gpu-drained")
			p, target, _, rerunCount, _ := recoveryFixture(t, pod)

			step := map[string]func(){
				"event": func() {
					// Each delivery is its own copy of the pod as it was: no claim on it.
					done, err := p.RecoverDisruptedScaleSetWorker(ctx, target, pod.DeepCopy())
					require.NoError(t, err)
					releaseRecovery(t, ctx, p, done)
				},
				"scan": func() {
					done, err := p.RecoverEvictedScaleSetWorkers(ctx, target)
					require.NoError(t, err)
					releaseRecovery(t, ctx, p, done)
				},
			}
			for _, s := range tc.order {
				step[s]()
			}

			assert.Equal(t, int64(1), rerunCount.Load(), "one drain must spend exactly one slot of the run's retry budget")
		})
	}
}
