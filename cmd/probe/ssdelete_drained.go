package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"time"

	"github.com/actions-gateway/github-actions-gateway/githubapp"
	"github.com/actions-gateway/github-actions-gateway/scaleset"
)

// The drained arm of Investigation J: the readings the AGC's drain-then-delete rests on
// (docs/design/05-security.md, "Cross-Tenant Job Acquisition via a Shared Scale-Set Name").
// Unlike the other two arms it deletes with its own session open.
//
//	READING 1  with the job queued and no slot offered, does a session refresh count it?
//	READING 2  is a second session refused while the first is open?
//	           then the queue is emptied, or, with PROBE_SSDELETE_JITCONFIG_FILE set, a
//	           runner takes the job
//	READING 3  is the delete accepted with the session open?
//	READING 4  what does a second delete of the same id answer?
//	READING 5  (runner only) what becomes of the running job?
//	READING 6  what do the refresh, poll and session create of a deleted scale set answer?

// Verdicts of the drained arm.
const (
	verdictQueuedCounted     = "QUEUED-JOB-COUNTED"
	verdictQueuedNotCounted  = "QUEUED-JOB-NOT-COUNTED"
	verdictSecondRefused     = "SECOND-SESSION-REFUSED"
	verdictSecondAccepted    = "SECOND-SESSION-ACCEPTED"
	verdictUnreadable        = "UNREADABLE"
	verdictDeleteAfterClose  = "DELETE-ACCEPTED-AFTER-CLOSE"
	verdictSecondDelete404   = "SECOND-DELETE-NOT-FOUND"
	verdictSecondDeleteOK    = "SECOND-DELETE-ACCEPTED"
	verdictSecondDeleteOther = "SECOND-DELETE-OTHER"
	verdictRunningSurvived   = "RUNNING-JOB-SURVIVED"
	verdictRunningEnded      = "RUNNING-JOB-ENDED"
	verdictRunningOpen       = "RUNNING-JOB-NOT-CONCLUDED"
)

// pollNeverRefused is reading 6's poll answer when no poll failed before the timeout.
const pollNeverRefused = "not refused before the timeout"

func (p *ssDeleteProbe) reading(n int, verdict string, args ...any) {
	p.log.Info(fmt.Sprintf("INVESTIGATION-J: READING %d %s", n, verdict), args...)
}

// runDrained takes the drained arm's readings on scale set id.
func (p *ssDeleteProbe) runDrained(ctx context.Context, id int, job *ssDeleteJob) error {
	var err error
	if job.RunID, job.JobID, err = p.awaitQueuedJob(ctx); err != nil {
		return err
	}
	sess, err := p.client.CreateSession(ctx, id, ssDeleteOwner)
	if err != nil {
		return fmt.Errorf("create session: %w", err)
	}
	// Best-effort once the scale set is gone, which takes the session with it or does not.
	// A closure, because reading 2 may replace the session.
	defer func() { p.deleteSession(context.WithoutCancel(ctx), id, sess.SessionID) }()

	if err := p.readQueuedCount(ctx, id, sess, job); err != nil {
		return err
	}
	if err := p.readSecondSession(ctx, id, sess); err != nil {
		return err
	}
	if p.cfg.JITConfigFile != "" {
		err = p.startJob(ctx, id, sess, job)
	} else {
		err = p.drain(ctx, id, sess, job)
	}
	if err != nil {
		return err
	}
	open, deleted, err := p.readDelete(ctx, id, sess)
	if err != nil || !deleted {
		return err
	}
	p.readSecondDelete(ctx, id)
	if open {
		p.readDeletedSession(ctx, id, sess)
	}
	if p.cfg.JITConfigFile != "" {
		return p.readRunningJob(ctx, job)
	}
	return nil
}

