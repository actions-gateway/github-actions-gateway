package main

import (
	"bytes"
	"context"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/actions-gateway/github-actions-gateway/scaleset"
)

// newCountsProbe is a counts-arm probe whose fixture job is queued when the probe asks for
// it, and whose REST status follows the cancel.
func newCountsProbe(t *testing.T, log *bytes.Buffer) (*ssDeleteFixture, *ssDeleteProbe) {
	t.Helper()
	f := newSSDeleteFixture(t)
	p := newSSDeleteProbeForTest(t, f, ssDeleteArmCounts, log)
	p.beforeFixture = func() {
		id, ok := f.stub.ScaleSetIDByName(p.cfg.ScaleSetName)
		if !ok {
			t.Error("the job was asked for before the scale set existed")
		}
		f.stub.Enqueue(id)
		f.setRun(900001) // the stub's first job
	}
	f.finishOnCancel.Store(true)
	return f, p
}

// requireReading asserts reading n's line for source carries every one of want.
func requireReading(t *testing.T, log string, n int, source string, want ...string) {
	t.Helper()
	for line := range strings.SplitSeq(log, "\n") {
		if strings.Contains(line, fmt.Sprintf("READING %d ", n)) && strings.Contains(line, "source="+source+" ") {
			for _, w := range want {
				requireLog(t, line, w)
			}
			return
		}
	}
	t.Fatalf("no reading %d for %s:\n%s", n, source, log)
}

func TestSSDelete_CountsArm_ReadsEverySourceInEveryState(t *testing.T) {
	var log bytes.Buffer
	f, p := newCountsProbe(t, &log)
	f.counts = func(source string, now jobCounts) *jobCounts {
		if source == countsFromRefresh {
			return nil
		}
		return &now
	}

	out := runDrainedProbe(t, p, &log)
	for _, source := range []string{countsFromCreate, countsFromID, countsFromName} {
		requireReading(t, out, 7, source, verdictCountsRight, "available=0 assigned=0", "failed=0")
		requireReading(t, out, 8, source, verdictCountsRight, "available=1 assigned=0", "failed=0")
		requireReading(t, out, 9, source, verdictCountsRight, "available=0 assigned=1", "failed=0")
		requireReading(t, out, 10, source, verdictCountsRight, "available=0 assigned=0", "failed=0")
	}
	for n := 7; n <= 10; n++ {
		requireReading(t, out, n, countsFromRefresh, verdictCountsMissing, "last=none", "right=0", "failed=0")
	}
	requireNoScaleSet(t, f, p.cfg.ScaleSetName)
	if !hasCall(f.stub.Calls(), "cancel-run") {
		t.Fatal("the fixture run was never cancelled")
	}
}

// A field GitHub leaves out is never read as a zero.
func TestSSDelete_CountsArm_MissingFieldIsNotZero(t *testing.T) {
	var log bytes.Buffer
	f, p := newCountsProbe(t, &log)
	f.counts = func(source string, now jobCounts) *jobCounts {
		switch source {
		case countsFromID:
			now.Assigned = nil
		case countsFromName:
			now.Available = nil
		}
		return &now
	}

	out := runDrainedProbe(t, p, &log)
	for _, n := range []int{7, 10} {
		requireReading(t, out, n, countsFromCreate, verdictCountsRight)
		requireReading(t, out, n, countsFromID, verdictCountsWrong, "assigned=missing")
		requireReading(t, out, n, countsFromName, verdictCountsWrong, "available=missing")
	}
}

// A count that lags is timed, and one that is stale for the whole window is wrong.
func TestSSDelete_CountsArm_TimesALateCount(t *testing.T) {
	var log bytes.Buffer
	f, p := newCountsProbe(t, &log)
	var assignedReads atomic.Int64
	f.counts = func(source string, now jobCounts) *jobCounts {
		one, zero := 1, 0
		stale := &jobCounts{Available: &one, Assigned: &zero, Running: &zero}
		if now.Assigned == nil || *now.Assigned == 0 {
			return &now
		}
		switch {
		case source == countsFromID && assignedReads.Add(1) <= 3, source == countsFromName:
			return stale
		}
		return &now
	}

	out := runDrainedProbe(t, p, &log)
	requireReading(t, out, 9, countsFromID, verdictCountsRight)
	requireReading(t, out, 9, countsFromName, verdictCountsWrong, "right=0")
	for line := range strings.SplitSeq(out, "\n") {
		if strings.Contains(line, "READING 9 ") && strings.Contains(line, "source="+countsFromID+" ") {
			refuteLog(t, line, "firstRight=0s")
			refuteLog(t, line, "lastWrong=0s")
		}
	}
}

