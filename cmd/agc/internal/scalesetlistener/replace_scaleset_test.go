package scalesetlistener_test

import (
	"context"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/actions-gateway/github-actions-gateway/agc/internal/scalesetlistener"
	"github.com/actions-gateway/github-actions-gateway/api/v2"
	"github.com/actions-gateway/github-actions-gateway/scaleset"
	"github.com/actions-gateway/github-actions-gateway/scaleset/scalesettest"
)

// Tests for a listener whose scale set is deleted at GitHub while it is running.

// deleteScaleSet deletes the scale set as another client of the API would.
func deleteScaleSet(t *testing.T, srv *scalesettest.Server, id int) {
	t.Helper()
	require.NoError(t, newClient(t, srv).DeleteRunnerScaleSet(context.Background(), id))
}

// awaitReplacement waits for the listener to hold a session on a scale set other than
// oldID and returns that scale set's id.
func awaitReplacement(t *testing.T, srv *scalesettest.Server, oldID int) int {
	t.Helper()
	var id int
	require.Eventually(t, func() bool {
		var ok bool
		id, ok = srv.ScaleSetIDByName("linux")
		return ok && id != oldID && srv.HasActiveSession(id)
	}, 10*time.Second, 5*time.Millisecond, "the listener must open a session on a scale set registered under its name again")
	return id
}

// callCount counts the stub calls starting with prefix.
func callCount(srv *scalesettest.Server, prefix string) int {
	n := 0
	for _, c := range srv.Calls() {
		if strings.HasPrefix(c, prefix) {
			n++
		}
	}
	return n
}

// fastSessionCheck makes an idle listener notice a deleted scale set within the test.
func fastSessionCheck(c *scalesetlistener.Config) {
	c.SessionCheckInterval, c.DemandRefreshInterval = 20*time.Millisecond, 20*time.Millisecond
}

func withSink(sink *statusSink) func(*scalesetlistener.Config) {
	return func(c *scalesetlistener.Config) { c.Conditions, c.Events = sink, sink }
}

func TestListener_RecreatesAMissingScaleSet(t *testing.T) {
	srv := newQuickPollServer(t)
	sink := &statusSink{}
	prov := &recordingProvisioner{srv: srv}
	prov.setCompleteErr(true)
	stop, oldID := startStoppableListener(t, srv, prov, newCountingMetrics(), withSink(sink), fastSessionCheck)

	deleteScaleSet(t, srv, oldID)
	newID := awaitReplacement(t, srv, oldID)

	job := srv.Enqueue(newID)
	require.Eventually(t, func() bool { return len(prov.jobs()) == 1 }, 10*time.Second, 5*time.Millisecond,
		"a job queued after the delete must reach a worker")
	assert.Equal(t, job.JobID, prov.jobs()[0].JobID)
	assert.Equal(t, 1, sink.eventCount("ScaleSetReplaced"))

	stop()
	assert.False(t, srv.HasActiveSession(newID), "the stop must close the session on the replacement, not on the deleted scale set")
}

func TestListener_AdoptsAScaleSetRecreatedByAnotherClient(t *testing.T) {
	srv := newQuickPollServer(t)
	l, oldID := startListener(t, srv, fixedCapacity(1), &recordingProvisioner{srv: srv}, newCountingMetrics(), fastSessionCheck)

	// Rejected credentials keep the listener from creating one of its own first.
	srv.FailSessionCreate(true)
	deleteScaleSet(t, srv, oldID)
	adopted := srv.AddScaleSet("linux", 1)
	created := callCount(srv, "create-scaleset")
	srv.FailSessionCreate(false)

	assert.Equal(t, adopted, awaitReplacement(t, srv, oldID))
	assert.Equal(t, adopted, l.Status().ScaleSetID, "the published id must follow the scale set being served")
	assert.Equal(t, created, callCount(srv, "create-scaleset"))
}

