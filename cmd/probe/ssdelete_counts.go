package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"time"

	"github.com/actions-gateway/github-actions-gateway/scaleset"
)

// Two more arms of Investigation J, on what an empty queue looks like and what a delete
// does to a job that is assigned and not started.
//
// The counts arm follows one job and reads GitHub's job counts from every call that could
// carry them, for PROBE_SSDELETE_WINDOW in each state:
//
//	READING 7   no job has been queued yet
//	READING 8   one job queued, none assigned
//	READING 9   the job assigned, not started
//	READING 10  the job finished, by a cancel
//
// The unstarted arm deletes the scale set with the session open and the job assigned, then
// reports as VERDICT 4 whether a scale set re-created under the name receives the job.

// Verdicts of the counts arm, one per source and state.
const (
	verdictCountsRight   = "COUNTS-RIGHT"
	verdictCountsWrong   = "COUNTS-WRONG"
	verdictCountsMissing = "COUNTS-MISSING"
)

// The calls that could carry counts.
const (
	countsFromCreate  = "create-session"
	countsFromID      = "get-by-id"
	countsFromName    = "get-by-name"
	countsFromRefresh = "refresh-session"
)

var countsSources = []string{countsFromCreate, countsFromID, countsFromName, countsFromRefresh}

// jobCounts is a response's statistics object. A nil field was absent, which is not a zero.
type jobCounts struct {
	Available *int `json:"totalAvailableJobs"`
	Assigned  *int `json:"totalAssignedJobs"`
	Running   *int `json:"totalRunningJobs"`
}

func (c *jobCounts) String() string {
	if c == nil {
		return "none"
	}
	show := func(n *int) string {
		if n == nil {
			return "missing"
		}
		return strconv.Itoa(*n)
	}
	return "available=" + show(c.Available) + " assigned=" + show(c.Assigned) + " running=" + show(c.Running)
}

func noJobs(c *jobCounts) bool {
	return c != nil && c.Available != nil && *c.Available == 0 && c.Assigned != nil && *c.Assigned == 0
}

func oneQueued(c *jobCounts) bool {
	return c != nil && c.Available != nil && *c.Available == 1 && c.Assigned != nil && *c.Assigned == 0
}

func oneAssigned(c *jobCounts) bool {
	return c != nil && c.Available != nil && *c.Available == 0 && c.Assigned != nil && *c.Assigned == 1
}

// countsTally is what one source answered over a window.
type countsTally struct {
	samples, failed, missing, right int
	// firstRight and lastWrong are times since the window began. lastWrong covers missing
	// counts too, and is meaningful only when right < samples.
	firstRight, lastWrong time.Duration
	last                  *jobCounts
	seen                  string
}

func (t *countsTally) verdict(right func(*jobCounts) bool) string {
	switch {
	case t.samples == 0:
		return verdictUnreadable
	case t.missing == t.samples:
		return verdictCountsMissing
	case right(t.last):
		return verdictCountsRight
	}
	return verdictCountsWrong
}

