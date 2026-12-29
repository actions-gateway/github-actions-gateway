package provisioner

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

// holderTarget is a stubTarget that says which runners' scale sets it still holds.
type holderTarget struct {
	*stubTarget
	holds func(runner string) (bool, error)
}

func (h holderTarget) HoldsScaleSetOf(_ context.Context, runner string) (bool, error) {
	return h.holds(runner)
}

func TestReleasedScaleSet_JobIsNotReRun(t *testing.T) {
	lost := rerunDisruption{key: "pod-a", workerRunner: "ci-1"}
	for name, tc := range map[string]struct {
		holds  func(call int, runner string) (bool, error)
		reruns int64
	}{
		"released": {func(int, string) (bool, error) { return false, nil }, 0},
		"held":     {func(_ int, runner string) (bool, error) { return runner == "ci-1", nil }, 1},
		"unreadable, then found held": {func(call int, _ string) (bool, error) {
			return call > 1, errors.Join(map[bool]error{false: errors.New("down")}[call > 1])
		}, 1},
		"unreadable, then found freed": {func(call int, _ string) (bool, error) {
			return false, errors.Join(map[bool]error{false: errors.New("down")}[call > 1])
		}, 0},
	} {
		t.Run(name, func(t *testing.T) {
			api := &futilityAPI{run: failedRun(time.Now(), nil)}
			p, stub := futilityFixture(t, api)
			calls := 0
			evictScaleSet(p, holderTarget{stub, func(runner string) (bool, error) {
				calls++
				return tc.holds(calls, runner)
			}}, "4242", 2, recoveryCauseVanished, lost)
			if tc.reruns == 0 {
				assertWithheld(t, p, stub, api, recoveryCauseVanished, rerunWithheldReasonScaleSetReleased, true)
				return
			}
			assert.Equal(t, tc.reruns, api.reruns.Load())
			assert.NotContains(t, stub.events, "EvictionRerunWithheld")
		})
	}
}

// The jobs GitHub cancelled beside a killed one are re-run on its label, after a restart too.
func TestReleasedScaleSet_CancelledSiblingsAreNotReRun(t *testing.T) {
	for name, held := range map[string]bool{"held": true, "released": false} {
		t.Run(name, func(t *testing.T) {
			p, api, stub, clock, newP := jobsFixture(t, matrixJobs("cancelled", "cancelled")...)
			released := false
			target := holderTarget{stub, func(runner string) (bool, error) { return !released || runner != "r-a", nil }}
			evictScaleSet(p, target, "4242", 2, recoveryCauseOOM, rerunDisruption{key: "pod-a", job: "a", workerRunner: "r-a", park: true})
			release(t, p, api, clock, 1)
			require.Equal(t, []string{"r-a"}, api.accepted())

			released = !held
			p = newP()
			require.NoError(t, p.AdoptPendingReruns(context.Background(), target))
			release(t, p, api, clock, 1)
			want := []string{"r-a"}
			if held {
				want = append(want, "failed-jobs")
			}
			assert.Equal(t, want, api.accepted())
			assert.Equal(t, !held, slices.Contains(stub.events, "EvictionRerunWithheld"))
		})
	}
}

// A re-run of every failed job takes the jobs of the other killed workers with it.
func TestReleasedScaleSet_AnotherKilledJobOfTheRun(t *testing.T) {
	for scope, want := range map[string]error{rerunScopeFailedJobs: errScaleSetReleased, rerunScopeJob: nil} {
		p, stub := futilityFixture(t, &futilityAPI{})
		target := holderTarget{stub, func(runner string) (bool, error) { return runner == "ci-1", nil }}
		err := p.scaleSetStillHeld(context.Background(), target, rerunDisruption{runner: "ci-1", scope: scope, with: []killedWorker{{Runner: "old-1"}}})
		assert.Equal(t, want, err, scope)
	}
}

func TestCancelLeftJob(t *testing.T) {
	job := ScaleSetJob{JobID: "j", Owner: "myorg", Repository: "myrepo", RunID: "4242"}
	for name, tc := range map[string]struct {
		job     ScaleSetJob
		status  []string
		cancel  int
		cancels int
		wantErr string
	}{
		"cancelled":                      {job: job, status: []string{"queued"}, cancel: http.StatusAccepted, cancels: 1},
		"already over":                   {job: job, status: []string{"completed"}, cancel: http.StatusConflict},
		"over since it was read":         {job: job, status: []string{"queued", "completed"}, cancel: http.StatusConflict, cancels: 1},
		"refused":                        {job: job, status: []string{"queued", "queued"}, cancel: http.StatusForbidden, cancels: 1, wantErr: "403"},
		"no run in the assignment":       {job: ScaleSetJob{JobID: "j", Owner: "myorg", Repository: "myrepo"}, wantErr: "names no run"},
		"no repository in the assigment": {job: ScaleSetJob{JobID: "j", RunID: "4242"}, wantErr: "names no run"},
	} {
		t.Run(name, func(t *testing.T) {
			reads, cancels := 0, 0
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.Method == http.MethodPost && r.URL.Path == "/repos/myorg/myrepo/actions/runs/4242/force-cancel":
					cancels++
					w.WriteHeader(tc.cancel)
				case r.Method == http.MethodGet && r.URL.Path == "/repos/myorg/myrepo/actions/runs/4242":
					w.Header().Set("Content-Type", "application/json")
					_ = json.NewEncoder(w).Encode(map[string]any{"status": tc.status[reads], "run_attempt": 1})
					reads++
				default:
					t.Errorf("unexpected call: %s %s", r.Method, r.URL.Path)
				}
			}))
			defer srv.Close()
			p := ledgerProvisioner(fake.NewClientBuilder().WithScheme(clientgoscheme.Scheme).Build(), srv)
			target := &stubTarget{key: client.ObjectKey{Namespace: "team-a", Name: "gpu"}}
			err := p.CancelLeftJob(context.Background(), target, tc.job)
			if tc.wantErr == "" {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, tc.wantErr)
			}
			assert.Equal(t, tc.cancels, cancels)
			l, _, err := p.readRerunLedger(context.Background(), target)
			require.NoError(t, err)
			assert.Empty(t, l.Reruns, "recovery must read the cancel as somebody's own")
		})
	}
}