// rewriteStatus answers a request matching method and path fragment with to wherever the
// server answered from.
type rewriteStatus struct {
	next         http.RoundTripper
	method, path string
	from, to     int
}

func (r rewriteStatus) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := r.next.RoundTrip(req)
	if err == nil && resp.StatusCode == r.from && req.Method == r.method && strings.Contains(req.URL.Path, r.path) {
		resp.StatusCode = r.to
	}
	return resp, err
}

// newRewritingClient is newClient with each rewrite applied to every answer.
func newRewritingClient(t *testing.T, srv *scalesettest.Server, rewrites ...rewriteStatus) *scaleset.Client {
	t.Helper()
	return newClientVia(t, srv, func(next http.RoundTripper) http.RoundTripper {
		for _, r := range rewrites {
			r.next = next
			next = r
		}
		return next
	})
}

// newClientVia is newClient with its transport wrapped.
func newClientVia(t *testing.T, srv *scalesettest.Server, wrap func(http.RoundTripper) http.RoundTripper) *scaleset.Client {
	t.Helper()
	hc := *srv.HTTPClient()
	if hc.Transport == nil {
		hc.Transport = http.DefaultTransport
	}
	hc.Transport = wrap(hc.Transport)
	client, err := scaleset.New(scaleset.Config{
		TokenProvider: stubTokenProvider("install-token"),
		ConfigURL:     "https://github.com/acme",
		APIBase:       srv.URL,
		HTTPClient:    &hc,
		PollClient:    &hc,
	})
	require.NoError(t, err)
	return client
}

// Each path to the discovery works without the others: the idle refresh at either
// capacity, and the refresh that follows a refused poll. The session create need not
// answer 404 either, since GHES is unmeasured.
func TestListener_RecreatesAMissingScaleSetByEachPath(t *testing.T) {
	refusedPoll := rewriteStatus{method: http.MethodGet, path: "/message", from: http.StatusAccepted, to: http.StatusUnauthorized}
	createAnswers400 := rewriteStatus{method: http.MethodPost, path: "/sessions", from: http.StatusNotFound, to: http.StatusBadRequest}
	for _, tc := range []struct {
		name            string
		capacity        int
		session, demand time.Duration
		rewrite         rewriteStatus
	}{
		{"idle with a free slot", 1, 20 * time.Millisecond, time.Hour, rewriteStatus{}},
		{"idle with no free slot", 0, time.Hour, 20 * time.Millisecond, rewriteStatus{}},
		{"the poll answers 401", 1, time.Hour, time.Hour, refusedPoll},
		{"the session create answers 400", 1, 20 * time.Millisecond, time.Hour, createAnswers400},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := newQuickPollServer(t)
			client := newRewritingClient(t, srv, tc.rewrite)
			_, oldID := startListener(t, srv, fixedCapacity(tc.capacity), &recordingProvisioner{srv: srv}, newCountingMetrics(),
				func(c *scalesetlistener.Config) {
					c.Client, c.SessionCheckInterval, c.DemandRefreshInterval = client, tc.session, tc.demand
				})

			deleteScaleSet(t, srv, oldID)
			awaitReplacement(t, srv, oldID)
		})
	}
}

// failFirstLookup answers the first lookup by name after armed is set with a 503.
type failFirstLookup struct {
	next  http.RoundTripper
	armed *atomic.Bool
}

func (f failFirstLookup) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := f.next.RoundTrip(req)
	if err == nil && req.Method == http.MethodGet && strings.HasSuffix(req.URL.Path, "/runnerscalesets") && f.armed.CompareAndSwap(true, false) {
		resp.StatusCode = http.StatusServiceUnavailable
	}
	return resp, err
}

