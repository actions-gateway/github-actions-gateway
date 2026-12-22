package main

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/actions-gateway/github-actions-gateway/scaleset"
	"github.com/actions-gateway/github-actions-gateway/scaleset/scalesetstub"
	"github.com/actions-gateway/github-actions-gateway/scaleset/scalesettest"
)

// slotOnCancel is what GitHub does to the target's assignment when it is force-cancelled.
type slotOnCancel int

const (
	cancelFrees    slotOnCancel = iota // ends the assignment
	cancelHolds                        // leaves it in place
	cancelReissues                     // ends it and re-offers the run under a new job ID
)

// slotWorld drives the stub's job model through E3: three queued fixture jobs, the
// control completed once its JIT config is written, and a REST double whose
// force-cancel applies onCancel to the target.
type slotWorld struct {
	t        *testing.T
	srv      *scalesettest.Server
	onCancel slotOnCancel
	ssID     int
	jobs     []scalesetstub.Job
	ready    chan struct{}

	mu        sync.Mutex
	cancelled []int64
}

func (w *slotWorld) serveREST() *httptest.Server {
	srv := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, req *http.Request) {
		switch {
		case req.Method == http.MethodPost && strings.HasSuffix(req.URL.Path, "/force-cancel"):
			parts := strings.Split(req.URL.Path, "/")
			runID, _ := strconv.ParseInt(parts[len(parts)-2], 10, 64)
			w.mu.Lock()
			w.cancelled = append(w.cancelled, runID)
			w.mu.Unlock()
			w.applyCancel(runID)
			rw.WriteHeader(http.StatusAccepted)
		case req.Method == http.MethodGet && strings.Contains(req.URL.Path, "/actions/workflows/"):
			// The third job waits unless the cancel ended the target's assignment.
			queued := 0
			if w.onCancel == cancelHolds {
				queued = 1
			}
			_, _ = fmt.Fprintf(rw, `{"total_count":%d}`, queued)
		default:
			http.NotFound(rw, req)
		}
	}))
	w.t.Cleanup(srv.Close)
	return srv
}

func (w *slotWorld) applyCancel(runID int64) {
	<-w.ready
	target := w.jobs[1]
	if runID != target.WorkflowRunID {
		w.srv.CompleteAssignedJob(w.ssID, w.jobs[len(w.jobs)-1].JobID, "canceled")
		return
	}
	switch w.onCancel {
	case cancelFrees:
		w.srv.CompleteAssignedJob(w.ssID, target.JobID, "canceled")
	case cancelReissues:
		w.srv.ReissueJob(w.ssID, target.JobID, "canceled")
	}
}

func (w *slotWorld) cancels() []int64 {
	w.mu.Lock()
	defer w.mu.Unlock()
	return append([]int64(nil), w.cancelled...)
}

