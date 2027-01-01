package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/actions-gateway/github-actions-gateway/scaleset"
	"github.com/actions-gateway/github-actions-gateway/scaleset/scalesetstub"
)

// What these tests can and cannot establish. The stub deletes a scale set and keeps
// its runner records, and the REST job state below is whatever a test sets, so a
// green suite says the scenario stages each arm, reads its evidence, and reports the
// verdict that evidence supports. What github.com actually does is the live run's
// question, and the only one Investigation J exists to answer.

const ssDeleteTestJobID = 7001

// ssDeleteFixture is the stub plus the REST surface it lacks: the fixture workflow's
// runs, its one job, and a delete the test can make the service refuse.
type ssDeleteFixture struct {
	stub *scalesetstub.Stub
	url  string
	hc   *http.Client

	mu         sync.Mutex
	runID      int64
	status     string
	conclusion string
	// queueAfterRead moves the job to queued once its status has been read.
	queueAfterRead bool
	// enqueueOnCreate, when set, queues one job on the scale set of that name as
	// it is created, as a dispatched workflow would land on it.
	enqueueOnCreate string

	refuseDelete atomic.Bool
	// ignoreDelete answers the next delete 204 without deleting anything.
	ignoreDelete atomic.Bool
	// refuseDeleteWithSession refuses a delete for as long as a session is open.
	refuseDeleteWithSession atomic.Bool
	// loseJobsOnDelete stops a deleted scale set's jobs from going back to the queue.
	loseJobsOnDelete atomic.Bool
	stubJobID        atomic.Value // the last job enqueueOnCreate queued
	// repeatDeleteStatus, when set, answers a delete of a scale set already gone.
	repeatDeleteStatus atomic.Int32
	// allowSecondSession replaces the open session with a new one instead of refusing it.
	allowSecondSession atomic.Bool
	// hideQueued makes every refresh report no available jobs.
	hideQueued atomic.Bool
	// busyAfterEmptyPoll makes that many of the refreshes that directly follow a 202 poll,
	// once the run is cancelled, report an available job; negative is every one.
	busyAfterEmptyPoll atomic.Int64
	cancelled          atomic.Bool
	lastPollEmpty      atomic.Bool
	// refreshesSinceBusy counts the refreshes between the last of those and the delete.
	refreshesSinceBusy atomic.Int64
	deleted            atomic.Bool
	// sessionID is the open session's id. A delete naming another answers 404.
	sessionID atomic.Value
	// noMessageAfterDelete answers that many polls of a deleted scale set's queue 202
	// instead of 404; negative is every one.
	noMessageAfterDelete atomic.Int64
	// messageAfterDelete leaves message 7 on a deleted scale set's queue, ahead of those,
	// until a poll's cursor passes it.
	messageAfterDelete atomic.Bool
	// failDeleteAfterEffect deletes the scale set and answers 500.
	failDeleteAfterEffect atomic.Bool
	// twoJobs makes the fixture run list two jobs where the fixture defines one.
	twoJobs atomic.Bool
	// finishOnCancel concludes the job at the REST API when its run is cancelled.
	finishOnCancel atomic.Bool
	// failGetByID answers every fetch of a scale set by id 500.
	failGetByID atomic.Bool
	// counts, when set, picks the statistics a call answers with, given the job counts the
	// last session create read. nil leaves the statistics out.
	counts     func(source string, now jobCounts) *jobCounts
	lastCounts jobCounts // guarded by mu
}

// answerCounts serves the stub's answer with the statistics counts picks for source.
func (f *ssDeleteFixture) answerCounts(w http.ResponseWriter, r *http.Request, source string) {
	if f.counts == nil {
		f.stub.Handler().ServeHTTP(w, r)
		return
	}
	rec := httptest.NewRecorder()
	f.stub.Handler().ServeHTTP(rec, r)
	w.WriteHeader(rec.Code)
	var body map[string]any
	if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &body) != nil {
		_, _ = w.Write(rec.Body.Bytes())
		return
	}
	object := body
	if sets, ok := body["value"].([]any); ok {
		if len(sets) == 0 {
			_, _ = w.Write(rec.Body.Bytes())
			return
		}
		object = sets[0].(map[string]any)
	}
	f.mu.Lock()
	if source == countsFromCreate {
		raw, _ := json.Marshal(object["statistics"])
		f.lastCounts = jobCounts{}
		_ = json.Unmarshal(raw, &f.lastCounts)
	}
	now := f.lastCounts
	f.mu.Unlock()
	delete(object, "statistics")
	if c := f.counts(source, now); c != nil {
		stats := map[string]int{}
		for name, n := range map[string]*int{"totalAvailableJobs": c.Available, "totalAssignedJobs": c.Assigned, "totalRunningJobs": c.Running} {
			if n != nil {
				stats[name] = *n
			}
		}
		object["statistics"] = stats
	}
	_ = json.NewEncoder(w).Encode(body)
}