func TestRerunPending(t *testing.T) {
	ctx, soon := context.Background(), time.Now().Add(time.Hour)
	ledger := func(mutate func(*rerunLedger)) func(*testing.T, *Provisioner, *stubTarget) {
		return func(t *testing.T, p *Provisioner, target *stubTarget) {
			require.NoError(t, p.updateRerunLedger(ctx, target, func(l *rerunLedger, _ time.Time) bool {
				mutate(l)
				return true
			}))
		}
	}
	for name, tc := range map[string]struct {
		park func(*testing.T, *Provisioner, *stubTarget)
		want bool
	}{
		"nothing": {park: func(*testing.T, *Provisioner, *stubTarget) {}},
		"a re-run waiting for its run": {want: true, park: ledger(func(l *rerunLedger) {
			l.Pending = map[string]*pendingRerun{"a": {ExpiresAt: soon, Workers: []killedWorker{{Runner: "other"}, {Runner: "mine"}}}}
		})},
		"one of another scale set": {park: ledger(func(l *rerunLedger) {
			l.Pending = map[string]*pendingRerun{"a": {ExpiresAt: soon, Workers: []killedWorker{{Runner: "other"}}}}
		})},
		"one that names no worker": {want: true, park: ledger(func(l *rerunLedger) {
			l.Pending = map[string]*pendingRerun{"a": {ExpiresAt: soon}}
		})},
		"the jobs cancelled beside one of its workers": {want: true, park: ledger(func(l *rerunLedger) {
			l.Pending = map[string]*pendingRerun{"a": {ExpiresAt: soon, StartedAttempt: 2, StartedRunner: "mine"}}
		})},
		"the jobs cancelled beside another's": {park: ledger(func(l *rerunLedger) {
			l.Pending = map[string]*pendingRerun{"a": {ExpiresAt: soon, StartedAttempt: 2, StartedRunner: "other"}}
		})},
		"a worker waiting for its job's start": {want: true, park: ledger(func(l *rerunLedger) {
			l.Unstarted = map[string]*unstartedWorker{"mine": {ExpiresAt: soon}}
		})},
		"an abandoned run waiting for room": {want: true, park: ledger(func(l *rerunLedger) {
			l.Abandoned = map[string]*abandonedWait{"4242": {ExpiresAt: soon, Runner: "mine"}}
		})},
		"an open recovery claim": {want: true, park: func(t *testing.T, p *Provisioner, target *stubTarget) {
			data, err := json.Marshal(recoveryClaimLedger{Claims: map[string]recoveryClaim{
				"pod-a": {ClaimedAt: time.Now()}, "pod-b": {ClaimedAt: time.Now(), Worker: &claimedWorker{Runner: "mine"}}}})
			require.NoError(t, err)
			require.NoError(t, p.Client.Create(ctx, &corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{Namespace: target.key.Namespace, Name: scaleSetRecoveryClaimsConfigMapName(target.key.Name)},
				Data:       map[string]string{recoveryClaimDataKey: string(data)}}))
		}},
		"an abandoned run held in memory alone": {want: true, park: func(_ *testing.T, p *Provisioner, target *stubTarget) {
			p.abandonedReruns = map[abandonedRerunKey]pendingAbandonedRerun{
				{owner: target.Key(), runID: "1"}: {disruption: rerunDisruption{workerRunner: "mine"}}}
		}},
	} {
		t.Run(name, func(t *testing.T) {
			p, target := futilityFixture(t, &futilityAPI{})
			tc.park(t, p, target)
			got, err := p.RerunPending(ctx, target, func(runner string) bool { return runner == "" || runner == "mine" })
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
		})
	}
}

// A restarted AGC still knows which scale set an abandoned run waiting for room belongs to.
func TestAbandonedWait_KeepsItsRunner(t *testing.T) {
	p, target := futilityFixture(t, &futilityAPI{})
	p.registerAbandonedRerun(context.Background(), target, "myorg", "myrepo", "4242", evictionTierScaleSet,
		rerunDisruption{key: "pod-a", workerRunner: "mine"}, discardLog)
	l, _, err := p.readRerunLedger(context.Background(), target)
	require.NoError(t, err)
	require.Contains(t, l.Abandoned, "4242")
	assert.Equal(t, "mine", l.Abandoned["4242"].Runner)
}
