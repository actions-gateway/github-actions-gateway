// The protocol model's own tests. They drive it through scalesettest's httptest
// wrapper — the transport is not what they are about, and an external test package
// may import a package that imports the one under test.
package scalesetstub_test

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/actions-gateway/github-actions-gateway/scaleset"
	"github.com/actions-gateway/github-actions-gateway/scaleset/scalesettest"
	"go.uber.org/goleak"
)

func TestMain(m *testing.M) {
	goleak.VerifyTestMain(m)
}

type provider struct{}

func (provider) Token(context.Context) (string, error) { return "install-token", nil }

func newClient(t *testing.T, srv *scalesettest.Server) *scaleset.Client {
	t.Helper()
	c, err := scaleset.New(scaleset.Config{
		TokenProvider: provider{},
		ConfigURL:     "https://github.com/test-org",
		APIBase:       srv.URL,
		HTTPClient:    srv.HTTPClient(),
		PollClient:    srv.HTTPClient(),
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return c
}

// TestServer_RecordsCallOrder confirms the stub records its call log so client
// tests can assert orchestration order.
func TestServer_RecordsCallOrder(t *testing.T) {
	srv := scalesettest.New()
	defer srv.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	c := newClient(t, srv)

	if err := c.Connect(ctx); err != nil {
		t.Fatalf("Connect: %v", err)
	}
	ss, err := c.CreateRunnerScaleSet(ctx, scaleset.RunnerScaleSet{Name: "s", RunnerGroupID: 7})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if _, err := c.CreateSession(ctx, ss.ID, "owner"); err != nil {
		t.Fatalf("CreateSession: %v", err)
	}

	calls := srv.Calls()
	// The bootstrap always precedes the Actions Service calls.
	idx := func(want string) int {
		for i, c := range calls {
			if c == want {
				return i
			}
		}
		return -1
	}
	const created = "create-scaleset name=s group=7"
	if idx("runner-registration") < 0 || idx(created) < 0 {
		t.Fatalf("expected bootstrap + create in call log: %v", calls)
	}
	if idx("runner-registration") > idx(created) {
		t.Errorf("bootstrap must precede create-scaleset: %v", calls)
	}
}

// TestServer_DropSessionReplaysUnackedMessage confirms DropSession clears the session
// server-side (so the next poll 404s) while the queue log persists, so a re-created
// session replays the unacked message — the recovery path the scale-set listener uses
// on a session drop. AssignedJobCount reports the server-authoritative assigned count.
func TestServer_DropSessionReplaysUnackedMessage(t *testing.T) {
	srv := scalesettest.New()
	defer srv.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	c := newClient(t, srv)

	if err := c.Connect(ctx); err != nil {
		t.Fatalf("Connect: %v", err)
	}
	ss, err := c.CreateRunnerScaleSet(ctx, scaleset.RunnerScaleSet{Name: "s", RunnerGroupID: 7})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	sess, err := c.CreateSession(ctx, ss.ID, "owner")
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	srv.EnqueueJob(ss.ID)

	// Assign the job (capacity 1) but do NOT ack it.
	msg, err := c.GetMessage(ctx, sess, 1, 0)
	if err != nil || msg == nil {
		t.Fatalf("GetMessage = %v, %v", msg, err)
	}
	if got := srv.AssignedJobCount(ss.ID); got != 1 {
		t.Fatalf("AssignedJobCount = %d, want 1", got)
	}

	// Drop the session server-side; the next poll on the stale session must 404.
	srv.DropSession(ss.ID)
	if _, err := c.GetMessage(ctx, sess, 1, msg.MessageID); err == nil {
		t.Fatalf("poll on a dropped session must error")
	}

	// A re-created session replays the unacked message from the queue head.
	fresh, err := c.CreateSession(ctx, ss.ID, "owner")
	if err != nil {
		t.Fatalf("re-CreateSession: %v", err)
	}
	replay, err := c.GetMessage(ctx, fresh, 1, 0)
	if err != nil || replay == nil {
		t.Fatalf("unacked message must replay to a fresh session, got %v, %v", replay, err)
	}
	if replay.MessageID != msg.MessageID {
		t.Errorf("replayed messageId = %d, want %d", replay.MessageID, msg.MessageID)
	}
}

// TestServer_AckStopsReplay confirms deleting (acking) a message prevents its
// replay to a re-created session, complementing the client-side replay test.
func TestServer_AckStopsReplay(t *testing.T) {
	srv := scalesettest.New()
	defer srv.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	c := newClient(t, srv)

	if err := c.Connect(ctx); err != nil {
		t.Fatalf("Connect: %v", err)
	}
	ss, err := c.CreateRunnerScaleSet(ctx, scaleset.RunnerScaleSet{Name: "s", RunnerGroupID: 7})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	sess, err := c.CreateSession(ctx, ss.ID, "owner")
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	srv.EnqueueJob(ss.ID)

	msg, err := c.GetMessage(ctx, sess, 1, 0)
	if err != nil || msg == nil {
		t.Fatalf("GetMessage = %v, %v", msg, err)
	}
	// Ack it, then re-create the session and confirm no replay. The delete must be
	// one the wire performed — an already-gone report would prune nothing, so the
	// no-replay assertion below would be measuring something else.
	if deleted, err := c.DeleteMessage(ctx, sess, msg.MessageID); err != nil || !deleted {
		t.Fatalf("DeleteMessage = %t, %v; want true, nil", deleted, err)
	}
	if err := c.DeleteSession(ctx, ss.ID, sess.SessionID); err != nil {
		t.Fatalf("DeleteSession: %v", err)
	}
	fresh, err := c.CreateSession(ctx, ss.ID, "owner")
	if err != nil {
		t.Fatalf("re-CreateSession: %v", err)
	}
	// The replay poll finds an empty queue, which is the point — skip the long-poll
	// window rather than waiting it out for a 202.
	srv.SetPollTimeout(0)
	replay, err := c.GetMessage(ctx, fresh, 1, 0)
	if err != nil {
		t.Fatalf("replay GetMessage: %v", err)
	}
	if replay != nil {
		t.Errorf("acked message must not replay, got messageId %d", replay.MessageID)
	}
}

// TestServer_PollHoldsEmptyQueueUntilDeadline is the poll-window contract: a poll
// with nothing to deliver is held for the poll window before answering 202, rather
// than returning instantly and letting a looping client spin at thousands of
// requests per second.
func TestServer_PollHoldsEmptyQueueUntilDeadline(t *testing.T) {
	srv := scalesettest.New()
	defer srv.Close()
	const window = 200 * time.Millisecond
	srv.SetPollTimeout(window)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	c := newClient(t, srv)
	_, sess := setupSession(t, ctx, c)

	start := time.Now()
	msg, err := c.GetMessage(ctx, sess, 1, 0)
	elapsed := time.Since(start)
	if err != nil || msg != nil {
		t.Fatalf("empty-queue GetMessage = %v, %v; want nil, nil (202)", msg, err)
	}
	// Allow for timer coarseness on a loaded box, but the poll must have actually blocked.
	if elapsed < window/2 {
		t.Errorf("empty poll returned after %v, want it held ~%v — the stub is not long-polling", elapsed, window)
	}
}

// TestServer_PollWakesOnEnqueue proves the long poll does not cost latency: a poll parked
// on an empty queue returns as soon as a job is enqueued, well inside the poll window.
// This is what keeps the suite fast while the window itself stays long enough to stop a
// listener hot-looping.
func TestServer_PollWakesOnEnqueue(t *testing.T) {
	srv := scalesettest.New()
	defer srv.Close()
	srv.SetPollTimeout(30 * time.Second) // far longer than the test may take

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	c := newClient(t, srv)
	ss, sess := setupSession(t, ctx, c)

	type result struct {
		msg     *scaleset.RunnerScaleSetMessage
		err     error
		elapsed time.Duration
	}
	res := make(chan result, 1)
	start := time.Now()
	go func() {
		msg, err := c.GetMessage(ctx, sess, 1, 0)
		res <- result{msg, err, time.Since(start)}
	}()

	// Let the poll park, then land a job on the queue.
	time.Sleep(50 * time.Millisecond)
	srv.EnqueueJob(ss.ID)

	select {
	case r := <-res:
		if r.err != nil || r.msg == nil {
			t.Fatalf("parked GetMessage = %v, %v; want the enqueued job", r.msg, r.err)
		}
		if r.elapsed > 5*time.Second {
			t.Errorf("parked poll took %v to see the enqueued job; want a prompt wake", r.elapsed)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("a poll parked on an empty queue never woke for the enqueued job")
	}
}

// TestServer_CloseReleasesParkedPoll confirms Close does not hang behind a long poll:
// httptest.Server.Close waits for outstanding requests, so the stub must release its
// parked polls first.
func TestServer_CloseReleasesParkedPoll(t *testing.T) {
	srv := scalesettest.New()
	srv.SetPollTimeout(time.Hour) // only Close can end this poll

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	c := newClient(t, srv)
	_, sess := setupSession(t, ctx, c)

	polling := make(chan struct{})
	go func() {
		defer close(polling)
		_, _ = c.GetMessage(ctx, sess, 1, 0)
	}()
	time.Sleep(50 * time.Millisecond) // let the poll park

	closed := make(chan struct{})
	go func() {
		defer close(closed)
		srv.Close()
	}()
	select {
	case <-closed:
	case <-time.After(5 * time.Second):
		t.Fatal("Close hung behind a parked long poll")
	}
	<-polling
}

// TestServer_CancelRunCompletesItsJobs covers the REST run-cancel route: cancelling
// a run drives its assigned jobs terminal and queues their JobCompleted, which is
// how the retention probe produces a completion with no runner in play.
func TestServer_CancelRunCompletesItsJobs(t *testing.T) {
	srv := scalesettest.New()
	defer srv.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	c := newClient(t, srv)
	ss, sess := setupSession(t, ctx, c)
	srv.EnqueueJob(ss.ID)

	// Assign the job so the cancel has something to terminate, and read the run
	// identity the cancel route is addressed by off the assignment itself.
	msg, err := c.GetMessage(ctx, sess, 1, 0)
	if err != nil || msg == nil {
		t.Fatalf("GetMessage = %v, %v", msg, err)
	}
	jobs, err := msg.Jobs()
	if err != nil {
		t.Fatalf("Jobs: %v", err)
	}
	assigned := scaleset.AssignedJobs(jobs)
	if len(assigned) != 1 {
		t.Fatalf("assigned = %d, want 1", len(assigned))
	}
	owner, repo, runID, ok := assigned[0].RunIdentity()
	if !ok {
		t.Fatalf("assignment carries no run identity: %+v", assigned[0])
	}

	if status := cancelRun(t, srv, owner, repo, runID); status != http.StatusAccepted {
		t.Fatalf("cancel status = %d, want %d", status, http.StatusAccepted)
	}
	if got := srv.AssignedJobCount(ss.ID); got != 0 {
		t.Errorf("AssignedJobCount after cancel = %d, want 0", got)
	}

	completed, err := c.GetMessage(ctx, sess, 1, msg.MessageID)
	if err != nil || completed == nil {
		t.Fatalf("JobCompleted must follow a cancel, got %v, %v", completed, err)
	}
	entries, err := completed.Jobs()
	if err != nil {
		t.Fatalf("Jobs: %v", err)
	}
	if len(entries) != 1 || entries[0].MessageType != scaleset.MessageTypeJobCompleted ||
		entries[0].JobID != assigned[0].JobID || entries[0].Result != "canceled" {
		t.Errorf("unexpected completion message: %+v", entries)
	}

	// A run with nothing left to cancel answers 409, matching the real API for an
	// already-terminal run — the case the probe treats as success.
	if status := cancelRun(t, srv, owner, repo, runID); status != http.StatusConflict {
		t.Errorf("second cancel status = %d, want %d", status, http.StatusConflict)
	}
}

// TestServer_DeletedScaleSetLeavesItsJobsToTheNextOfItsName covers what a client that
// re-registers a deleted scale set is owed: the same run under a new job ID, and only on
// a scale set of the same name.
func TestServer_DeletedScaleSetLeavesItsJobsToTheNextOfItsName(t *testing.T) {
	srv := scalesettest.New()
	defer srv.Close()
	srv.SetPollTimeout(0)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	c := newClient(t, srv)
	ss, _ := setupSession(t, ctx, c)
	job := srv.Enqueue(ss.ID)
	if err := c.DeleteRunnerScaleSet(ctx, ss.ID); err != nil {
		t.Fatalf("DeleteRunnerScaleSet: %v", err)
	}

	assignedTo := func(name string) []scaleset.JobMessage {
		sess, err := c.CreateSession(ctx, srv.AddScaleSet(name, 1), "owner")
		if err != nil {
			t.Fatalf("CreateSession on %s: %v", name, err)
		}
		msg, err := c.GetMessage(ctx, sess, 1, 0)
		if err != nil {
			t.Fatalf("GetMessage on %s: %v", name, err)
		}
		if msg == nil {
			return nil
		}
		jobs, err := msg.Jobs()
		if err != nil {
			t.Fatalf("Jobs: %v", err)
		}
		return scaleset.AssignedJobs(jobs)
	}
	if got := assignedTo(ss.Name + "-other"); len(got) != 0 {
		t.Errorf("a scale set of another name received %+v", got)
	}
	got := assignedTo(ss.Name)
	if len(got) != 1 || got[0].WorkflowRunID != job.WorkflowRunID || got[0].JobID == job.JobID {
		t.Errorf("assigned = %+v, want run %d under a job ID other than %s", got, job.WorkflowRunID, job.JobID)
	}
}

// TestServer_DeletedScaleSetKeepsAnsweringItsSessionsPoll pins what github.com answers
// for a scale set deleted with its session open and a job running on it (measured
// 2026-12-27).
func TestServer_DeletedScaleSetKeepsAnsweringItsSessionsPoll(t *testing.T) {
	srv := scalesettest.New()
	defer srv.Close()
	srv.SetPollTimeout(0)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	c := newClient(t, srv)
	ss, sess := setupSession(t, ctx, c)
	job := srv.Enqueue(ss.ID)
	if _, err := c.GetMessage(ctx, sess, 1, 0); err != nil {
		t.Fatalf("GetMessage: %v", err)
	}
	if !srv.StartAssignedJob(ss.ID, job.JobID, "runner") {
		t.Fatal("the job did not start")
	}
	for range 2 {
		if err := c.DeleteRunnerScaleSet(ctx, ss.ID); err != nil {
			t.Fatalf("DeleteRunnerScaleSet: %v", err)
		}
	}

	cursor, messages := int64(0), 0
	for {
		msg, err := c.GetMessage(ctx, sess, 1, cursor)
		if err != nil {
			t.Fatalf("poll after the delete: %v", err)
		}
		if msg == nil {
			break
		}
		cursor, messages = msg.MessageID, messages+1
	}
	if messages != 2 {
		t.Errorf("%d messages after the delete, want the assignment and the start", messages)
	}
	var gone *scaleset.NotFoundError
	if err := c.RefreshSession(ctx, ss.ID, sess); !errors.As(err, &gone) || gone.StatusCode != http.StatusBadRequest {
		t.Errorf("RefreshSession = %v, want a session-gone 400", err)
	}
	if err := c.DeleteSession(ctx, ss.ID, sess.SessionID); !errors.As(err, &gone) || gone.StatusCode != http.StatusBadRequest {
		t.Errorf("DeleteSession = %v, want a session-gone 400", err)
	}
	if _, err := c.CreateSession(ctx, ss.ID, "owner"); !errors.As(err, &gone) || gone.StatusCode != http.StatusNotFound {
		t.Errorf("CreateSession = %v, want 404", err)
	}

	next, err := c.CreateSession(ctx, srv.AddScaleSet(ss.Name, 1), "owner")
	if err != nil {
		t.Fatalf("CreateSession on the successor: %v", err)
	}
	if msg, err := c.GetMessage(ctx, next, 1, 0); err != nil || msg != nil {
		t.Errorf("the successor was handed the running job: %+v, %v", msg, err)
	}
}

// TestServer_SessionCallsAreScopedToTheirSession keeps one client from refreshing or
// deleting the session another holds on the same scale set.
func TestServer_SessionCallsAreScopedToTheirSession(t *testing.T) {
	srv := scalesettest.New()
	defer srv.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	c := newClient(t, srv)
	ss, stale := setupSession(t, ctx, c)
	srv.DropSession(ss.ID)
	if _, err := c.CreateSession(ctx, ss.ID, "someone-else"); err != nil {
		t.Fatalf("CreateSession: %v", err)
	}

	staleID := stale.SessionID
	var gone *scaleset.NotFoundError
	if err := c.RefreshSession(ctx, ss.ID, stale); !errors.As(err, &gone) {
		t.Errorf("RefreshSession on a replaced session = %v, want NotFoundError", err)
	}
	if err := c.DeleteSession(ctx, ss.ID, staleID); err != nil {
		t.Errorf("DeleteSession: %v", err)
	}
	if !srv.HasActiveSession(ss.ID) {
		t.Error("deleting a replaced session closed the live one")
	}
}

// cancelRun issues the REST run-cancel call against the stub and returns its status.
func cancelRun(t *testing.T, srv *scalesettest.Server, owner, repo, runID string) int {
	t.Helper()
	u := srv.URL + "/repos/" + owner + "/" + repo + "/actions/runs/" + runID + "/cancel"
	req, err := http.NewRequest(http.MethodPost, u, nil)
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	resp, err := srv.HTTPClient().Do(req)
	if err != nil {
		t.Fatalf("cancel: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	return resp.StatusCode
}

// setupSession registers a scale set on the stub and opens its message-queue session.
func setupSession(t *testing.T, ctx context.Context, c *scaleset.Client) (scaleset.RunnerScaleSet, *scaleset.RunnerScaleSetSession) {
	t.Helper()
	if err := c.Connect(ctx); err != nil {
		t.Fatalf("Connect: %v", err)
	}
	ss, err := c.CreateRunnerScaleSet(ctx, scaleset.RunnerScaleSet{Name: "s", RunnerGroupID: 7})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	sess, err := c.CreateSession(ctx, ss.ID, "owner")
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	return *ss, sess
}