// runCounts takes the counts arm's readings on scale set id.
func (p *ssDeleteProbe) runCounts(ctx context.Context, id int, job *ssDeleteJob) error {
	p.readCounts(ctx, 7, "no job queued yet", id, noJobs)

	p.log.Info("INVESTIGATION-J: QUEUE THE FIXTURE JOB NOW", "workflow", p.cfg.WorkflowFile, "waiting", p.cfg.Timeout.String())
	if p.beforeFixture != nil {
		p.beforeFixture()
	}
	var err error
	if job.RunID, job.JobID, err = p.awaitQueuedJob(ctx); err != nil {
		return err
	}
	p.readCounts(ctx, 8, "one job queued", id, oneQueued)
	if err := p.requireJobStatus(ctx, job, "queued", 8); err != nil {
		return err
	}

	sess, err := p.client.CreateSession(ctx, id, ssDeleteOwner)
	if err != nil {
		return fmt.Errorf("create session: %w", err)
	}
	err = p.awaitFixtureAssignment(ctx, id, sess, job)
	// Each sample opens a session of its own, and GitHub allows one.
	p.deleteSession(context.WithoutCancel(ctx), id, sess.SessionID)
	if err != nil {
		return err
	}
	p.readCounts(ctx, 9, "the job assigned, not started", id, oneAssigned)
	if err := p.requireJobStatus(ctx, job, "queued", 9); err != nil {
		return err
	}

	if err := cancelWorkflowRun(ctx, cancelRunDeps{
		log: p.log, hc: p.hc, tokens: p.tokens, apiBase: p.apiBase, tag: "INVESTIGATION-J",
	}, p.cfg.Owner, p.cfg.Repo, job.RunID); err != nil {
		return fmt.Errorf("cancel the fixture run: %w", err)
	}
	p.readCounts(ctx, 10, "the job finished", id, noJobs)
	return p.requireJobStatus(ctx, job, "completed", 10)
}

// runUnstarted takes the unstarted arm's reading on scale set id.
func (p *ssDeleteProbe) runUnstarted(ctx context.Context, id int, job *ssDeleteJob) error {
	var err error
	if job.RunID, job.JobID, err = p.awaitQueuedJob(ctx); err != nil {
		return err
	}
	sess, err := p.client.CreateSession(ctx, id, ssDeleteOwner)
	if err != nil {
		return fmt.Errorf("create session: %w", err)
	}
	defer p.deleteSession(context.WithoutCancel(ctx), id, sess.SessionID)

	if err := p.awaitFixtureAssignment(ctx, id, sess, job); err != nil {
		return err
	}
	open, _, err := p.readDelete(ctx, id, sess)
	if err != nil {
		return err
	}
	if !open {
		return errors.New("the scale set was not deleted with the session open, so there is nothing to read")
	}
	if p.afterDelete != nil {
		p.afterDelete()
	}
	status, conclusion, err := p.fetchJobStatus(ctx, job.JobID)
	if err != nil {
		return fmt.Errorf("read job %d after the delete: %w", job.JobID, err)
	}
	p.log.Info("INVESTIGATION-J: the job after the delete", "jobId", job.JobID, "status", status, "conclusion", conclusion)
	if status == "completed" {
		p.log.Info("INVESTIGATION-J: VERDICT 2 "+jobVerdict(status, conclusion), "jobId", job.JobID)
		return nil
	}
	return p.measureInheritance(ctx, job)
}

// awaitFixtureAssignment polls sess with one slot until the fixture's own job is assigned.
func (p *ssDeleteProbe) awaitFixtureAssignment(ctx context.Context, id int, sess *scaleset.RunnerScaleSetSession, job *ssDeleteJob) error {
	assigned, err := p.awaitAssignment(ctx, id, sess, job.RunID)
	if err != nil {
		return err
	}
	if assigned == nil {
		return fmt.Errorf("run %d was not assigned within %s", job.RunID, p.cfg.Timeout)
	}
	p.log.Info("INVESTIGATION-J: fixture job assigned", "runId", job.RunID, "jobId", job.JobID)
	return nil
}

// requireJobStatus fails unless the job still has the status reading n was about.
func (p *ssDeleteProbe) requireJobStatus(ctx context.Context, job *ssDeleteJob, want string, n int) error {
	status, conclusion, err := p.fetchJobStatus(ctx, job.JobID)
	if err != nil {
		return fmt.Errorf("read job %d after reading %d: %w", job.JobID, n, err)
	}
	if status != want {
		return fmt.Errorf("reading %d is invalid: the job is %s/%s, want %s", n, status, conclusion, want)
	}
	return nil
}

