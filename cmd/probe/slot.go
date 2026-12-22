// Investigation E3: does a force-cancel free the scale-set slot its assignment held?
//
// Set PROBE_SCALESET_SLOT_TEST=true and PROBE_SCALESET_CONTROL_JITCONFIG=<file>, and
// dispatch the fixture (PROBE_SCALESET_SLOT_WORKFLOW) three times before starting.
// Every poll advertises capacity 1. In assignment order:
//
//  1. control: its JIT config is written to the control file. Start a runner with
//     it (run.sh --jitconfig "$(cat <file>)"); its JobCompleted is the control.
//  2. target: given a JIT config and no runner, as the AGC leaves a never-started
//     worker's job, and held PROBE_SCALESET_SLOT_HOLD to show it holds the slot;
//     then force-cancelled over REST. The window records whether a JobCompleted for
//     it arrives, and how long after the cancel.
//  3. third: an assignment from another run within PROBE_SCALESET_SLOT_FREE_BOUND of
//     the cancel means the cancel freed the slot. Later than that, GitHub's own
//     withdrawal of the target (about five minutes) could have freed it instead.
//
// It logs one VERDICT line per question; grep for "INVESTIGATION-E3: VERDICT".
package main

import (
	"context"
	"fmt"
	"net/url"
	"strings"
	"time"

	"github.com/actions-gateway/github-actions-gateway/githubapp"
	"github.com/actions-gateway/github-actions-gateway/scaleset"
)

// slotWithdrawalMargin caps E3's hold plus free bound below GitHub's own withdrawal of
// an untaken scale-set assignment, measured at about 5m after the assignment.
const slotWithdrawalMargin = 4 * time.Minute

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
	controlDone, aboveCapacity := false, false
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
			case j.MessageType == scaleset.MessageTypeJobAssigned && controlDone:
				// One message can carry the control's JobCompleted and then the next assignment.
				pending = append(pending, j)
			case j.MessageType == scaleset.MessageTypeJobAssigned:
				p.log.Warn("INVESTIGATION-E3: ABOVE-CAPACITY — a second job was assigned while the control "+
					"held the only advertised slot, so capacity is not 1 and the slot verdict cannot be read",
					"jobId", j.JobID)
				aboveCapacity = true
				pending = append(pending, j)
			case j.MessageType == scaleset.MessageTypeJobCompleted && control != nil && j.JobID == control.JobID:
				p.log.Info("INVESTIGATION-E3: control JobCompleted", "jobId", j.JobID, "result", j.Result)
				if !strings.EqualFold(j.Result, "succeeded") {
					p.log.Warn("INVESTIGATION-E3: the control did not succeed, so no runner is shown to have run it")
					cancel()
					return res
				}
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
	// otherRun reports an assignment from neither the control's run nor the
	// target's: GitHub re-offers a withdrawn job under a new job ID in the same run.
	otherRun := func(j scaleset.JobMessage) bool {
		return j.MessageType == scaleset.MessageTypeJobAssigned &&
			j.WorkflowRunID != control.WorkflowRunID && j.WorkflowRunID != target.WorkflowRunID
	}
	for _, j := range pending {
		if otherRun(j) {
			p.log.Warn("INVESTIGATION-E3: a third run was assigned before the cancel; the slot verdict cannot be read",
				"jobId", j.JobID)
			return res
		}
	}

	// Baseline: hold the target as the AGC holds a never-started worker's job, with a
	// JIT config minted and no runner started, and require the slot to stay held.
	if _, err := p.client.GenerateJITConfig(ctx, scaleSetID, p.cfg.ScaleSetName+"-target", "_work"); err != nil {
		p.log.Warn("INVESTIGATION-E3: target JIT config not minted", "error", err)
		return res
	}
	hold, holdCancel := context.WithTimeout(ctx, p.cfg.SlotHold)
	for jobs := q.next(hold); jobs != nil; jobs = q.next(hold) {
		for _, j := range jobs {
			if otherRun(j) {
				holdCancel()
				p.log.Warn("INVESTIGATION-E3: a third run was assigned while the runnerless target held the only "+
					"slot, so the target never held it; the slot verdict cannot be read", "jobId", j.JobID)
				return res
			}
		}
	}
	holdCancel()
	p.log.Info("INVESTIGATION-E3: the target held the slot through the baseline", "hold", p.cfg.SlotHold)

	if !p.forceCancelSlotRun(ctx, owner, repo, runID) {
		return res
	}
	cancelledAt := time.Now()

	// Phase 3: watch for the target's JobCompleted and for an assignment from another run.
	completedSeen := false
	var third *scaleset.JobMessage
	var thirdAfter time.Duration
	phase, cancel = context.WithTimeout(ctx, p.cfg.SlotWindow)
	defer cancel()
	for !completedSeen || third == nil {
		jobs := q.next(phase)
		if jobs == nil {
			break
		}
		for _, j := range jobs {
			elapsed := time.Since(cancelledAt)
			after := elapsed.Round(time.Millisecond)
			switch {
			case j.MessageType == scaleset.MessageTypeJobCompleted && j.JobID == target.JobID:
				completedSeen = true
				p.log.Info("INVESTIGATION-E3: target JobCompleted after the force-cancel",
					"jobId", j.JobID, "result", j.Result, "afterCancel", after.String())
			case j.MessageType == scaleset.MessageTypeJobAssigned && j.WorkflowRunID == target.WorkflowRunID:
				p.log.Info("INVESTIGATION-E3: the target's run was assigned again under a new job ID",
					"jobId", j.JobID, "afterCancel", after.String())
			case otherRun(j) && third == nil:
				third, thirdAfter = &j, elapsed
				p.log.Info("INVESTIGATION-E3: third run assigned after the force-cancel",
					"jobId", j.JobID, "runId", j.WorkflowRunID, "afterCancel", after.String())
			}
		}
	}

	res.Completed = slotVerdictCompletedNotSent
	if completedSeen {
		res.Completed = slotVerdictCompletedSent
	}
	if third != nil {
		if o, r, id, ok := third.RunIdentity(); ok {
			p.forceCancelSlotRun(ctx, o, r, id)
		}
	}
	switch {
	case aboveCapacity:
		p.log.Warn("INVESTIGATION-E3: no slot verdict, since a job was assigned above capacity")
	case third != nil && thirdAfter < p.cfg.SlotFreeBound:
		res.Slot = slotVerdictFreed
	case third != nil:
		res.Slot = slotVerdictHeld
		p.log.Warn("INVESTIGATION-E3: the slot came back only past the bound, as GitHub's own withdrawal would give it",
			"afterCancel", thirdAfter.String(), "bound", p.cfg.SlotFreeBound)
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