// readQueuedCount takes reading 1: refresh the session until the queued job is counted
// or the timeout passes, polling with no slot in between as a set with no room does.
func (p *ssDeleteProbe) readQueuedCount(ctx context.Context, id int, sess *scaleset.RunnerScaleSetSession, job *ssDeleteJob) error {
	deadline, cancel := context.WithTimeout(ctx, p.cfg.Timeout)
	defer cancel()
	refreshes, answered, assigned := 0, 0, 0
	for {
		if err := p.client.RefreshSession(deadline, id, sess); err != nil {
			if deadline.Err() == nil {
				return fmt.Errorf("refresh session for reading 1: %w", err)
			}
			break
		}
		refreshes++
		if s := sess.Statistics; s != nil {
			answered++
			assigned = s.TotalAssignedJobs
			p.log.Info("INVESTIGATION-J: statistics with the job queued and no slot offered",
				"available", s.TotalAvailableJobs, "assigned", s.TotalAssignedJobs, "running", s.TotalRunningJobs)
			if s.TotalAvailableJobs > 0 {
				status, _, err := p.fetchJobStatus(ctx, job.JobID)
				if err != nil {
					return fmt.Errorf("read job %d beside reading 1: %w", job.JobID, err)
				}
				p.reading(1, verdictQueuedCounted, "available", s.TotalAvailableJobs, "assigned", assigned, "jobStatus", status, "refreshes", refreshes)
				return nil
			}
		}
		msg, err := p.client.GetMessage(deadline, sess, 0, 0)
		if err != nil && deadline.Err() == nil {
			return fmt.Errorf("poll with no slot: %w", err)
		}
		if msg != nil {
			p.log.Warn("INVESTIGATION-J: a poll offering no slot delivered a message", "messageId", msg.MessageID, "body", githubapp.SanitizeBody([]byte(msg.Body), 512))
		}
		if !sleepCtx(deadline, p.cfg.Interval) {
			break
		}
	}
	status, _, err := p.fetchJobStatus(ctx, job.JobID)
	if err != nil {
		return fmt.Errorf("read job %d beside reading 1: %w", job.JobID, err)
	}
	if answered == 0 || status != "queued" {
		p.reading(1, verdictUnreadable, "reason", "no statistics came back, or the job was no longer queued",
			"jobStatus", status, "refreshes", refreshes, "withStatistics", answered)
		return nil
	}
	p.reading(1, verdictQueuedNotCounted, "assigned", assigned, "jobStatus", status, "refreshes", refreshes, "withStatistics", answered)
	return nil
}

// readSecondSession takes reading 2. The refresh on each side is what says the first
// session was open while the second was asked for.
func (p *ssDeleteProbe) readSecondSession(ctx context.Context, id int, sess *scaleset.RunnerScaleSetSession) error {
	if err := p.client.RefreshSession(ctx, id, sess); err != nil {
		return fmt.Errorf("the first session is not open before reading 2: %w", err)
	}
	second, err := p.client.CreateSession(ctx, id, ssDeleteSuccessorOwner)
	var conflict *scaleset.SessionConflictError
	switch {
	case err == nil:
		p.reading(2, verdictSecondAccepted, "firstSessionRefresh", answer(p.client.RefreshSession(ctx, id, sess)))
		p.deleteSession(ctx, id, second.SessionID)
		// The rest of the arm needs a session of its own, whatever became of the first.
		if p.client.RefreshSession(ctx, id, sess) != nil {
			fresh, err := p.client.CreateSession(ctx, id, ssDeleteOwner)
			if err != nil {
				return fmt.Errorf("re-create the first session after reading 2: %w", err)
			}
			*sess = *fresh
		}
	case errors.As(err, &conflict):
		p.reading(2, verdictSecondRefused, "answer", answer(err), "firstSessionRefresh", answer(p.client.RefreshSession(ctx, id, sess)))
	default:
		p.reading(2, verdictUnreadable, "answer", answer(err))
	}
	return nil
}

// drain cancels the fixture run and waits for the empty-queue signal: a zero reading, an
// unanswered poll that offered a slot, and a second zero reading.
func (p *ssDeleteProbe) drain(ctx context.Context, id int, sess *scaleset.RunnerScaleSetSession, job *ssDeleteJob) error {
	if err := cancelWorkflowRun(ctx, cancelRunDeps{
		log: p.log, hc: p.hc, tokens: p.tokens, apiBase: p.apiBase, tag: "INVESTIGATION-J",
	}, p.cfg.Owner, p.cfg.Repo, job.RunID); err != nil {
		return fmt.Errorf("cancel the fixture run: %w", err)
	}
	deadline, cancel := context.WithTimeout(ctx, p.cfg.Timeout)
	defer cancel()
	zero := func() (bool, error) {
		if err := p.client.RefreshSession(deadline, id, sess); err != nil {
			return false, err
		}
		s := sess.Statistics
		return s != nil && s.TotalAvailableJobs == 0 && s.TotalAssignedJobs == 0, nil
	}
	cursor := int64(0)
	for {
		first, err := zero()
		if err == nil && first {
			var msg *scaleset.RunnerScaleSetMessage
			msg, err = p.client.GetMessage(deadline, sess, 1, cursor)
			if msg != nil {
				cursor = msg.MessageID
				p.log.Info("INVESTIGATION-J: the poll that offered a slot was answered", "messageId", msg.MessageID, "body", githubapp.SanitizeBody([]byte(msg.Body), 512))
				continue
			}
			var second bool
			if err == nil {
				second, err = zero()
			}
			if err == nil && second {
				p.log.Info("INVESTIGATION-J: DRAINED — two zero readings around an unanswered poll")
				return nil
			}
		}
		if deadline.Err() != nil {
			return fmt.Errorf("the queue was not empty within %s of cancelling the run", p.cfg.Timeout)
		}
		if err != nil {
			return fmt.Errorf("read the queue while draining: %w", err)
		}
		sleepCtx(deadline, p.cfg.Interval)
	}
}

