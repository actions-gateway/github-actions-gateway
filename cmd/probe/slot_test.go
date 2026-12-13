package main

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/actions-gateway/github-actions-gateway/scaleset"
)

// slotREST stands in for the REST API E3 calls: it records each force-cancel's run
// id and answers the queued-run read with queued.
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

// runSlotProbe seeds msgs, runs the probe with E3 on, and returns its log and the
// REST stand-in.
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
		SlotTest: true, ControlJITConfig: controlFile, SlotWorkflow: "fixture.yml", SlotWindow: time.Second,
	}, &logs)
	p.restBase = restSrv.URL

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := p.run(ctx); err != nil {
		t.Fatalf("run: %v", err)
	}
	return logs.String(), rest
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
}

func TestSlotProbe_FreedSlot(t *testing.T) {
	logs, rest := runSlotProbe(t, 0,
		assigned("control", 1), completed("control", "succeeded"),
		assigned("target", 2), completed("target", "canceled"),
		assigned("third", 3))
	requireVerdicts(t, logs, slotVerdictControlOK, slotVerdictCompletedSent, slotVerdictFreed)
	if got := rest.cancels(); strings.Join(got, ",") != "2,3" {
		t.Errorf("force-cancelled runs = %v, want the target's (2) then the third's cleanup (3)", got)
	}
}

func TestSlotProbe_HeldSlot(t *testing.T) {
	logs, rest := runSlotProbe(t, 1,
		assigned("control", 1), completed("control", "succeeded"),
		assigned("target", 2))
	requireVerdicts(t, logs, slotVerdictControlOK, slotVerdictCompletedNotSent, slotVerdictHeld)
	if got := rest.cancels(); strings.Join(got, ",") != "2" {
		t.Errorf("force-cancelled runs = %v, want the target's alone", got)
	}
}

// TestSlotProbe_NothingQueuedIsNotHeld: with no fixture run waiting, a missing third
// assignment cannot mean the slot is held.
func TestSlotProbe_NothingQueuedIsNotHeld(t *testing.T) {
	logs, _ := runSlotProbe(t, 0,
		assigned("control", 1), completed("control", "succeeded"),
		assigned("target", 2))
	requireVerdicts(t, logs, slotVerdictControlOK, slotVerdictCompletedNotSent, slotVerdictInconclusive)
}

// TestSlotProbe_NoControlCompletionCancelsNothing: without the control's
// JobCompleted the probe cannot tell a silent queue from a broken one, so it reads
// nothing and cancels nothing.
func TestSlotProbe_NoControlCompletionCancelsNothing(t *testing.T) {
	logs, rest := runSlotProbe(t, 1,
		assigned("control", 1), assigned("target", 2))
	requireVerdicts(t, logs, slotVerdictInconclusive, slotVerdictInconclusive, slotVerdictInconclusive)
	if got := rest.cancels(); len(got) != 0 {
		t.Errorf("force-cancelled runs = %v, want none", got)
	}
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