// readCounts samples every source for the window and reports, for each, whether its last
// answer was right for the state and when it became so.
func (p *ssDeleteProbe) readCounts(ctx context.Context, n int, state string, id int, right func(*jobCounts) bool) {
	deadline, cancel := context.WithTimeout(ctx, p.cfg.Window)
	defer cancel()
	start := time.Now()
	tallies := map[string]*countsTally{}
	for _, source := range countsSources {
		tallies[source] = &countsTally{}
	}
	record := func(source string, status int, counts *jobCounts, err error) {
		t, at := tallies[source], time.Since(start).Round(time.Millisecond)
		if err != nil {
			t.failed++
			p.log.Warn("INVESTIGATION-J: counts not read", "reading", n, "source", source, "status", status, "error", err)
			return
		}
		t.samples++
		t.last = counts
		if counts == nil {
			t.missing++
		}
		if right(counts) {
			if t.right++; t.right == 1 {
				t.firstRight = at
			}
		} else {
			t.lastWrong = at
		}
		if seen := counts.String(); seen != t.seen {
			t.seen = seen
			p.log.Info("INVESTIGATION-J: counts", "reading", n, "source", source, "after", at.String(), "counts", seen)
		}
	}
	for {
		// Not the window's context: one that ends mid-sample would leave a session open.
		p.sampleCounts(ctx, id, record)
		if !sleepCtx(deadline, p.cfg.Interval) {
			break
		}
	}
	for _, source := range countsSources {
		t := tallies[source]
		p.reading(n, t.verdict(right), "state", state, "source", source, "last", t.last.String(),
			"samples", t.samples, "right", t.right, "missing", t.missing, "failed", t.failed,
			"firstRight", t.firstRight.String(), "lastWrong", t.lastWrong.String())
	}
}

// sampleCounts reads each source once, inside a session it opens and closes.
func (p *ssDeleteProbe) sampleCounts(ctx context.Context, id int, record func(source string, status int, counts *jobCounts, err error)) {
	base := fmt.Sprintf("/_apis/runtime/runnerscalesets/%d", id)
	call := func(method, path string, body []byte, out any) (int, error) {
		status, resp, err := p.client.RawServiceCall(ctx, method, path, body)
		if err != nil {
			return 0, err
		}
		if status != http.StatusOK {
			return status, fmt.Errorf("HTTP %d", status)
		}
		return status, json.Unmarshal(resp, out)
	}

	var created struct {
		SessionID  string     `json:"sessionId"`
		Statistics *jobCounts `json:"statistics"`
	}
	status, err := call(http.MethodPost, base+"/sessions", []byte(`{"ownerName":"`+ssDeleteOwner+`"}`), &created)
	record(countsFromCreate, status, created.Statistics, err)
	if created.SessionID != "" {
		defer p.deleteSession(context.WithoutCancel(ctx), id, created.SessionID)
	}

	var byID struct {
		Statistics *jobCounts `json:"statistics"`
	}
	status, err = call(http.MethodGet, base, nil, &byID)
	record(countsFromID, status, byID.Statistics, err)

	var byName struct {
		Value []struct {
			ID         int        `json:"id"`
			Statistics *jobCounts `json:"statistics"`
		} `json:"value"`
	}
	status, err = call(http.MethodGet, "/_apis/runtime/runnerscalesets?name="+url.QueryEscape(p.cfg.ScaleSetName), nil, &byName)
	if err == nil && (len(byName.Value) != 1 || byName.Value[0].ID != id) {
		err = fmt.Errorf("the lookup by name returned %d scale sets, want only id %d", len(byName.Value), id)
	}
	if err != nil {
		record(countsFromName, status, nil, err)
	} else {
		record(countsFromName, status, byName.Value[0].Statistics, nil)
	}

	if created.SessionID == "" {
		record(countsFromRefresh, 0, nil, errors.New("no session to refresh"))
		return
	}
	var refreshed struct {
		Statistics *jobCounts `json:"statistics"`
	}
	status, err = call(http.MethodPatch, base+"/sessions/"+created.SessionID, nil, &refreshed)
	record(countsFromRefresh, status, refreshed.Statistics, err)
}