// A source that never answers is unreadable, not a zero and not a missing count.
func TestSSDelete_CountsArm_FailedSourceIsUnreadable(t *testing.T) {
	var log bytes.Buffer
	f, p := newCountsProbe(t, &log)
	f.counts = func(_ string, now jobCounts) *jobCounts { return &now }
	f.failGetByID.Store(true)

	out := runDrainedProbe(t, p, &log)
	requireReading(t, out, 7, countsFromID, verdictUnreadable, "samples=0")
	requireReading(t, out, 7, countsFromName, verdictCountsRight)
}

// A reading about a job in another state than the one named fails the run.
func TestSSDelete_CountsArm_NeedsTheJobInItsState(t *testing.T) {
	for _, tc := range []struct {
		name  string
		stage func(*ssDeleteFixture, *ssDeleteProbe)
		want  string
	}{
		{"concluded while queued", func(f *ssDeleteFixture, _ *ssDeleteProbe) {
			f.counts = func(source string, now jobCounts) *jobCounts {
				if now.Available != nil && *now.Available == 1 {
					f.setJob("completed", "cancelled")
				}
				return &now
			}
		}, "reading 8 is invalid"},
		{"started while assigned", func(f *ssDeleteFixture, _ *ssDeleteProbe) {
			f.counts = func(source string, now jobCounts) *jobCounts {
				if now.Assigned != nil && *now.Assigned == 1 {
					f.setJob("in_progress", "")
				}
				return &now
			}
		}, "reading 9 is invalid"},
		{"not finished by the cancel", func(f *ssDeleteFixture, _ *ssDeleteProbe) {
			f.finishOnCancel.Store(false)
		}, "reading 10 is invalid"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var log bytes.Buffer
			f, p := newCountsProbe(t, &log)
			tc.stage(f, p)
			err := p.run(context.Background())
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("run = %v; want %q", err, tc.want)
			}
			requireNoScaleSet(t, f, p.cfg.ScaleSetName)
		})
	}
}

// newUnstartedProbe is an unstarted-arm probe whose fixture job is queued.
func newUnstartedProbe(t *testing.T, log *bytes.Buffer) (*ssDeleteFixture, *ssDeleteProbe) {
	t.Helper()
	f, p := newDrainedProbe(t, log)
	p.cfg.Arm = ssDeleteArmUnstarted
	return f, p
}

func TestSSDelete_UnstartedArm(t *testing.T) {
	for _, tc := range []struct {
		name         string
		after        func(*ssDeleteFixture)
		want, refute string
	}{
		{"goes back to the queue", func(f *ssDeleteFixture) {
			f.stub.SeedMessage([]scaleset.JobMessage{{
				MessageType: scaleset.MessageTypeJobAssigned, JobID: "job-again",
				OwnerName: "test-org", RepositoryName: "test-repo", WorkflowRunID: 900001,
			}})
		}, "VERDICT 4 " + verdictJobInherited, verdictJobNotInherited},
		{"never comes back", func(*ssDeleteFixture) {}, "VERDICT 4 " + verdictJobNotInherited, "VERDICT 4 " + verdictJobInherited},
		{"concludes", func(f *ssDeleteFixture) { f.setJob("completed", "failure") },
			"VERDICT 2 " + verdictJobConcluded + " (failure)", "VERDICT 4"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var log bytes.Buffer
			f, p := newUnstartedProbe(t, &log)
			p.cfg.Timeout = 500 * time.Millisecond
			p.afterDelete = func() { tc.after(f) }

			out := runDrainedProbe(t, p, &log)
			requireLog(t, out, "fixture job assigned")
			requireLog(t, out, "READING 3 "+verdictSSDeleteAccepted)
			requireLog(t, out, tc.want)
			refuteLog(t, out, tc.refute)
			if a, d := strings.Index(out, "fixture job assigned"), strings.Index(out, "READING 3"); a > d {
				t.Fatal("the scale set was deleted before the job was assigned")
			}
			requireNoScaleSet(t, f, p.cfg.ScaleSetName)
		})
	}
}

// Closing the session first is the state the assigned arm already measured.
func TestSSDelete_UnstartedArm_NeedsTheDeleteWithTheSessionOpen(t *testing.T) {
	var log bytes.Buffer
	f, p := newUnstartedProbe(t, &log)
	f.refuseDeleteWithSession.Store(true)

	if err := p.run(context.Background()); err == nil || !strings.Contains(err.Error(), "session open") {
		t.Fatalf("run = %v; want a refusal to read a delete with the session closed", err)
	}
	refuteLog(t, log.String(), "VERDICT 4")
	requireNoScaleSet(t, f, p.cfg.ScaleSetName)
}