func newSSDeleteFixture(t *testing.T) *ssDeleteFixture {
	t.Helper()
	f := &ssDeleteFixture{status: "queued"}
	f.stub = scalesetstub.New(func(*http.Request) string { return f.url })
	// The drained arm reads its counts from a refresh.
	f.stub.CountJobsOnRefresh(true)
	f.stub.SetInstallationToken(installToken)
	f.stub.SetPollTimeout(50 * time.Millisecond)

	mux := http.NewServeMux()
	mux.HandleFunc("GET /repos/{owner}/{repo}/actions/workflows/{wf}/runs", func(w http.ResponseWriter, _ *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		if f.runID == 0 {
			_, _ = fmt.Fprint(w, `{"workflow_runs":[]}`)
			return
		}
		_, _ = fmt.Fprintf(w, `{"workflow_runs":[{"id":%d}]}`, f.runID)
	})
	mux.HandleFunc("GET /repos/{owner}/{repo}/actions/runs/{runid}/jobs", func(w http.ResponseWriter, _ *http.Request) {
		if f.twoJobs.Load() {
			_, _ = fmt.Fprintf(w, `{"jobs":[{"id":%d},{"id":%d}]}`, ssDeleteTestJobID, ssDeleteTestJobID+1)
			return
		}
		_, _ = fmt.Fprintf(w, `{"jobs":[{"id":%d}]}`, ssDeleteTestJobID)
	})
	mux.HandleFunc("GET /repos/{owner}/{repo}/actions/jobs/{jobid}", func(w http.ResponseWriter, _ *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		_, _ = fmt.Fprintf(w, `{"status":%q,"conclusion":%q}`, f.status, f.conclusion)
		if f.queueAfterRead {
			f.status, f.queueAfterRead = "queued", false
		}
	})
	mux.HandleFunc("POST /_apis/runtime/runnerscalesets", func(w http.ResponseWriter, r *http.Request) {
		f.stub.Handler().ServeHTTP(w, r)
		if id, ok := f.stub.ScaleSetIDByName(f.enqueueOnCreate); ok {
			f.stubJobID.Store(f.stub.Enqueue(id).JobID)
		}
	})
	mux.HandleFunc("GET /_apis/runtime/runnerscalesets/{id}", func(w http.ResponseWriter, r *http.Request) {
		if f.failGetByID.Load() {
			http.Error(w, `{"message":"broken"}`, http.StatusInternalServerError)
			return
		}
		f.answerCounts(w, r, countsFromID)
	})
	mux.HandleFunc("GET /_apis/runtime/runnerscalesets", func(w http.ResponseWriter, r *http.Request) {
		f.answerCounts(w, r, countsFromName)
	})
	mux.HandleFunc("DELETE /_apis/runtime/runnerscalesets/{id}", func(w http.ResponseWriter, r *http.Request) {
		f.deleted.Store(true)
		if f.refuseDelete.CompareAndSwap(true, false) {
			http.Error(w, `{"message":"scale set has jobs"}`, http.StatusConflict)
			return
		}
		id, _ := strconv.Atoi(r.PathValue("id"))
		if f.refuseDeleteWithSession.Load() && f.stub.HasActiveSession(id) {
			http.Error(w, `{"message":"scale set has a session"}`, http.StatusConflict)
			return
		}
		if _, ok := f.stub.ScaleSetGroupID(id); !ok && f.repeatDeleteStatus.Load() != 0 {
			w.WriteHeader(int(f.repeatDeleteStatus.Load()))
			return
		}
		if f.ignoreDelete.CompareAndSwap(true, false) {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		if f.failDeleteAfterEffect.CompareAndSwap(true, false) {
			f.stub.Handler().ServeHTTP(httptest.NewRecorder(), r)
			http.Error(w, `{"message":"broken after the delete"}`, http.StatusInternalServerError)
			return
		}
		if f.loseJobsOnDelete.Load() && !f.stub.DropAssignedJob(id, f.stubJobID.Load().(string)) {
			t.Error("no assigned job to lose at the delete")
		}
		f.stub.Handler().ServeHTTP(w, r)
	})
	mux.HandleFunc("POST /repos/{owner}/{repo}/actions/runs/{runid}/cancel", func(w http.ResponseWriter, r *http.Request) {
		f.stub.Handler().ServeHTTP(w, r)
		f.cancelled.Store(true)
		if f.finishOnCancel.Load() {
			f.setJob("completed", "cancelled")
		}
	})
	mux.HandleFunc("GET /queue/{id}/message", func(w http.ResponseWriter, r *http.Request) {
		id, _ := strconv.Atoi(r.PathValue("id"))
		if _, ok := f.stub.ScaleSetGroupID(id); !ok {
			if f.messageAfterDelete.Load() && r.URL.Query().Get("lastMessageId") != "7" {
				_, _ = fmt.Fprint(w, `{"messageId":7,"messageType":"RunnerScaleSetJobMessages","body":"[]"}`)
				return
			}
			if n := f.noMessageAfterDelete.Load(); n != 0 {
				f.noMessageAfterDelete.Store(max(n-1, -1))
				w.WriteHeader(http.StatusAccepted)
				return
			}
			w.WriteHeader(http.StatusNotFound)
			return
		}
		rec := httptest.NewRecorder()
		f.stub.Handler().ServeHTTP(rec, r)
		f.lastPollEmpty.Store(rec.Code == http.StatusAccepted)
		w.WriteHeader(rec.Code)
		_, _ = w.Write(rec.Body.Bytes())
	})
	mux.HandleFunc("POST /_apis/runtime/runnerscalesets/{id}/sessions", func(w http.ResponseWriter, r *http.Request) {
		id, _ := strconv.Atoi(r.PathValue("id"))
		if f.allowSecondSession.Load() && f.stub.HasActiveSession(id) {
			f.stub.DropSession(id)
		}
		rec := httptest.NewRecorder()
		f.answerCounts(rec, r, countsFromCreate)
		var out scaleset.RunnerScaleSetSession
		if rec.Code == http.StatusOK && json.Unmarshal(rec.Body.Bytes(), &out) == nil {
			f.sessionID.Store(out.SessionID)
		}
		w.WriteHeader(rec.Code)
		_, _ = w.Write(rec.Body.Bytes())
	})
	mux.HandleFunc("DELETE /_apis/runtime/runnerscalesets/{id}/sessions/{sid}", func(w http.ResponseWriter, r *http.Request) {
		if f.sessionID.Load() != r.PathValue("sid") {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		f.stub.Handler().ServeHTTP(w, r)
	})
	mux.HandleFunc("PATCH /_apis/runtime/runnerscalesets/{id}/sessions/{sid}", func(w http.ResponseWriter, r *http.Request) {
		var busy bool
		if n := f.busyAfterEmptyPoll.Load(); n != 0 && f.cancelled.Load() && f.lastPollEmpty.Swap(false) {
			busy = true
			f.busyAfterEmptyPoll.Store(max(n-1, -1))
			f.refreshesSinceBusy.Store(0)
		} else if !f.deleted.Load() {
			f.refreshesSinceBusy.Add(1)
		}
		if !f.hideQueued.Load() && !busy {
			f.answerCounts(w, r, countsFromRefresh)
			return
		}
		rec := httptest.NewRecorder()
		f.stub.Handler().ServeHTTP(rec, r)
		var out scaleset.RunnerScaleSetSession
		if rec.Code == http.StatusOK && json.Unmarshal(rec.Body.Bytes(), &out) == nil && out.Statistics != nil {
			out.Statistics.TotalAvailableJobs = 0
			if busy {
				out.Statistics.TotalAvailableJobs = 1
			}
			_ = json.NewEncoder(w).Encode(out)
			return
		}
		w.WriteHeader(rec.Code)
	})
	mux.Handle("/", f.stub.Handler())

	srv := httptest.NewUnstartedServer(mux)
	f.url = "http://" + srv.Listener.Addr().String()
	srv.Start()
	t.Cleanup(func() {
		f.stub.Close()
		srv.Close()
	})
	f.hc = srv.Client()
	return f
}

func (f *ssDeleteFixture) setJob(status, conclusion string) {
	f.mu.Lock()
	f.status, f.conclusion = status, conclusion
	f.mu.Unlock()
}

func (f *ssDeleteFixture) setRun(id int64) {
	f.mu.Lock()
	f.runID = id
	f.mu.Unlock()
}

func newSSDeleteProbeForTest(t *testing.T, f *ssDeleteFixture, arm string, log *bytes.Buffer) *ssDeleteProbe {
	t.Helper()
	cfg := ssDeleteConfig{
		RepoURL:      "https://github.com/test-org/test-repo",
		Owner:        "test-org",
		Repo:         "test-repo",
		Arm:          arm,
		ScaleSetName: "gag-q1344-ssdelete",
		GroupName:    "Default",
		WorkflowFile: "q1344-ssdelete-probe.yml",
		Timeout:      time.Second,
		Window:       200 * time.Millisecond,
		Interval:     20 * time.Millisecond,
		Recreate:     true,
	}
	p, err := newSSDeleteProbe(slog.New(slog.NewTextHandler(log, nil)), cfg,
		staticTokenProvider{token: installToken}, f.url, f.hc, f.hc)
	if err != nil {
		t.Fatalf("newSSDeleteProbe: %v", err)
	}
	return p
}

func requireLog(t *testing.T, log, want string) {
	t.Helper()
	if !strings.Contains(log, want) {
		t.Fatalf("log lacks %q:\n%s", want, log)
	}
}

func refuteLog(t *testing.T, log, unwanted string) {
	t.Helper()
	if strings.Contains(log, unwanted) {
		t.Fatalf("log carries %q:\n%s", unwanted, log)
	}
}

// requireNoScaleSet asserts cleanup left nothing registered under the name.
func requireNoScaleSet(t *testing.T, f *ssDeleteFixture, name string) {
	t.Helper()
	if id, ok := f.stub.ScaleSetIDByName(name); ok {
		t.Fatalf("scale set %q (id %d) still registered after the run", name, id)
	}
}

func TestParseSSDeleteConfig(t *testing.T) {
	env := func(over map[string]string) func(string) string {
		m := map[string]string{
			"GITHUB_APP_ID":              "42",
			"GITHUB_APP_INSTALLATION_ID": "99",
			"GITHUB_APP_PRIVATE_KEY":     "-----BEGIN TEST PEM-----\nnot-a-key\n-----END TEST PEM-----",
			"GITHUB_ORG_URL":             "https://github.com/test-org/test-repo",
		}
		for k, v := range over {
			m[k] = v
		}
		return func(k string) string { return m[k] }
	}

	cfg, err := parseSSDeleteConfig(env(nil))
	if err != nil {
		t.Fatalf("defaults: %v", err)
	}
	if cfg.Arm != ssDeleteArmQueued || cfg.ScaleSetName != "gag-q1344-ssdelete" ||
		cfg.WorkflowFile != "q1344-ssdelete-probe.yml" || !cfg.Recreate ||
		cfg.Window != 20*time.Minute || cfg.Owner != "test-org" || cfg.Repo != "test-repo" {
		t.Fatalf("defaults = %+v", cfg)
	}
	if cfg, err = parseSSDeleteConfig(env(map[string]string{"PROBE_SSDELETE_RECREATE": "false"})); err != nil || cfg.Recreate {
		t.Fatalf("PROBE_SSDELETE_RECREATE=false: recreate=%v err=%v", cfg.Recreate, err)
	}
	for _, arm := range []string{ssDeleteArmCounts, ssDeleteArmUnstarted} {
		if cfg, err := parseSSDeleteConfig(env(map[string]string{"PROBE_SSDELETE_ARM": arm})); err != nil || cfg.Arm != arm {
			t.Fatalf("arm %q parsed as %q, %v", arm, cfg.Arm, err)
		}
	}
	if _, err := parseSSDeleteConfig(env(map[string]string{"PROBE_SSDELETE_ARM": "drain"})); err == nil {
		t.Fatal("an unknown arm parsed")
	}
	for name, over := range map[string]map[string]string{
		"org URL, not a repository": {"GITHUB_ORG_URL": "https://github.com/test-org"},
		"non-numeric app id":        {"GITHUB_APP_ID": "abc"},
		"non-numeric installation":  {"GITHUB_APP_INSTALLATION_ID": "abc"},
		"missing private key":       {"GITHUB_APP_PRIVATE_KEY": ""},
		"missing repository URL":    {"GITHUB_ORG_URL": ""},
		"JIT file on another arm":   {"PROBE_SSDELETE_JITCONFIG_FILE": "jit"},
		"bad timeout":               {"PROBE_SSDELETE_TIMEOUT": "soon"},
		"bad window":                {"PROBE_SSDELETE_WINDOW": "soon"},
		"bad interval":              {"PROBE_SSDELETE_INTERVAL": "soon"},
	} {
		if _, err := parseSSDeleteConfig(env(over)); err == nil {
			t.Errorf("%s: parsed, want an error", name)
		}
	}
}

// The queued arm with a job the delete leaves queued, and a successor that receives
// nothing: every measurement reports from its own reading, and cleanup leaves no
// scale set behind, the re-created one included.
func TestSSDelete_QueuedArm_JobLeftQueued_NotInherited(t *testing.T) {
	f := newSSDeleteFixture(t)
	f.setRun(555)
	var log bytes.Buffer
	p := newSSDeleteProbeForTest(t, f, ssDeleteArmQueued, &log)

	if err := p.run(context.Background()); err != nil {
		t.Fatalf("run: %v\n%s", err, log.String())
	}
	out := log.String()
	requireLog(t, out, "VERDICT 1 "+verdictSSDeleteAccepted)
	requireLog(t, out, "VERDICT 2 "+verdictJobNotConcluded+" (queued)")
	requireLog(t, out, "VERDICT 4 "+verdictJobNotInherited)
	refuteLog(t, out, "VERDICT 3")
	requireNoScaleSet(t, f, "gag-q1344-ssdelete")
	if !hasCall(f.stub.Calls(), "cancel-run") {
		t.Fatalf("cleanup never cancelled the fixture run: %v", f.stub.Calls())
	}
}

// A successor that receives the deleted scale set's run reports JOB-INHERITED. The
// delivery is matched on the run, so the verdict turns on WHICH job arrived.
func TestSSDelete_QueuedArm_SuccessorInheritsJob(t *testing.T) {
	f := newSSDeleteFixture(t)
	f.setRun(555)
	var log bytes.Buffer
	p := newSSDeleteProbeForTest(t, f, ssDeleteArmQueued, &log)
	p.afterDelete = func() {
		f.stub.SeedMessage([]scaleset.JobMessage{{
			MessageType: scaleset.MessageTypeJobAssigned, JobID: "job-other",
			OwnerName: "test-org", RepositoryName: "test-repo", WorkflowRunID: 556,
		}, {
			MessageType: scaleset.MessageTypeJobAssigned, JobID: "job-555",
			OwnerName: "test-org", RepositoryName: "test-repo", WorkflowRunID: 555,
		}})
	}

	if err := p.run(context.Background()); err != nil {
		t.Fatalf("run: %v\n%s", err, log.String())
	}
	out := log.String()
	requireLog(t, out, "assignment for another run ignored")
	requireLog(t, out, "VERDICT 4 "+verdictJobInherited)
	requireLog(t, out, "jobId=job-555")
	requireNoScaleSet(t, f, "gag-q1344-ssdelete")
}

// The assigned arm: the job is assigned through a real session, a JIT runner record
// is minted for it, and the session is gone before T0. A record the stub keeps reads
// RUNNER-LEFT, a job that concludes skips measurement 4, and cleanup deregisters the
// record. It runs on both assignment flows: dotcom's direct assignment, and the GHES
// offer the probe has to acquire first.
func TestSSDelete_AssignedArm_RunnerLeft_JobConcluded(t *testing.T) {
	for _, ghes := range []bool{false, true} {
		t.Run(fmt.Sprintf("ghes=%v", ghes), func(t *testing.T) {
			f := newSSDeleteFixture(t)
			if ghes {
				f.stub.EnableGHESAcquireFlow()
			}
			var log bytes.Buffer
			p := newSSDeleteProbeForTest(t, f, ssDeleteArmAssigned, &log)
			p.afterDelete = func() { f.setJob("completed", "cancelled") }
			f.enqueueOnCreate = p.cfg.ScaleSetName

			if err := p.run(context.Background()); err != nil {
				t.Fatalf("run: %v\n%s", err, log.String())
			}
			out := log.String()
			if ghes {
				requireLog(t, out, "acquired offered jobs")
			}
			requireLog(t, out, "runner record registered")
			requireLog(t, out, "VERDICT 1 "+verdictSSDeleteAccepted)
			requireLog(t, out, "VERDICT 2 "+verdictJobConcluded+" (cancelled)")
			requireLog(t, out, "VERDICT 3 "+verdictRunnerLeft)
			refuteLog(t, out, "VERDICT 4")
			if got := f.stub.RegisteredRunners(); len(got) != 0 {
				t.Fatalf("cleanup left runner records: %v", got)
			}
			requireNoScaleSet(t, f, "gag-q1344-ssdelete")
		})
	}
}

// With no fixture dispatched, both arms fail naming the workflow rather than
// measuring a delete with no job on the scale set, and still clean up.
func TestSSDelete_NoFixtureJob_FailsAndCleansUp(t *testing.T) {
	for _, arm := range []string{ssDeleteArmQueued, ssDeleteArmAssigned} {
		t.Run(arm, func(t *testing.T) {
			f := newSSDeleteFixture(t)
			var log bytes.Buffer
			p := newSSDeleteProbeForTest(t, f, arm, &log)
			p.cfg.Timeout = 200 * time.Millisecond

			err := p.run(context.Background())
			if err == nil || !strings.Contains(err.Error(), "q1344-ssdelete-probe.yml") {
				t.Fatalf("run = %v; want a failure naming the fixture workflow", err)
			}
			refuteLog(t, log.String(), "VERDICT")
			requireNoScaleSet(t, f, "gag-q1344-ssdelete")
		})
	}
}

// A queued job is waited for: a fixture job not yet queued is not taken as staged.
func TestSSDelete_QueuedArm_WaitsForQueuedStatus(t *testing.T) {
	f := newSSDeleteFixture(t)
	f.setRun(555)
	f.setJob("waiting", "")
	var log bytes.Buffer
	p := newSSDeleteProbeForTest(t, f, ssDeleteArmQueued, &log)
	p.cfg.Recreate = false
	f.queueAfterRead = true

	if err := p.run(context.Background()); err != nil {
		t.Fatalf("run: %v\n%s", err, log.String())
	}
	out := log.String()
	requireLog(t, out, "fixture job not queued yet")
	requireLog(t, out, "jobStatus=queued")
	refuteLog(t, out, "VERDICT 4")
}

// A delete that answers success while the scale set is still registered stops the
// run: the later measurements would be about a scale set that still exists.
func TestSSDelete_DeleteWithoutEffect_Stops(t *testing.T) {
	f := newSSDeleteFixture(t)
	f.setRun(555)
	f.ignoreDelete.Store(true)
	var log bytes.Buffer
	p := newSSDeleteProbeForTest(t, f, ssDeleteArmQueued, &log)

	if err := p.run(context.Background()); err != nil {
		t.Fatalf("run: %v\n%s", err, log.String())
	}
	out := log.String()
	requireLog(t, out, "VERDICT 1 "+verdictSSDeleteNoEffect)
	refuteLog(t, out, "VERDICT 2")
	requireNoScaleSet(t, f, "gag-q1344-ssdelete")
}

// A fixture run with more than one job is refused: the verdicts follow one job.
func TestSSDelete_RunWithTwoJobs_Refused(t *testing.T) {
	f := newSSDeleteFixture(t)
	f.setRun(555)
	f.twoJobs.Store(true)
	var log bytes.Buffer
	p := newSSDeleteProbeForTest(t, f, ssDeleteArmAssigned, &log)
	f.enqueueOnCreate = p.cfg.ScaleSetName

	err := p.run(context.Background())
	if err == nil || !strings.Contains(err.Error(), "has 2 jobs") {
		t.Fatalf("run = %v; want a refusal of the two-job run", err)
	}
	requireNoScaleSet(t, f, "gag-q1344-ssdelete")
}

func TestShortID(t *testing.T) {
	if got := shortID("1b2c3d4e-5f60-7182-93a4-b5c6d7e8f901"); got != "1b2c3d4e" {
		t.Errorf("shortID(uuid) = %q", got)
	}
	if got := shortID("ab-c"); got != "abc" {
		t.Errorf("shortID(short) = %q", got)
	}
}

// A refused delete stops the run at measurement 1, since every later measurement is
// about a deleted scale set, and cleanup still removes it.
func TestSSDelete_DeleteRefused_StopsAndCleansUp(t *testing.T) {
	f := newSSDeleteFixture(t)
	f.setRun(555)
	f.refuseDelete.Store(true)
	var log bytes.Buffer
	p := newSSDeleteProbeForTest(t, f, ssDeleteArmQueued, &log)

	if err := p.run(context.Background()); err != nil {
		t.Fatalf("run: %v\n%s", err, log.String())
	}
	out := log.String()
	requireLog(t, out, "VERDICT 1 "+verdictSSDeleteRefused)
	refuteLog(t, out, "VERDICT 2")
	requireNoScaleSet(t, f, "gag-q1344-ssdelete")
}

// A scale set already registered under the name is refused rather than reused.
func TestSSDelete_RefusesExistingScaleSet(t *testing.T) {
	f := newSSDeleteFixture(t)
	f.stub.AddScaleSet("gag-q1344-ssdelete", 1)
	var log bytes.Buffer
	p := newSSDeleteProbeForTest(t, f, ssDeleteArmQueued, &log)

	err := p.run(context.Background())
	if err == nil || !strings.Contains(err.Error(), "already registered") {
		t.Fatalf("run = %v; want a refusal naming the registered scale set", err)
	}
}

func TestSSDelete_Verdicts(t *testing.T) {
	for _, tc := range []struct{ status, conclusion, want string }{
		{"completed", "failure", verdictJobConcluded + " (failure)"},
		{"queued", "", verdictJobNotConcluded + " (queued)"},
		{"in_progress", "", verdictJobNotConcluded + " (in_progress)"},
		{"", "", verdictJobNotConcluded + " (never read)"},
	} {
		if got := jobVerdict(tc.status, tc.conclusion); got != tc.want {
			t.Errorf("jobVerdict(%q, %q) = %q; want %q", tc.status, tc.conclusion, got, tc.want)
		}
	}
	if runnerVerdict(true) != verdictRunnerRemoved || runnerVerdict(false) != verdictRunnerLeft {
		t.Error("runnerVerdict swapped")
	}
}

func hasCall(calls []string, prefix string) bool {
	for _, c := range calls {
		if strings.HasPrefix(c, prefix) {
			return true
		}
	}
	return false
}

// newDrainedProbe is a drained-arm probe whose fixture job is queued at the scale set and
// at the REST API, on the run the stub gave it.
func newDrainedProbe(t *testing.T, log *bytes.Buffer) (*ssDeleteFixture, *ssDeleteProbe) {
	t.Helper()
	f := newSSDeleteFixture(t)
	p := newSSDeleteProbeForTest(t, f, ssDeleteArmDrained, log)
	f.enqueueOnCreate = p.cfg.ScaleSetName
	f.setRun(900001) // the stub's first job
	return f, p
}

func runDrainedProbe(t *testing.T, p *ssDeleteProbe, log *bytes.Buffer) string {
	t.Helper()
	if err := p.run(context.Background()); err != nil {
		t.Fatalf("run: %v\n%s", err, log.String())
	}
	return log.String()
}

func TestSSDelete_DrainedArm_ReadsAnEmptyScaleSet(t *testing.T) {
	var log bytes.Buffer
	f, p := newDrainedProbe(t, &log)
	f.repeatDeleteStatus.Store(http.StatusNotFound)

	out := runDrainedProbe(t, p, &log)
	requireLog(t, out, "READING 1 "+verdictQueuedCounted)
	requireLog(t, out, "READING 2 "+verdictSecondRefused)
	requireLog(t, out, "DRAINED")
	requireLog(t, out, "READING 3 "+verdictSSDeleteAccepted)
	requireLog(t, out, "READING 4 "+verdictSecondDelete404)
	requireLog(t, out, "READING 6 DELETED-SCALE-SET-ANSWERS")
	requireLog(t, out, "noMessagePolls=0")
	requireLog(t, out, "READING 1 "+verdictQueuedCounted+"\" available=1 assigned=0")
	refuteLog(t, out, "READING 5")
	if strings.Contains(out[strings.Index(out, "READING 6"):], "accepted") {
		t.Fatalf("reading 6 reports a call on the deleted scale set as accepted:\n%s", out)
	}
	requireNoScaleSet(t, f, p.cfg.ScaleSetName)
}

// Each reading reports the other answer when GitHub gives it.
func TestSSDelete_DrainedArm_OtherAnswers(t *testing.T) {
	for _, tc := range []struct {
		name         string
		set          func(*ssDeleteFixture)
		want, refute string
	}{
		{"queued job not counted", func(f *ssDeleteFixture) { f.hideQueued.Store(true) },
			"READING 1 " + verdictQueuedNotCounted, "READING 1 " + verdictQueuedCounted},
		{"second session accepted", func(f *ssDeleteFixture) { f.allowSecondSession.Store(true) },
			"READING 2 " + verdictSecondAccepted, "READING 2 " + verdictSecondRefused},
		{"delete refused with the session open", func(f *ssDeleteFixture) { f.refuseDeleteWithSession.Store(true) },
			"READING 3 " + verdictDeleteAfterClose, "READING 6"},
		{"second delete accepted", func(*ssDeleteFixture) {},
			"READING 4 " + verdictSecondDeleteOK, "READING 4 " + verdictSecondDelete404},
		{"second delete refused", func(f *ssDeleteFixture) { f.repeatDeleteStatus.Store(http.StatusBadRequest) },
			"READING 4 " + verdictSecondDeleteOther, "READING 4 " + verdictSecondDelete404},
		{"delete done but answered with an error", func(f *ssDeleteFixture) { f.failDeleteAfterEffect.Store(true) },
			"READING 3 " + verdictSSDeleteAccepted, "READING 3 " + verdictSSDeleteAccepted + "\" scaleSetId=1 answer=accepted"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var log bytes.Buffer
			f, p := newDrainedProbe(t, &log)
			p.cfg.Timeout = 500 * time.Millisecond
			tc.set(f)
			out := runDrainedProbe(t, p, &log)
			requireLog(t, out, tc.want)
			refuteLog(t, out, tc.refute)
			requireNoScaleSet(t, f, p.cfg.ScaleSetName)
		})
	}
}

// Reading 6 tells a queue that starts refusing after some empty polls from one that never
// does.
func TestSSDelete_DrainedArm_PollsADeletedQueueUntilItRefuses(t *testing.T) {
	for _, tc := range []struct {
		name         string
		message      bool
		noMessage    int64
		want, refute string
	}{
		{"refuses on the third poll", false, 2, "noMessagePolls=2 messages=0 ", pollNeverRefused},
		{"never refuses", false, -1, pollNeverRefused, "noMessagePolls=0 "},
		{"delivers a message, then refuses", true, 2, "noMessagePolls=2 messages=1 ", pollNeverRefused},
		{"delivers a message, then never refuses", true, -1, pollNeverRefused, "messages=0 "},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var log bytes.Buffer
			f, p := newDrainedProbe(t, &log)
			p.cfg.Timeout = 500 * time.Millisecond
			f.noMessageAfterDelete.Store(tc.noMessage)
			f.messageAfterDelete.Store(tc.message)
			out := runDrainedProbe(t, p, &log)
			reading := out[strings.Index(out, "READING 6"):]
			requireLog(t, reading, tc.want)
			refuteLog(t, reading, tc.refute)
		})
	}
}

