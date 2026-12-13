// Investigation E3: does a force-cancel free the scale-set slot its assignment held?
//
// Set PROBE_SCALESET_SLOT_TEST=true and PROBE_SCALESET_CONTROL_JITCONFIG=<file>, and
// dispatch the fixture (PROBE_SCALESET_SLOT_WORKFLOW) three times before starting.
// Every poll advertises capacity 1. In assignment order:
//
//  1. control: its JIT config is written to the control file. Start a runner with
//     it (run.sh --jitconfig "$(cat <file>)"); its JobCompleted is the control.
//  2. target: force-cancelled over REST at once, with no runner. The window records
//     whether a JobCompleted for it arrives, and how long after the cancel.
//  3. third: an assignment after the cancel means the target's slot was freed.
//
// It logs one VERDICT line per question; grep for "INVESTIGATION-E3: VERDICT".
package main

import (
	"context"
	"fmt"
	"net/url"
	"time"

	"github.com/actions-gateway/github-actions-gateway/githubapp"
	"github.com/actions-gateway/github-actions-gateway/scaleset"
)

// E3 verdicts. INCONCLUSIVE stands in for any answer whose precondition failed.
const (
	slotVerdictControlOK        = "CONTROL-OK"
	slotVerdictInconclusive     = "INCONCLUSIVE"
	slotVerdictCompletedSent    = "JOBCOMPLETED-SENT"
	slotVerdictCompletedNotSent = "JOBCOMPLETED-NOT-SENT"
	slotVerdictFreed            = "SLOT-FREED"
	slotVerdictHeld             = "SLOT-HELD"
)

// slotResult is E3's three answers.
type slotResult struct {
	Control, Completed, Slot string
}

// slotQueue reads the scale set's queue at capacity 1, advancing its own cursor.
type slotQueue struct {
	p      *scalesetProbe
	ssID   int
	sess   *scaleset.RunnerScaleSetSession
	cursor int64
}

// next returns the job entries of the next message, or nil when ctx ends first.
// A JobAvailable is claimed on the way, so the JobAssigned that follows is read.
func (q *slotQueue) next(ctx context.Context) []scaleset.JobMessage {
	for ctx.Err() == nil {
		msg, err := q.p.client.GetMessage(ctx, q.sess, 1, q.cursor)
		if err != nil {
			if ctx.Err() == nil {
				q.p.log.Warn("INVESTIGATION-E3: poll error", "error", err)
			}
			continue
		}
		if msg == nil {
			continue
		}
		q.cursor = msg.MessageID
		q.p.logQueueMessage("E3 message", 1, msg)
		jobs, err := msg.Jobs()
		if err != nil {
			q.p.log.Warn("INVESTIGATION-E3: message decode failed", "error", err)
			continue
		}
		if ids := scaleset.AvailableJobIDs(jobs); len(ids) > 0 {
			q.p.acquireOffered(ctx, q.ssID, q.sess, ids, deliveredAcquireURL(jobs))
		}
		return jobs
	}
	return nil
}

// slotTest runs E3 and logs its verdicts.
func (p *scalesetProbe) slotTest(ctx context.Context, scaleSetID int, sess *scaleset.RunnerScaleSetSession) slotResult {
	res := p.runSlotTest(ctx, scaleSetID, sess)
	p.log.Info("INVESTIGATION-E3: VERDICT control " + res.Control)
	p.log.Info("INVESTIGATION-E3: VERDICT jobcompleted " + res.Completed)
	p.log.Info("INVESTIGATION-E3: VERDICT slot " + res.Slot)
	return res
}