// A failed step is retried at once: the deleted queue answers a poll with a 202, which
// would count as healthy and put the retry off to the next idle refresh.
func TestListener_AFailedReplacementIsRetriedWithoutPolling(t *testing.T) {
	for name, lookupFails := range map[string]bool{"one failed lookup": true, "rejected credentials": false} {
		t.Run(name, func(t *testing.T) {
			srv := newQuickPollServer(t)
			sink := &statusSink{}
			var armed atomic.Bool
			client := newClientVia(t, srv, func(next http.RoundTripper) http.RoundTripper {
				return failFirstLookup{next: next, armed: &armed}
			})
			_, oldID := startListener(t, srv, fixedCapacity(1), &recordingProvisioner{srv: srv}, newCountingMetrics(),
				withSink(sink), fastSessionCheck, func(c *scalesetlistener.Config) { c.Client = client })

			createOld := fmt.Sprintf("create-session id=%d", oldID)
			armed.Store(lookupFails)
			srv.FailSessionCreate(!lookupFails)
			deleteScaleSet(t, srv, oldID)
			if !lookupFails {
				require.Eventually(t, func() bool { return callCount(srv, createOld) >= 4 }, 10*time.Second, 5*time.Millisecond)
				assert.True(t, sink.lastIs(v2.ConditionDegraded, metav1.ConditionTrue, v2.ReasonSessionUnauthorized))
				srv.FailSessionCreate(false)
			}
			awaitReplacement(t, srv, oldID)

			var retrying []string
			creates := 0
			for _, c := range srv.Calls() {
				if strings.HasPrefix(c, createOld) {
					creates++
				}
				if creates > 1 { // the first opened the listener's session
					retrying = append(retrying, c)
				}
			}
			require.GreaterOrEqual(t, creates, 3, "a failed attempt and its retry")
			for _, c := range retrying {
				assert.False(t, strings.HasPrefix(c, fmt.Sprintf("poll id=%d ", oldID)), "polled the deleted queue between attempts: %v", retrying)
			}
		})
	}
}

// A 400 that does not name an expired session says nothing about the scale set, on the
// idle refresh or after a refused poll.
func TestListener_AnotherBadRequestNeverReopensTheSession(t *testing.T) {
	refresh400 := rewriteStatus{method: http.MethodPatch, path: "/sessions/", from: http.StatusOK, to: http.StatusBadRequest}
	poll401 := rewriteStatus{method: http.MethodGet, path: "/message", from: http.StatusAccepted, to: http.StatusUnauthorized}
	for name, rewrites := range map[string][]rewriteStatus{
		"idle refresh":         {refresh400},
		"after a refused poll": {refresh400, poll401},
	} {
		t.Run(name, func(t *testing.T) {
			srv := newQuickPollServer(t)
			client := newRewritingClient(t, srv, rewrites...)
			l, ssID := startListener(t, srv, fixedCapacity(1), &recordingProvisioner{srv: srv}, newCountingMetrics(),
				fastSessionCheck, func(c *scalesetlistener.Config) { c.Client = client })

			require.Eventually(t, func() bool { return srv.RefreshSessionCalls() >= 3 }, 10*time.Second, 5*time.Millisecond)
			assert.Equal(t, 1, callCount(srv, "create-session"))
			assert.Equal(t, 1, callCount(srv, "create-scaleset"))
			assert.Equal(t, ssID, l.Status().ScaleSetID)
		})
	}
}