// A job that turns up between the two zero readings keeps the scale set.
func TestSSDelete_DrainedArm_NeedsTheSecondZeroReading(t *testing.T) {
	var log bytes.Buffer
	f, p := newDrainedProbe(t, &log)
	f.busyAfterEmptyPoll.Store(1)

	requireLog(t, runDrainedProbe(t, p, &log), "DRAINED")
	if f.busyAfterEmptyPoll.Load() != 0 {
		t.Fatal("no refresh reported the job")
	}
	// Two more readings and the one before the delete.
	if got := f.refreshesSinceBusy.Load(); got != 3 {
		t.Fatalf("%d refreshes between the busy reading and the delete, want 3", got)
	}
}

// An early error closes the session reading 2 left open, not the one it replaced.
func TestSSDelete_DrainedArm_ClosesAReplacedSession(t *testing.T) {
	var log bytes.Buffer
	f, p := newDrainedProbe(t, &log)
	p.cfg.Timeout = 300 * time.Millisecond
	f.allowSecondSession.Store(true)
	f.refuseDeleteWithSession.Store(true)
	f.busyAfterEmptyPoll.Store(-1)

	if err := p.run(context.Background()); err == nil {
		t.Fatal("run succeeded with a queue that never emptied")
	}
	requireNoScaleSet(t, f, p.cfg.ScaleSetName)
}