// startJob takes the fixture job, writes a runner's JIT config to JITConfigFile for the
// operator to start one with, and waits for the job to be running.
func (p *ssDeleteProbe) startJob(ctx context.Context, id int, sess *scaleset.RunnerScaleSetSession, job *ssDeleteJob) error {
	assigned, err := p.awaitAssignment(ctx, id, sess, job.RunID)
	if err != nil {
		return err
	}
	if assigned == nil {
		return fmt.Errorf("run %d was not assigned within %s", job.RunID, p.cfg.Timeout)
	}
	name := p.cfg.ScaleSetName + "-" + shortID(assigned.JobID)
	jit, err := p.client.GenerateJITConfig(ctx, id, name, "_work")
	if err != nil {
		return fmt.Errorf("mint JIT runner %q: %w", name, err)
	}
	job.RunnerName = name
	// O_EXCL: the file holds runner credentials, and a file already there keeps its own mode.
	f, err := os.OpenFile(p.cfg.JITConfigFile, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return fmt.Errorf("create the JIT config file: %w", err)
	}
	p.jitWritten = true
	_, err = f.WriteString(jit.EncodedJITConfig)
	if err = errors.Join(err, f.Close()); err != nil {
		return fmt.Errorf("write the JIT config file: %w", err)
	}
	p.log.Info("INVESTIGATION-J: START A RUNNER NOW with the JIT config in the file",
		"file", p.cfg.JITConfigFile, "runner", name, "waiting", p.cfg.Timeout.String())
	if p.afterJITConfig != nil {
		p.afterJITConfig()
	}

	deadline, cancel := context.WithTimeout(ctx, p.cfg.Timeout)
	defer cancel()
	for {
		status, conclusion, err := p.fetchJobStatus(deadline, job.JobID)
		switch {
		case err != nil && deadline.Err() == nil:
			p.log.Warn("INVESTIGATION-J: job read failed; retrying", "jobId", job.JobID, "error", err)
		case status == "in_progress":
			p.log.Info("INVESTIGATION-J: fixture job running", "jobId", job.JobID, "runner", name)
			return nil
		case status == "completed":
			return fmt.Errorf("the job concluded %q before the delete, so reading 5 has no running job", conclusion)
		}
		if !sleepCtx(deadline, p.cfg.Interval) {
			return fmt.Errorf("the job was not running within %s — was a runner started?", p.cfg.Timeout)
		}
	}
}

// readDelete takes reading 3. open reports that the scale set was deleted with the
// session open; deleted that it is gone either way.
func (p *ssDeleteProbe) readDelete(ctx context.Context, id int, sess *scaleset.RunnerScaleSetSession) (open, deleted bool, err error) {
	if err := p.client.RefreshSession(ctx, id, sess); err != nil {
		return false, false, fmt.Errorf("the session is not open before reading 3: %w", err)
	}
	refused, gone, err := p.deleteAndLookUp(ctx, id)
	if err != nil {
		return false, false, err
	}
	if gone {
		p.reading(3, verdictSSDeleteAccepted, "scaleSetId", id, "answer", answer(refused))
		return true, true, nil
	}
	verdict := verdictSSDeleteNoEffect
	if refused != nil {
		verdict = verdictSSDeleteRefused
	}
	p.reading(3, verdict, "scaleSetId", id, "answer", answer(refused))

	// Whether the session was what stood in the way.
	if err := p.client.DeleteSession(ctx, id, sess.SessionID); err != nil {
		return false, false, fmt.Errorf("close the session after a delete that did not take: %w", err)
	}
	refused, gone, err = p.deleteAndLookUp(ctx, id)
	if err != nil {
		return false, false, err
	}
	if gone {
		p.reading(3, verdictDeleteAfterClose, "scaleSetId", id, "answer", answer(refused))
	} else {
		p.reading(3, verdict+" with the session closed too", "scaleSetId", id, "answer", answer(refused))
	}
	return false, gone, nil
}