// A 409 says the scale set exists and another client holds its session.
func TestListener_ASessionConflictNeverReplacesTheScaleSet(t *testing.T) {
	srv := newQuickPollServer(t)
	l, ssID := startListener(t, srv, fixedCapacity(1), &recordingProvisioner{srv: srv}, newCountingMetrics())
	other := newClient(t, srv)
	ctx := context.Background()

	srv.FailSessionCreate(true)
	srv.DropSession(ssID)
	lookups, creates := callCount(srv, "get-scaleset name="), callCount(srv, "create-scaleset")
	require.Equal(t, 1, lookups, "the start's own lookup is the control that this counts lookups")
	// The other client races the listener for the freed session until it wins one.
	var sess *scaleset.RunnerScaleSetSession
	require.Eventually(t, func() bool {
		srv.DropSession(ssID)
		srv.FailSessionCreate(false)
		var err error
		sess, err = other.CreateSession(ctx, ssID, "someone-else")
		return err == nil
	}, 5*time.Second, time.Millisecond)

	attempts := callCount(srv, "create-session")
	require.Eventually(t, func() bool { return callCount(srv, "create-session") >= attempts+3 }, 5*time.Second, 5*time.Millisecond,
		"the listener must keep retrying the session")
	assert.Equal(t, lookups, callCount(srv, "get-scaleset name="))
	assert.Equal(t, creates, callCount(srv, "create-scaleset"))
	assert.Equal(t, ssID, l.Status().ScaleSetID)

	require.NoError(t, other.DeleteSession(ctx, ssID, sess.SessionID))
	require.Eventually(t, func() bool { return srv.HasActiveSession(ssID) }, 5*time.Second, 5*time.Millisecond)
}

// GitHub hands a job that outlived its scale set to the next one under a new job ID, so
// the old hold describes the same job a second time.
func TestListener_ReplacementDropsJobsHeldForTheOldScaleSet(t *testing.T) {
	srv := newQuickPollServer(t)
	sink := &statusSink{}
	m := newCountingMetrics()
	prov := &recordingProvisioner{srv: srv}
	prov.setCompleteErr(true)
	_, oldID := startStoppableListener(t, srv, prov, m, withSink(sink), fastDeferredRetry, fastSessionCheck)
	heldID := stallJob(t, srv, oldID, m, 1)

	deleteScaleSet(t, srv, oldID)
	awaitReplacement(t, srv, oldID)

	require.Eventually(t, func() bool { return len(prov.jobs()) == 1 }, 10*time.Second, 5*time.Millisecond,
		"the job must reach a worker under its new job ID")
	assert.Zero(t, m.deferredCount(), "the hold under the old job ID must be gone")
	assert.True(t, sink.lastIs(v2.ConditionJobProvisionStalled, metav1.ConditionFalse, v2.ReasonJobsProvisioning))

	// With its names free, a hold still in place would now build the second worker.
	srv.ClearJITConfigConflicts()
	require.Never(t, func() bool { return len(prov.jobs()) != 1 }, 300*time.Millisecond, 10*time.Millisecond)
	assert.NotEqual(t, heldID, prov.jobs()[0].JobID)
}

func TestListener_ReplacementNeverDeletesByAnOldMessageID(t *testing.T) {
	srv := newQuickPollServer(t)
	srv.FailDeleteMessage(http.StatusInternalServerError)
	prov := &recordingProvisioner{srv: srv}
	l, oldID := startListener(t, srv, fixedCapacity(1), prov, newCountingMetrics(), fastSessionCheck)
	srv.Enqueue(oldID)
	require.Eventually(t, func() bool {
		return callCount(srv, fmt.Sprintf("delete-message id=%d ", oldID)) > 0
	}, 10*time.Second, 5*time.Millisecond, "a refused delete must be left owing")

	deleteScaleSet(t, srv, oldID)
	newID := awaitReplacement(t, srv, oldID)
	polls := callCount(srv, fmt.Sprintf("poll id=%d ", newID))
	require.Eventually(t, func() bool {
		return callCount(srv, fmt.Sprintf("poll id=%d ", newID)) >= polls+2
	}, 10*time.Second, 5*time.Millisecond, "a whole poll cycle must have passed, flush included")

	assert.Zero(t, l.PendingMessageCount())
	assert.Zero(t, callCount(srv, fmt.Sprintf("delete-message id=%d ", newID)),
		"a message ID from the old queue must not be deleted from the new one")
}

