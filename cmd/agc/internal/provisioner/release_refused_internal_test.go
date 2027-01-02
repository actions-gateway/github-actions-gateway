package provisioner

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

var errWriteRefused = errors.New("etcdserver: leader changed")

// refuseReleaseWrites answers the ledger writes that record a single-job re-run with what
// refuse returns for the nth of them, nil letting it through. Where applied, a refused write
// takes effect all the same. It returns how many it has seen.
func refuseReleaseWrites(p *Provisioner, applied bool, refuse func(n int) error) *int {
	seen := new(int)
	p.EvictionRerunRetryInterval = time.Millisecond
	p.Client = interceptor.NewClient(p.Client.(client.WithWatch), interceptor.Funcs{
		Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
			cm, isCM := obj.(*corev1.ConfigMap)
			// The siblings' own reservation writes the entry too, once their turn has come.
			data := ""
			if isCM {
				data = cm.Data[rerunLedgerDataKey]
			}
			if !strings.Contains(data, `"startedAttempt"`) || strings.Contains(data, "/siblings") {
				return c.Update(ctx, obj, opts...)
			}
			*seen++
			err := refuse(*seen)
			if err == nil || applied {
				if updateErr := c.Update(ctx, obj, opts...); updateErr != nil {
					return updateErr
				}
			}
			return err
		},
	})
	return seen
}

// sweepAttempts concludes and sweeps the run until nothing more can come of it.
func sweepAttempts(p *Provisioner, runs *jobsAPI, clock *testClock) {
	for range 6 {
		runs.conclude()
		clock.advance(10 * time.Minute)
		for _, done := range p.sweepPendingReruns(context.Background()) {
			<-done
		}
	}
}

func budgetUnrecorded(p *Provisioner) float64 {
	return testutil.ToFloat64(p.Metrics.EvictionRerunFailures.WithLabelValues("team-a", "gpu", recoveryCauseOOM, rerunFailureReasonBudgetUnrecorded))
}

func TestReleaseRefused_OnceStillReRunsTheCancelledJobs(t *testing.T) {
	for _, tc := range []struct {
		name    string
		applied bool
		writes  int
	}{
		{"not applied", false, 2},
		{"applied, and answered with an error", true, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, runs, target, clock, _ := jobsFixture(t, matrixJobs("cancelled", "cancelled")...)
			parkKill(p, target, "pod-a", "a", "r-a")
			seen := refuseReleaseWrites(p, tc.applied, func(n int) error {
				if n == 1 {
					return errWriteRefused
				}
				return nil
			})
			sweepAttempts(p, runs, clock)
			assert.Equal(t, []string{"r-a", "failed-jobs"}, runs.accepted())
			assert.Equal(t, tc.writes, *seen)
			assert.Empty(t, readLedger(t, p, target).Pending)
			assert.Empty(t, target.events)
			assert.Zero(t, budgetUnrecorded(p))
		})
	}
}

func TestReleaseRefused_ForGoodIsReportedOnce(t *testing.T) {
	const windowAfter = 3
	for _, tc := range []struct {
		name   string
		err    error
		writes int
	}{
		{"by the apiserver, until the window closes", errWriteRefused, windowAfter + 1},
		{"by a full ledger", fmt.Errorf("refused: %w", errRerunLedgerFull), 1},
		{"by a newer AGC's ledger", fmt.Errorf("refused: %w", errRerunLedgerReadOnly), 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, runs, target, clock, _ := jobsFixture(t, matrixJobs("cancelled", "cancelled")...)
			parkKill(p, target, "pod-a", "a", "r-a")
			closed := make(chan time.Time)
			p.rerunWindowC = func(time.Duration) (<-chan time.Time, func()) { return closed, func() {} }
			// The tick never fires once the window has closed, so the count of writes is exact.
			p.rerunRetryC = func(time.Duration) <-chan time.Time {
				select {
				case <-closed:
					return nil
				default:
					return time.After(time.Millisecond)
				}
			}
			seen := refuseReleaseWrites(p, false, func(n int) error {
				if n == windowAfter {
					close(closed)
				}
				return tc.err
			})
			sweepAttempts(p, runs, clock)
			assert.Equal(t, []string{"r-a"}, runs.accepted())
			assert.Equal(t, tc.writes, *seen)
			assert.Empty(t, readLedger(t, p, target).Pending)
			require.Equal(t, []string{"EvictionRerunFailed"}, target.events)
			assert.Equal(t, float64(1), budgetUnrecorded(p))
		})
	}
}

// TestReleaseRefused_WithNoCancelledJobReportsNothing: no job loses its turn to the refused
// write there, so the other killed job is still re-run and no Event is due.
func TestReleaseRefused_WithNoCancelledJobReportsNothing(t *testing.T) {
	p, runs, target, clock, _ := jobsFixture(t,
		runJob{name: "a", runner: "r-a", conclusion: "failure"},
		runJob{name: "x", runner: "r-x", conclusion: "failure"},
		runJob{name: "lint", runner: "r-lint", conclusion: "failure"})
	target.spec.MaxEvictionRetries = 3
	parkKill(p, target, "pod-a", "a", "r-a")
	parkKill(p, target, "pod-x", "x", "r-x")
	refuseReleaseWrites(p, false, func(int) error { return errRerunLedgerFull })
	sweepAttempts(p, runs, clock)
	assert.Equal(t, []string{"r-a", "r-x"}, runs.accepted())
	assert.Empty(t, target.events)
}

