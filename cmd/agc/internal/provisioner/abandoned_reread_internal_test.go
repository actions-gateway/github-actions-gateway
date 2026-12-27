package provisioner

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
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

// flakyRunAPI answers the first failRuns reads of run 111 and the first failJobs of its
// jobs with failWith, and the later ones from run and jobs.
type flakyRunAPI struct {
	mu                 sync.Mutex
	failRuns, failJobs int
	failWith           int
	run, jobs          string
	runReads           int
	posts              int
	onPost             func()
}

func (a *flakyRunAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	a.mu.Lock()
	defer a.mu.Unlock()
	fail := func(left *int) bool {
		if *left == 0 {
			return false
		}
		*left--
		w.WriteHeader(a.failWith)
		return true
	}
	switch {
	case strings.HasSuffix(r.URL.Path, "/force-cancel"):
		a.posts++
		if a.onPost != nil {
			a.onPost()
		}
		w.WriteHeader(http.StatusAccepted)
	case strings.HasSuffix(r.URL.Path, "/jobs"):
		if !fail(&a.failJobs) {
			_, _ = io.WriteString(w, a.jobs)
		}
	default:
		a.runReads++
		if !fail(&a.failRuns) {
			_, _ = io.WriteString(w, a.run)
		}
	}
}

const runInProgress = `{"status":"in_progress","conclusion":null,"run_attempt":1}`

// rereadFixture is a set whose worker for job "stuck" of run 111 is lost while GitHub does
// not answer for the run.
type rereadFixture struct {
	*abandonedScaleSetFixture
	api      *flakyRunAPI
	pod      *corev1.Pod
	assigned time.Time
	lostTo   string
	inFlight *inFlightTarget
	deleted  bool
	waits    int
}

// rereadTarget is the fixture's set, whose settings cannot be read once it is deleted.
type rereadTarget struct {
	*inFlightTarget
	f *rereadFixture
}

func (t rereadTarget) EvictionRetries(ctx context.Context) (int, time.Duration, bool) {
	if t.f.deleted {
		return 0, 0, false
	}
	return t.inFlightTarget.EvictionRetries(ctx)
}

// newRereadFixture fails the first read. meanwhile, where set, changes GitHub or the
// cluster during the wait after it.
func newRereadFixture(t *testing.T, meanwhile func(*rereadFixture), pods ...*corev1.Pod) *rereadFixture {
	t.Helper()
	f := &rereadFixture{
		abandonedScaleSetFixture: newAbandonedScaleSetFixture(t, http.StatusAccepted, pods...),
		api:                      &flakyRunAPI{failRuns: 1, failWith: http.StatusBadGateway, run: runInProgress, jobs: jobsStuckOnly},
		pod:                      reapedWorkerOf("job-a"),
		lostTo:                   abandonedDetectionReaped,
	}
	f.assigned = f.clock.Add(-10 * time.Minute)
	f.pod.CreationTimestamp = metav1.NewTime(f.assigned)
	f.pod.Annotations[annotationJobName] = "stuck"
	f.inFlight = &inFlightTarget{stubTarget: f.target}
	f.p.MaxEvictionRetries = 2
	srv := httptest.NewServer(f.api)
	t.Cleanup(srv.Close)
	f.p.GitHubAPIURL, f.p.HTTPClient = srv.URL, srv.Client()
	f.p.rerunRetryC = func(time.Duration) <-chan time.Time {
		f.waits++
		if f.waits == 1 && meanwhile != nil {
			meanwhile(f)
		}
		c := make(chan time.Time, 1)
		c <- time.Time{}
		return c
	}
	return f
}

func (f *rereadFixture) recover() {
	<-f.p.recoverAbandoned(context.Background(), rereadTarget{f.inFlight, f}, f.pod, f.lostTo)
}

func (f *rereadFixture) waitsToReRun() bool {
	_, waiting := f.p.peekAbandonedRerun(abandonedRerunKey{owner: f.target.Key(), runID: "111"})
	return waiting
}

