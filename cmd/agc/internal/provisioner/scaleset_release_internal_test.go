package provisioner

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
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