// TestReleaseRefused_OnAForceCancelledJobsTurn: each job GAG's own force-cancel ended is
// re-run alone, so a refused record of one costs only the ones still to come.
func TestReleaseRefused_OnAForceCancelledJobsTurn(t *testing.T) {
	for _, tc := range []struct {
		name   string
		more   []runJob
		events []string
	}{
		{"with one still to come", []runJob{queued("docs")}, []string{"EvictionRerunFailed"}},
		{"on the last", nil, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, runs, target, clock, _ := jobsFixture(t, append([]runJob{
				{name: "lint", runner: "r-lint", conclusion: "failure"}, queued("build"), queued("test")}, tc.more...)...)
			target.spec.MaxEvictionRetries = 5
			abandonBeside(t, p, target)
			target.events = nil
			refused := 0
			p.Client = interceptor.NewClient(p.Client.(client.WithWatch), interceptor.Funcs{
				Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
					if cm, ok := obj.(*corev1.ConfigMap); ok && strings.Contains(cm.Data[rerunLedgerDataKey], `"startedJob":"test"`) {
						refused++
						return errRerunLedgerFull
					}
					return c.Update(ctx, obj, opts...)
				},
			})
			sweepAttempts(p, runs, clock)
			assert.Equal(t, []string{"build", "test"}, runs.accepted())
			assert.Equal(t, 1, refused)
			assert.Equal(t, tc.events, slices.DeleteFunc(target.events, func(e string) bool { return e != "EvictionRerunFailed" }))
		})
	}
}

// TestReleaseRefused_WithAnotherKilledJobParked: whether the cancelled jobs lose their turn
// turns on whether the parked job's own re-run takes the red gate along.
func TestReleaseRefused_WithAnotherKilledJobParked(t *testing.T) {
	otherMatrix := []runJob{
		{name: "x", runner: "r-x", conclusion: "failure"},
		{name: "y", runner: "r-y", conclusion: "cancelled"},
		{name: "gatex", runner: "r-gatex", conclusion: "failure", needs: []string{"x", "y"}, gate: true},
	}
	first := func(n int) bool { return n == 1 }
	every := func(int) bool { return true }
	for _, tc := range []struct {
		name   string
		jobs   []runJob
		other  string
		refuse func(n int) bool
		want   []string
		events []string
	}{
		{"of the same matrix, once", matrixJobs("failure", "cancelled"), "b", first, []string{"r-a", "r-b", "failed-jobs"}, nil},
		{"of the same matrix, every time", matrixJobs("failure", "cancelled"), "b", every, []string{"r-a", "r-b"}, []string{"EvictionRerunFailed"}},
		{"of another matrix, once", matrixJobs("cancelled", "cancelled", otherMatrix...), "x", first, []string{"r-a", "r-x"}, []string{"EvictionRerunFailed"}},
		{"of another matrix, every time", matrixJobs("cancelled", "cancelled", otherMatrix...), "x", every, []string{"r-a", "r-x"}, []string{"EvictionRerunFailed"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, runs, target, clock, _ := jobsFixture(t, tc.jobs...)
			target.spec.MaxEvictionRetries = 5
			parkKill(p, target, "pod-a", "a", "r-a")
			parkKill(p, target, "pod-"+tc.other, tc.other, "r-"+tc.other)
			refuseReleaseWrites(p, false, func(n int) error {
				if tc.refuse(n) {
					return errRerunLedgerFull
				}
				return nil
			})
			sweepAttempts(p, runs, clock)
			assert.Equal(t, tc.want, runs.accepted())
			assert.Equal(t, tc.events, target.events)
			assert.Equal(t, float64(len(tc.events)), budgetUnrecorded(p))
			assert.Empty(t, readLedger(t, p, target).Pending)
			assert.Empty(t, p.pendingSets.lost)
		})
	}
}

// TestRecordRelease_WhatIsRepeated: a write that times out is repeated past the window that
// ends a refused one's, and a turn that started no single-job re-run is not repeated.
func TestRecordRelease_WhatIsRepeated(t *testing.T) {
	const timeouts = 3
	for _, tc := range []struct {
		name    string
		started startedJob
		writes  int
		wantErr error
	}{
		{"a timeout after the window closed", startedJob{2, "a", "r-a"}, 1 + timeouts + 1, nil},
		{"nothing started", startedJob{}, 1, errWriteRefused},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, _, target, _, _ := jobsFixture(t, matrixJobs("cancelled", "cancelled")...)
			parkKill(p, target, "pod-a", "a", "r-a")
			closed := make(chan time.Time)
			close(closed)
			p.rerunWindowC = func(time.Duration) (<-chan time.Time, func()) { return closed, func() {} }
			p.rerunRetryC = func(time.Duration) <-chan time.Time { return nil }
			p.ledgerWriteContext = newExpiringContext
			writes := 0
			p.Client = interceptor.NewClient(p.Client.(client.WithWatch), interceptor.Funcs{
				Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
					writes++
					switch {
					case writes == 1:
						return errWriteRefused
					case writes <= 1+timeouts:
						ctx.Value(expireKey{}).(func())()
						return ctx.Err()
					}
					return c.Update(ctx, obj, opts...)
				},
			})
			for key, e := range readLedger(t, p, target).Pending {
				_, err := p.recordRelease(context.Background(), target, key, *e, nil, tc.started, releaseReadings{}, discardLog)
				require.ErrorIs(t, err, tc.wantErr)
			}
			assert.Equal(t, tc.writes, writes)
		})
	}
}