// withheld returns the reasons the recovery was counted as withheld for.
func (f *rereadFixture) withheld() (reasons []string) {
	for _, r := range []string{rerunWithheldReasonRunUnread, rerunWithheldReasonJobRunning, rerunWithheldReasonRunCancelled, rerunWithheldReasonRetriesDisabled} {
		if testutil.ToFloat64(f.m.EvictionRerunWithheld.WithLabelValues("team-a", "gpu", recoveryCauseAbandoned, r)) > 0 {
			reasons = append(reasons, r)
		}
	}
	return reasons
}

// TestAbandonedReread_AFailedReadIsTriedAgain: the run is force-cancelled and waits to be
// re-run once GitHub answers for it, and is withheld where it never does.
func TestAbandonedReread_AFailedReadIsTriedAgain(t *testing.T) {
	for _, tc := range []struct {
		name               string
		failRuns, failJobs int
		failWith           int
		run                string
		unnamed            bool
		wantReads          int
		wantCancel         bool
	}{
		{name: "the run, once", failRuns: 1, wantReads: 2, wantCancel: true},
		{name: "its jobs, once", failJobs: 1, wantReads: 2, wantCancel: true},
		{name: "up to the last read", failRuns: abandonedRereads, wantReads: 1 + abandonedRereads, wantCancel: true},
		{name: "every read", failRuns: 99, wantReads: 1 + abandonedRereads},
		{name: "an answer no later read changes", failRuns: 1, failWith: http.StatusForbidden, wantReads: 1},
		{name: "a run with no attempt", run: `{"status":"in_progress","run_attempt":0}`, wantReads: 1},
		{name: "a job whose name is not known", failRuns: 1, unnamed: true, wantReads: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newRereadFixture(t, nil)
			f.api.failRuns, f.api.failJobs = tc.failRuns, tc.failJobs
			if tc.failWith != 0 {
				f.api.failWith = tc.failWith
			}
			if tc.run != "" {
				f.api.run = tc.run
			}
			if tc.unnamed {
				delete(f.pod.Annotations, annotationJobName)
			}
			recorded := 0
			f.api.onPost = func() { recorded = f.p.selfCancelledAttempt(context.Background(), f.target, "111") }
			f.recover()

			assert.Equal(t, tc.wantReads, f.api.runReads)
			assert.Equal(t, tc.wantReads-1, f.waits, "one wait between two reads")
			assert.Equal(t, tc.wantCancel, f.waitsToReRun())
			if tc.wantCancel {
				assert.Equal(t, 1, f.api.posts)
				assert.Empty(t, f.withheld())
				assert.Equal(t, 1, recorded, "an AGC that stops after the call still knows the cancel for its own")
				return
			}
			assert.Zero(t, f.api.posts)
			assert.Equal(t, []string{rerunWithheldReasonRunUnread}, f.withheld())
		})
	}
}