// With no job left queued, a zero count says nothing about how GitHub counts one.
func TestSSDelete_DrainedArm_ReadingOneNeedsAQueuedJob(t *testing.T) {
	var log bytes.Buffer
	f, p := newDrainedProbe(t, &log)
	p.cfg.Timeout = 300 * time.Millisecond
	f.hideQueued.Store(true)
	time.AfterFunc(150*time.Millisecond, func() { f.setJob("completed", "cancelled") })

	out := runDrainedProbe(t, p, &log)
	requireLog(t, out, "READING 1 "+verdictUnreadable)
}

// A delete that is refused with and without a session still reports both, and cleanup
// removes what is left.
func TestSSDelete_DrainedArm_IgnoredDelete(t *testing.T) {
	var log bytes.Buffer
	f, p := newDrainedProbe(t, &log)
	f.ignoreDelete.Store(true)

	out := runDrainedProbe(t, p, &log)
	requireLog(t, out, "READING 3 "+verdictSSDeleteNoEffect)
	requireLog(t, out, "READING 3 "+verdictDeleteAfterClose)
	requireNoScaleSet(t, f, p.cfg.ScaleSetName)
}

func TestSSDelete_DrainedArm_RunningJob(t *testing.T) {
	for _, tc := range []struct{ name, status, conclusion, want string }{
		{"survives", "completed", "success", verdictRunningSurvived},
		{"ended", "completed", "failure", verdictRunningEnded},
		{"unresolved", "in_progress", "", verdictRunningOpen},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var log bytes.Buffer
			f, p := newDrainedProbe(t, &log)
			p.cfg.JITConfigFile = filepath.Join(t.TempDir(), "jit")
			p.afterJITConfig = func() {
				info, err := os.Stat(p.cfg.JITConfigFile)
				if err != nil || info.Mode().Perm() != 0o600 {
					t.Errorf("JIT config file = %v, %v; want mode 0600", info, err)
				}
				f.setJob("in_progress", "")
				time.AfterFunc(100*time.Millisecond, func() { f.setJob(tc.status, tc.conclusion) })
			}
			p.cfg.Window = 400 * time.Millisecond

			out := runDrainedProbe(t, p, &log)
			requireLog(t, out, "fixture job running")
			requireLog(t, out, "READING 3 "+verdictSSDeleteAccepted)
			requireLog(t, out, "READING 5 "+tc.want)
			refuteLog(t, out, "DRAINED")
			if _, err := os.Stat(p.cfg.JITConfigFile); !os.IsNotExist(err) {
				t.Errorf("the JIT config file outlived the run: %v", err)
			}
			requireNoScaleSet(t, f, p.cfg.ScaleSetName)
		})
	}
}

// The probe neither writes a credential into a file it did not create nor removes it.
func TestSSDelete_DrainedArm_LeavesAnExistingFileAlone(t *testing.T) {
	var log bytes.Buffer
	f, p := newDrainedProbe(t, &log)
	p.cfg.JITConfigFile = filepath.Join(t.TempDir(), "jit")
	if err := os.WriteFile(p.cfg.JITConfigFile, []byte("mine"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := p.run(context.Background()); err == nil {
		t.Fatal("run accepted a JIT config path that already exists")
	}
	if got, err := os.ReadFile(p.cfg.JITConfigFile); err != nil || string(got) != "mine" {
		t.Fatalf("file = %q, %v; want it untouched", got, err)
	}
	requireNoScaleSet(t, f, p.cfg.ScaleSetName)
}