func (p *scalesetProbe) runSlotTest(ctx context.Context, scaleSetID int, sess *scaleset.RunnerScaleSetSession) slotResult {
	res := slotResult{Control: slotVerdictInconclusive, Completed: slotVerdictInconclusive, Slot: slotVerdictInconclusive}
	q := &slotQueue{p: p, ssID: scaleSetID, sess: sess}
	p.log.Info("INVESTIGATION-E3: waiting for the control assignment; the fixture must be dispatched three times",
		"workflow", p.cfg.SlotWorkflow, "window", p.cfg.SlotWindow)

	var control, target *scaleset.JobMessage
	var pending []scaleset.JobMessage // assignments read ahead of their phase

	// Phase 1: the control job, run by a real runner, must reach JobCompleted.
	phase, cancel := context.WithTimeout(ctx, p.cfg.SlotWindow)
	controlDone := false
	for !controlDone {
		jobs := q.next(phase)
		if jobs == nil {
			break
		}
		for _, j := range jobs {
			switch {
			case j.MessageType == scaleset.MessageTypeJobAssigned && control == nil:
				control = &j
				p.log.Info("INVESTIGATION-E3: control assigned; start a runner with the control JIT config NOW",
					"jobId", j.JobID, "runId", j.WorkflowRunID, "file", p.cfg.ControlJITConfig)
				if err := p.mintJITConfigToFile(ctx, scaleSetID, 1, p.cfg.ControlJITConfig); err != nil {
					p.log.Warn("INVESTIGATION-E3: control JIT config not written", "error", err)
					cancel()
					return res
				}
			case j.MessageType == scaleset.MessageTypeJobAssigned:
				p.log.Warn("INVESTIGATION-E3: ABOVE-CAPACITY — a second job was assigned while the control "+
					"held the only advertised slot", "jobId", j.JobID)
				pending = append(pending, j)
			case j.MessageType == scaleset.MessageTypeJobCompleted && control != nil && j.JobID == control.JobID:
				p.log.Info("INVESTIGATION-E3: control JobCompleted", "jobId", j.JobID, "result", j.Result)
				controlDone = true
			}
		}
	}
	cancel()
	if !controlDone {
		p.log.Warn("INVESTIGATION-E3: no control JobCompleted within the window; nothing below can be read")
		return res
	}
	res.Control = slotVerdictControlOK

	// Phase 2: the next assignment is the target, force-cancelled with no runner.
	phase, cancel = context.WithTimeout(ctx, p.cfg.SlotWindow)
	defer cancel()
	if len(pending) > 0 {
		target = &pending[0]
		pending = pending[1:]
	}
	for target == nil {
		jobs := q.next(phase)
		if jobs == nil {
			p.log.Warn("INVESTIGATION-E3: no target assignment within the window")
			return res
		}
		for _, j := range jobs {
			if j.MessageType == scaleset.MessageTypeJobAssigned && j.JobID != control.JobID {
				if target == nil {
					target = &j
				} else {
					pending = append(pending, j)
				}
			}
		}
	}
	owner, repo, runID, ok := target.RunIdentity()
	if !ok {
		p.log.Warn("INVESTIGATION-E3: the target assignment carries no run identity; it cannot be force-cancelled",
			"jobId", target.JobID)
		return res
	}
	if !p.forceCancelSlotRun(ctx, owner, repo, runID) {
		return res
	}
	cancelledAt := time.Now()

	// Phase 3: watch for the target's JobCompleted and for a third assignment.
	if len(pending) > 0 {
		p.log.Warn("INVESTIGATION-E3: the third job was assigned before the cancel; the slot verdict cannot be read")
		return res
	}
	completedSeen := false
	var third *scaleset.JobMessage
	phase, cancel = context.WithTimeout(ctx, p.cfg.SlotWindow)
	defer cancel()
	for !completedSeen || third == nil {
		jobs := q.next(phase)
		if jobs == nil {
			break
		}
		for _, j := range jobs {
			switch {
			case j.MessageType == scaleset.MessageTypeJobCompleted && j.JobID == target.JobID:
				completedSeen = true
				p.log.Info("INVESTIGATION-E3: target JobCompleted after the force-cancel",
					"jobId", j.JobID, "result", j.Result, "afterCancel", time.Since(cancelledAt).Round(time.Millisecond).String())
			case j.MessageType == scaleset.MessageTypeJobAssigned && j.JobID != control.JobID && j.JobID != target.JobID && third == nil:
				third = &j
				p.log.Info("INVESTIGATION-E3: third job assigned after the force-cancel",
					"jobId", j.JobID, "afterCancel", time.Since(cancelledAt).Round(time.Millisecond).String())
			}
		}
	}

	res.Completed = slotVerdictCompletedNotSent
	if completedSeen {
		res.Completed = slotVerdictCompletedSent
	}
	switch {
	case third != nil:
		res.Slot = slotVerdictFreed
		if o, r, id, ok := third.RunIdentity(); ok {
			p.forceCancelSlotRun(ctx, o, r, id)
		}
	case p.fixtureQueued(ctx, owner, repo):
		res.Slot = slotVerdictHeld
		p.log.Warn("INVESTIGATION-E3: a fixture run is still queued; cancel it by hand", "workflow", p.cfg.SlotWorkflow)
	default:
		p.log.Warn("INVESTIGATION-E3: no fixture run was waiting, so a missing third assignment says nothing")
	}
	return res
}

// forceCancelSlotRun force-cancels one fixture run and reports whether GitHub took it.
func (p *scalesetProbe) forceCancelSlotRun(ctx context.Context, owner, repo, runID string) bool {
	u := fmt.Sprintf("%s/repos/%s/%s/actions/runs/%s/force-cancel", p.restBase, owner, repo, runID)
	code, body, err := restPost(ctx, p.hc, p.tokens, u)
	if err != nil || code < 200 || code > 299 {
		p.log.Warn("INVESTIGATION-E3: force-cancel failed", "runId", runID, "status", code,
			"error", err, "body", githubapp.SanitizeBody(body, 256))
		return false
	}
	p.log.Info("INVESTIGATION-E3: force-cancel accepted", "runId", runID, "status", code)
	return true
}

// fixtureQueued reports whether a run of the fixture workflow is queued, the
// precondition for reading a missing third assignment as a held slot.
func (p *scalesetProbe) fixtureQueued(ctx context.Context, owner, repo string) bool {
	u := fmt.Sprintf("%s/repos/%s/%s/actions/workflows/%s/runs?status=queued&per_page=1",
		p.restBase, owner, repo, url.PathEscape(p.cfg.SlotWorkflow))
	var out struct {
		TotalCount int `json:"total_count"`
	}
	if err := restGetJSON(ctx, p.hc, p.tokens, u, &out); err != nil {
		p.log.Warn("INVESTIGATION-E3: queued-run read failed", "error", err)
		return false
	}
	return out.TotalCount > 0
}