// TestAbandonedReread_ChecksAgainBeforeCancelling: what was true when the worker was lost is
// asked again once GitHub answers.
func TestAbandonedReread_ChecksAgainBeforeCancelling(t *testing.T) {
	ctx := context.Background()
	attempt2 := func(startedAfterAssignment time.Duration) func(*rereadFixture) {
		return func(f *rereadFixture) {
			f.api.run = fmt.Sprintf(`{"status":"in_progress","run_attempt":2,"run_started_at":%q}`,
				f.assigned.Add(startedAfterAssignment).UTC().Format(time.RFC3339))
		}
	}
	run := func(json string) func(*rereadFixture) { return func(f *rereadFixture) { f.api.run = json } }
	jobs := func(json string) func(*rereadFixture) { return func(f *rereadFixture) { f.api.jobs = json } }
	stuck := func(fields string) func(*rereadFixture) {
		return jobs(`{"total_count":1,"jobs":[{"id":1,"name":"stuck",` + fields + `}]}`)
	}
	create := func(pod *corev1.Pod) func(*rereadFixture) {
		return func(f *rereadFixture) { require.NoError(t, f.fc.Create(ctx, pod)) }
	}
	pending := func(jobID, runID string) *corev1.Pod {
		pod := mintedWorker(jobID, "myorg/repo-a", runID)
		pod.Status.Phase = corev1.PodPending
		return pod
	}
	leftover := evictedBeforeStart(mintedWorker("job-a", "myorg/repo-a", "111"))

	for _, tc := range []struct {
		name       string
		pods       []*corev1.Pod
		evicted    bool
		meanwhile  func(*rereadFixture)
		wantCancel bool
		wantReason string
	}{
		{name: "a job of the run is running", meanwhile: jobs(jobsHostedRunning), wantReason: rerunWithheldReasonJobRunning},
		{name: "somebody cancelled the run", meanwhile: run(`{"status":"completed","conclusion":"cancelled","run_attempt":1}`),
			wantReason: rerunWithheldReasonRunCancelled},
		{name: "the run failed", meanwhile: run(`{"status":"completed","conclusion":"failure","run_attempt":1}`)},
		{name: "GAG cancelled the run for another lost worker", wantCancel: true, meanwhile: func(f *rereadFixture) {
			require.NoError(t, f.p.recordSelfCancel(ctx, f.target, "111", 1))
			f.api.run = `{"status":"completed","conclusion":"cancelled","run_attempt":1}`
		}},

		{name: "somebody re-ran the run", meanwhile: attempt2(attemptStartSkew + time.Second)},
		{name: "the worker was lost in attempt 2", meanwhile: attempt2(-time.Minute), wantCancel: true},
		{name: "attempt 2 started within the clock skew", meanwhile: attempt2(attemptStartSkew - time.Second), wantCancel: true},
		{name: "attempt 2 has no start time", meanwhile: run(`{"status":"in_progress","run_attempt":2}`), wantReason: rerunWithheldReasonRunUnread},
		{name: "attempt 2, and the worker's creation time is not known", wantReason: rerunWithheldReasonRunUnread,
			meanwhile: func(f *rereadFixture) { attempt2(-time.Minute)(f) }},

		{name: "the job is running", meanwhile: stuck(`"status":"in_progress","runner_name":"gpu-new"`)},
		{name: "the job is starting", meanwhile: stuck(`"status":"in_progress"`)},
		{name: "the job has a runner", meanwhile: stuck(`"status":"queued","runner_name":"gpu-new"`)},
		{name: "two jobs share the job's name", wantReason: rerunWithheldReasonRunUnread,
			meanwhile: jobs(`{"total_count":2,"jobs":[{"id":1,"name":"stuck","status":"queued"},{"id":2,"name":"stuck","status":"queued"}]}`)},
		{name: "one of two jobs of the name is running", wantReason: rerunWithheldReasonJobRunning,
			meanwhile: jobs(`{"total_count":2,"jobs":[{"id":1,"name":"stuck","status":"queued"},{"id":2,"name":"stuck","status":"in_progress","runner_name":"gpu-new"}]}`)},
		{name: "the job is not listed", wantReason: rerunWithheldReasonRunUnread,
			meanwhile: jobs(`{"total_count":1,"jobs":[{"id":2,"name":"quick","status":"queued"}]}`)},

		{name: "GitHub offered the job again", meanwhile: create(pending("job-a", "111"))},
		{name: "the job's new worker started it", meanwhile: func(f *rereadFixture) {
			f.inFlight.jobs = []OrphanedWorker{inFlight("job-a", "myorg/repo-a", "111")}
			create(startedOn(mintedWorker("job-a", "myorg/repo-a", "111"), "job-a"))(f)
		}},
		{name: "the lost worker's pod is still listed", pods: []*corev1.Pod{leftover}, wantCancel: true},
		{name: "another worker started the job", meanwhile: func(f *rereadFixture) {
			f.inFlight.jobs = []OrphanedWorker{inFlight("job-a", "myorg/repo-a", "111"), inFlight("job-b", "myorg/repo-b", "222")}
			create(startedOn(mintedWorker("job-b", "myorg/repo-b", "222"), "job-a"))(f)
		}},
		{name: "a placed worker's set has an idle worker", evicted: true, meanwhile: create(pending("job-b", "222"))},
		{name: "a placed worker's set has none", evicted: true, wantCancel: true},
		{name: "an unplaced worker's set has another waiting", meanwhile: create(pending("job-b", "222")), wantCancel: true},
		{name: "a worker of the set started a job of the run", wantReason: rerunWithheldReasonJobRunning, meanwhile: func(f *rereadFixture) {
			f.inFlight.jobs = []OrphanedWorker{inFlight("job-c", "myorg/repo-a", "111")}
			create(startedOn(mintedWorker("job-c", "myorg/repo-a", "111"), "job-c"))(f)
		}},
		{name: "the set's workers cannot be listed", wantReason: rerunWithheldReasonRunUnread, meanwhile: func(f *rereadFixture) {
			f.p.APIReader = interceptor.NewClient(f.fc.(client.WithWatch), interceptor.Funcs{
				List: func(context.Context, client.WithWatch, client.ObjectList, ...client.ListOption) error {
					return errors.New("the API server did not answer")
				},
			})
		}},
		{name: "automatic re-runs were turned off", wantReason: rerunWithheldReasonRetriesDisabled,
			meanwhile: func(f *rereadFixture) { f.target.spec.MaxEvictionRetries = 0 }},
		{name: "the set was deleted", wantReason: rerunWithheldReasonRunUnread,
			meanwhile: func(f *rereadFixture) { f.deleted = true }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newRereadFixture(t, tc.meanwhile, tc.pods...)
			if tc.evicted {
				delete(f.pod.Annotations, AnnotationDeletionReason)
				evictedBeforeStart(f.pod)
				f.lostTo = abandonedDetectionEvicted
			}
			if strings.HasSuffix(tc.name, "creation time is not known") {
				f.pod.CreationTimestamp = metav1.Time{}
			}
			f.recover()

			require.Equal(t, 1, f.waits)
			assert.Equal(t, tc.wantCancel, f.api.posts == 1)
			assert.Equal(t, tc.wantCancel, f.waitsToReRun())
			if tc.wantReason == "" {
				assert.Empty(t, f.withheld())
				assert.Empty(t, f.target.events, "nothing is left for a person to do")
			} else {
				assert.Equal(t, []string{tc.wantReason}, f.withheld())
			}
		})
	}
}