// deleteAndLookUp deletes the scale set and looks its name up. refused is the delete's
// own error; err is a lookup that could not say whether it is gone.
func (p *ssDeleteProbe) deleteAndLookUp(ctx context.Context, id int) (refused error, gone bool, err error) {
	refused = p.client.DeleteRunnerScaleSet(ctx, id)
	still, err := p.client.GetRunnerScaleSetByName(ctx, p.cfg.ScaleSetName)
	if err != nil {
		return refused, false, fmt.Errorf("look the scale set up after the delete: %w", err)
	}
	if gone = still == nil || still.ID != id; gone {
		delete(p.created, id)
	}
	return refused, gone, nil
}

// readSecondDelete takes reading 4.
func (p *ssDeleteProbe) readSecondDelete(ctx context.Context, id int) {
	err := p.client.DeleteRunnerScaleSet(ctx, id)
	var gone *scaleset.NotFoundError
	verdict := verdictSecondDeleteOther
	switch {
	case err == nil:
		verdict = verdictSecondDeleteOK
	case errors.As(err, &gone):
		verdict = verdictSecondDelete404
	}
	p.reading(4, verdict, "scaleSetId", id, "answer", answer(err))
}

// readDeletedSession takes reading 6, which is what a listener sees when its scale set is
// deleted under it.
func (p *ssDeleteProbe) readDeletedSession(ctx context.Context, id int, sess *scaleset.RunnerScaleSetSession) {
	poll, noMessage, messages, waited := p.pollUntilRefused(ctx, sess)
	refresh := p.client.RefreshSession(ctx, id, sess)
	fresh, create := p.client.CreateSession(ctx, id, ssDeleteOwner)
	p.reading(6, "DELETED-SCALE-SET-ANSWERS", "poll", poll, "noMessagePolls", noMessage, "messages", messages, "polledFor", waited.String(),
		"refresh", answer(refresh), "createSession", answer(create))
	if create == nil {
		p.deleteSession(ctx, id, fresh.SessionID)
	}
}

// pollUntilRefused polls until a poll fails or the timeout passes. It returns the failure,
// the 202s (no message) and messages before it, and the time taken.
func (p *ssDeleteProbe) pollUntilRefused(ctx context.Context, sess *scaleset.RunnerScaleSetSession) (result string, noMessage, messages int, waited time.Duration) {
	deadline, cancel := context.WithTimeout(ctx, p.cfg.Timeout)
	defer cancel()
	start := time.Now()
	cursor := int64(0)
	for {
		msg, err := p.client.GetMessage(deadline, sess, 0, cursor)
		switch {
		case msg != nil:
			// A listener acks by moving its cursor, and the queue repeats a message until then.
			cursor = msg.MessageID
			messages++
			p.log.Info("INVESTIGATION-J: the deleted scale set's queue delivered a message", "messageId", msg.MessageID, "body", githubapp.SanitizeBody([]byte(msg.Body), 512))
		case err == nil:
			noMessage++
		case deadline.Err() == nil:
			return answer(err), noMessage, messages, time.Since(start)
		}
		if !sleepCtx(deadline, p.cfg.Interval) {
			return pollNeverRefused, noMessage, messages, time.Since(start)
		}
	}
}

// readRunningJob takes reading 5.
func (p *ssDeleteProbe) readRunningJob(ctx context.Context, job *ssDeleteJob) error {
	status, conclusion, err := p.observe(ctx, job)
	if err != nil {
		return err
	}
	verdict := verdictRunningOpen
	switch {
	case status == "completed" && conclusion == "success":
		verdict = verdictRunningSurvived
	case status == "completed":
		verdict = verdictRunningEnded
	}
	p.reading(5, verdict, "jobId", job.JobID, "status", status, "conclusion", conclusion)
	return nil
}

// removeJITConfig deletes the JIT config file this run wrote.
func (p *ssDeleteProbe) removeJITConfig() {
	if !p.jitWritten {
		return
	}
	if err := os.Remove(p.cfg.JITConfigFile); err != nil && !errors.Is(err, os.ErrNotExist) {
		p.log.Error("INVESTIGATION-J: could not remove the JIT config file; delete it by hand",
			"file", p.cfg.JITConfigFile, "error", err)
	}
}

// answer renders a call's outcome for a verdict line. The wire log beside it carries the
// HTTP status.
func answer(err error) string {
	if err == nil {
		return "accepted"
	}
	return err.Error()
}