func TestListener_ReplacementKeepsOnlyStartedJobsInFlight(t *testing.T) {
	srv := newQuickPollServer(t)
	store := &fakeGuardStore{}
	prov := &recordingProvisioner{srv: srv}
	prov.setCompleteErr(true)
	l, oldID := startListener(t, srv, fixedCapacity(5), prov, newCountingMetrics(), withGuards(store), fastSessionCheck,
		func(c *scalesetlistener.Config) {
			c.Started = func(context.Context, scalesetlistener.Job) error { return nil }
		})
	started, waiting := srv.Enqueue(oldID), srv.Enqueue(oldID)
	require.Eventually(t, func() bool { return len(prov.jobs()) == 2 }, 10*time.Second, 5*time.Millisecond)
	require.True(t, srv.StartAssignedJob(oldID, started.JobID, "linux-"+started.JobID))
	require.Eventually(t, func() bool {
		for _, j := range store.saved().InFlight {
			if j.JobID == started.JobID && j.Started {
				return true
			}
		}
		return false
	}, 10*time.Second, 5*time.Millisecond)

	deleteScaleSet(t, srv, oldID)
	awaitReplacement(t, srv, oldID)
	require.Eventually(t, func() bool { return len(store.saved().InFlight) == 2 && len(prov.jobs()) == 3 },
		10*time.Second, 5*time.Millisecond, "the started job's record and the redelivered job's")

	runs := map[string]string{}
	for _, j := range store.saved().InFlight {
		runs[j.JobID] = j.RunID
	}
	assert.Equal(t, strconv.FormatInt(started.WorkflowRunID, 10), runs[started.JobID])
	assert.NotContains(t, runs, waiting.JobID, "a job GitHub re-issued under a new ID must not keep its old record")
	provisioned, _, _ := l.GuardedJobIDs()
	assert.NotContains(t, provisioned, waiting.JobID)
}

// Nothing else saves when the job is not delivered again, and a restarted AGC would read
// the record as a lost worker.
func TestListener_ReplacementForgetsAnUnstartedJobInTheStoreToo(t *testing.T) {
	srv := newQuickPollServer(t)
	store := &fakeGuardStore{}
	prov := &recordingProvisioner{srv: srv}
	prov.setCompleteErr(true)
	var room atomic.Int64
	room.Store(1)
	_, oldID := startListener(t, srv, func(context.Context) int { return int(room.Load()) }, prov,
		newCountingMetrics(), withGuards(store), fastSessionCheck)
	srv.Enqueue(oldID)
	require.Eventually(t, func() bool { return len(store.saved().InFlight) == 1 }, 10*time.Second, 5*time.Millisecond)

	room.Store(0) // so the job is not delivered from the new queue
	deleteScaleSet(t, srv, oldID)
	awaitReplacement(t, srv, oldID)
	require.Eventually(t, func() bool { return len(store.saved().InFlight) == 0 }, 10*time.Second, 5*time.Millisecond)
	assert.Len(t, prov.jobs(), 1)
}

// A guard is exempt from the drained-queue sweep while its message may still be queued,
// which ends with the queue.
func TestListener_ReplacementReleasesRetainedGuards(t *testing.T) {
	srv := newQuickPollServer(t)
	srv.FailDeleteMessage(http.StatusNotFound)
	l, oldID := startListener(t, srv, fixedCapacity(1), &recordingProvisioner{srv: srv}, newCountingMetrics(), fastSessionCheck)
	job := srv.Enqueue(oldID)
	completed := func() []string {
		_, ids, _ := l.GuardedJobIDs()
		return ids
	}
	require.Eventually(t, func() bool {
		return l.PendingMessageCount() == 0 && callCount(srv, fmt.Sprintf("delete-message id=%d ", oldID)) >= 2
	}, 10*time.Second, 5*time.Millisecond, "both messages must have been acked by a delete that removed nothing")
	require.Equal(t, []string{job.JobID}, completed())

	deleteScaleSet(t, srv, oldID)
	awaitReplacement(t, srv, oldID)
	require.Eventually(t, func() bool { return len(completed()) == 0 }, 10*time.Second, 5*time.Millisecond)
}