// runSlotWorld runs the probe with E3 on against the job model and returns its log.
func runSlotWorld(t *testing.T, onCancel slotOnCancel, bound time.Duration, jobs int) (string, *slotWorld) {
	t.Helper()
	srv := newScalesetStub(t)
	w := &slotWorld{t: t, srv: srv, onCancel: onCancel, ready: make(chan struct{})}
	rest := w.serveREST()
	controlFile := filepath.Join(t.TempDir(), "control.jitconfig")

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	go func() {
		for ctx.Err() == nil {
			if id, ok := srv.ScaleSetIDByName("gag-probe-scaleset"); ok {
				w.ssID = id
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		for range jobs {
			w.jobs = append(w.jobs, srv.Enqueue(w.ssID))
		}
		close(w.ready)
		for ctx.Err() == nil {
			if _, err := os.Stat(controlFile); err == nil {
				srv.CompleteAssignedJob(w.ssID, w.jobs[0].JobID, "succeeded")
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
	}()

	var logs bytes.Buffer
	p := newScalesetProbeLogging(t, srv, scalesetConfig{
		SlotTest: true, ControlJITConfig: controlFile, SlotWorkflow: "fixture.yml",
		SlotWindow: 2 * time.Second, SlotHold: 300 * time.Millisecond, SlotFreeBound: bound,
	}, &logs)
	p.restBase = rest.URL
	if err := p.run(ctx); err != nil {
		t.Fatalf("run: %v", err)
	}
	return logs.String(), w
}

func requireVerdicts(t *testing.T, logs string, control, jobCompleted, slot string) {
	t.Helper()
	for _, want := range []string{
		"INVESTIGATION-E3: VERDICT control " + control,
		"INVESTIGATION-E3: VERDICT jobcompleted " + jobCompleted,
		"INVESTIGATION-E3: VERDICT slot " + slot,
	} {
		if !strings.Contains(logs, want) {
			t.Errorf("log missing %q", want)
		}
	}
	if t.Failed() {
		for _, l := range strings.Split(logs, "\n") {
			if strings.Contains(l, "INVESTIGATION-E3") {
				t.Log(l)
			}
		}
	}
}

func TestSlotProbe_FreedSlot(t *testing.T) {
	logs, w := runSlotWorld(t, cancelFrees, time.Minute, 3)
	requireVerdicts(t, logs, slotVerdictControlOK, slotVerdictCompletedSent, slotVerdictFreed)
	want := []int64{w.jobs[1].WorkflowRunID, w.jobs[2].WorkflowRunID}
	if got := w.cancels(); fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("force-cancelled runs = %v, want the target's then the third's cleanup %v", got, want)
	}
}

func TestSlotProbe_HeldSlot(t *testing.T) {
	logs, w := runSlotWorld(t, cancelHolds, time.Minute, 3)
	requireVerdicts(t, logs, slotVerdictControlOK, slotVerdictCompletedNotSent, slotVerdictHeld)
	if got := w.cancels(); len(got) != 1 || got[0] != w.jobs[1].WorkflowRunID {
		t.Errorf("force-cancelled runs = %v, want the target's alone", got)
	}
}

// TestSlotProbe_ReofferIsNotAFreedSlot: GitHub's own withdrawal ends the target and
// assigns its run again under a new job ID, which must not read as a third run. No
// third job is queued, so the re-offer is the only assignment that can follow.
func TestSlotProbe_ReofferIsNotAFreedSlot(t *testing.T) {
	logs, _ := runSlotWorld(t, cancelReissues, time.Minute, 2)
	requireVerdicts(t, logs, slotVerdictControlOK, slotVerdictCompletedSent, slotVerdictInconclusive)
	if !strings.Contains(logs, "the target's run was assigned again under a new job ID") {
		t.Error("the re-offer was not reported")
	}
}

// TestSlotProbe_ALateSlotIsNotFreedByTheCancel: a third run assigned past the bound
// could have been freed by GitHub's own withdrawal, so it reads as held.
func TestSlotProbe_ALateSlotIsNotFreedByTheCancel(t *testing.T) {
	logs, _ := runSlotWorld(t, cancelFrees, 0, 3)
	requireVerdicts(t, logs, slotVerdictControlOK, slotVerdictCompletedSent, slotVerdictHeld)
}

// TestSlotProbe_NoControlCompletionCancelsNothing: without the control's
// JobCompleted the probe cannot tell a silent queue from a broken one.
func TestSlotProbe_NoControlCompletionCancelsNothing(t *testing.T) {
	logs, rest := runSlotProbe(t, 1, assigned("control", 1), assigned("target", 2))
	requireVerdicts(t, logs, slotVerdictInconclusive, slotVerdictInconclusive, slotVerdictInconclusive)
	if got := rest.cancels(); len(got) != 0 {
		t.Errorf("force-cancelled runs = %v, want none", got)
	}
}

// TestSlotProbe_ATargetThatHoldsNoSlotIsInconclusive: a third run assigned during the
// baseline shows the runnerless target never held the slot, so the cancel cannot
// be said to free it, and nothing is cancelled.
func TestSlotProbe_ATargetThatHoldsNoSlotIsInconclusive(t *testing.T) {
	logs, rest := runSlotProbe(t, 1,
		assigned("control", 1), completed("control", "succeeded"),
		assigned("target", 2), assigned("third", 3))
	requireVerdicts(t, logs, slotVerdictControlOK, slotVerdictInconclusive, slotVerdictInconclusive)
	if got := rest.cancels(); len(got) != 0 {
		t.Errorf("force-cancelled runs = %v, want none", got)
	}
}

// slotREST is the REST double for the scripted-queue tests: it records each
// force-cancel's run id and answers the queued-run read with queued.
type slotREST struct {
	mu        sync.Mutex
	cancelled []string
	queued    int
}

func (r *slotREST) serve(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		switch {
		case req.Method == http.MethodPost && strings.HasSuffix(req.URL.Path, "/force-cancel"):
			parts := strings.Split(req.URL.Path, "/")
			r.mu.Lock()
			r.cancelled = append(r.cancelled, parts[len(parts)-2])
			r.mu.Unlock()
			w.WriteHeader(http.StatusAccepted)
		case req.Method == http.MethodGet && strings.Contains(req.URL.Path, "/actions/workflows/"):
			_, _ = fmt.Fprintf(w, `{"total_count":%d}`, r.queued)
		default:
			http.NotFound(w, req)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func (r *slotREST) cancels() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.cancelled...)
}

func assigned(jobID string, runID int64) []scaleset.JobMessage {
	return []scaleset.JobMessage{{MessageType: scaleset.MessageTypeJobAssigned, JobID: jobID,
		OwnerName: "o", RepositoryName: "r", WorkflowRunID: runID}}
}

func completed(jobID, result string) []scaleset.JobMessage {
	return []scaleset.JobMessage{{MessageType: scaleset.MessageTypeJobCompleted, JobID: jobID, Result: result}}
}

// runSlotProbe is runSlotWorld for a scripted queue: it seeds msgs instead of
// driving the job model, for shapes the model will not produce.
func runSlotProbe(t *testing.T, queued int, msgs ...[]scaleset.JobMessage) (string, *slotREST) {
	t.Helper()
	srv := newScalesetStub(t)
	for _, m := range msgs {
		srv.SeedMessage(m)
	}
	rest := &slotREST{queued: queued}
	restSrv := rest.serve(t)
	controlFile := filepath.Join(t.TempDir(), "control.jitconfig")

	var logs bytes.Buffer
	p := newScalesetProbeLogging(t, srv, scalesetConfig{
		SlotTest: true, ControlJITConfig: controlFile, SlotWorkflow: "fixture.yml",
		SlotWindow: time.Second, SlotHold: 300 * time.Millisecond, SlotFreeBound: time.Minute,
	}, &logs)
	p.restBase = restSrv.URL

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := p.run(ctx); err != nil {
		t.Fatalf("run: %v", err)
	}
	return logs.String(), rest
}

// TestSlotProbe_AWithdrawnControlIsNotAControl: a control GitHub withdrew before a
// runner took it completes canceled, which shows no runner ran anything.
func TestSlotProbe_AWithdrawnControlIsNotAControl(t *testing.T) {
	logs, rest := runSlotProbe(t, 1,
		assigned("control", 1), completed("control", "canceled"), assigned("target", 2))
	requireVerdicts(t, logs, slotVerdictInconclusive, slotVerdictInconclusive, slotVerdictInconclusive)
	if got := rest.cancels(); len(got) != 0 {
		t.Errorf("force-cancelled runs = %v, want none", got)
	}
}

// TestSlotProbe_AboveCapacityHasNoSlotVerdict: a second assignment while the control
// held the only slot shows capacity is not 1, so no slot verdict can be read.
func TestSlotProbe_AboveCapacityHasNoSlotVerdict(t *testing.T) {
	logs, _ := runSlotProbe(t, 1,
		assigned("control", 1), assigned("target", 2), completed("control", "succeeded"))
	requireVerdicts(t, logs, slotVerdictControlOK, slotVerdictCompletedNotSent, slotVerdictInconclusive)
}

// TestSlotProbe_AnAssignmentBesideTheControlsCompletionIsWithinCapacity: GitHub can put
// the control's JobCompleted and the assignment that took its slot in one message.
func TestSlotProbe_AnAssignmentBesideTheControlsCompletionIsWithinCapacity(t *testing.T) {
	logs, _ := runSlotProbe(t, 1,
		assigned("control", 1), append(completed("control", "succeeded"), assigned("target", 2)...))
	requireVerdicts(t, logs, slotVerdictControlOK, slotVerdictCompletedNotSent, slotVerdictHeld)
}

func TestSlotProbe_WritesTheControlJITConfig(t *testing.T) {
	srv := newScalesetStub(t)
	srv.SeedMessage(assigned("control", 1))
	controlFile := filepath.Join(t.TempDir(), "control.jitconfig")
	p := newScalesetProbeForTest(t, srv, scalesetConfig{
		SlotTest: true, ControlJITConfig: controlFile, SlotWorkflow: "fixture.yml", SlotWindow: time.Second,
	})
	if err := p.run(context.Background()); err != nil {
		t.Fatalf("run: %v", err)
	}
	b, err := os.ReadFile(controlFile)
	if err != nil || len(b) == 0 {
		t.Fatalf("control JIT config not written: len=%d err=%v", len(b), err)
	}
}