// TestAbandonedReread_AFirstReadIsActedOnAsItWas: the checks after a failed read are not
// asked of a run the first read answered for.
func TestAbandonedReread_AFirstReadIsActedOnAsItWas(t *testing.T) {
	f := newRereadFixture(t, nil)
	f.api.failRuns = 0
	f.api.jobs = `{"total_count":1,"jobs":[{"id":1,"name":"stuck","status":"in_progress","runner_name":"gpu-new"}]}`
	f.recover()
	assert.Zero(t, f.api.posts)
	assert.Equal(t, []string{rerunWithheldReasonJobRunning}, f.withheld())
}

// TestAbandonedReread_DoesNotHoldTheReconcile: the caller has its channel back while the
// reads still wait.
func TestAbandonedReread_DoesNotHoldTheReconcile(t *testing.T) {
	f := newRereadFixture(t, nil)
	tick := make(chan time.Time)
	f.p.rerunRetryC = func(time.Duration) <-chan time.Time { return tick }

	done := f.p.RecoverAbandonedScaleSetWorker(context.Background(), f.inFlight, f.pod)
	select {
	case <-done:
		t.Fatal("the recovery ended before its second read")
	default:
	}
	tick <- time.Time{}
	<-done
	assert.True(t, f.waitsToReRun())
}
