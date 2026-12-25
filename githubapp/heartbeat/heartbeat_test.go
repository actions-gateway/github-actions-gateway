package heartbeat_test

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/actions-gateway/github-actions-gateway/githubapp/heartbeat"
)

const bound = 10 * time.Minute

func newMonitor() (*heartbeat.Monitor, func(time.Duration)) {
	now := time.Unix(1_000_000, 0)
	return &heartbeat.Monitor{Now: func() time.Time { return now }}, func(d time.Duration) { now = now.Add(d) }
}

func TestMonitor_FailsOnlyPastTheBound(t *testing.T) {
	m, advance := newMonitor()
	b := m.Register("loop", bound)

	advance(bound)
	require.NoError(t, m.Check(nil), "exactly at the bound is still on time")
	advance(time.Second)
	assert.ErrorContains(t, m.Check(nil), "loop: no progress, overdue by 1s")

	b.Stamp()
	assert.NoError(t, m.Check(nil), "a loop that moves again is healthy again")
}

func TestMonitor_NamesOnlyTheWedgedLoop(t *testing.T) {
	m, advance := newMonitor()
	healthy := m.Register("healthy", bound)
	m.Register("wedged", bound)

	advance(bound + time.Second)
	healthy.Stamp()

	err := m.Check(nil)
	require.ErrorContains(t, err, "wedged")
	assert.NotContains(t, err.Error(), "healthy")
}

func TestBeat_ExpectAllowsAPlannedWait(t *testing.T) {
	m, advance := newMonitor()
	b := m.Register("loop", bound)

	b.Expect(time.Hour)
	advance(time.Hour + bound)
	require.NoError(t, m.Check(nil))
	advance(time.Second)
	assert.Error(t, m.Check(nil), "a planned wait must not exempt the loop for good")
}

func TestBeat_StopRetiresTheLoop(t *testing.T) {
	m, advance := newMonitor()
	m.Register("loop", bound).Stop()

	advance(24 * time.Hour)
	assert.NoError(t, m.Check(nil))
}

func TestStamp_ReachesTheBeatThroughAContext(t *testing.T) {
	m, advance := newMonitor()
	ctx := heartbeat.WithBeat(context.Background(), m.Register("loop", bound))

	advance(bound)
	heartbeat.Stamp(ctx)
	advance(bound)
	assert.NoError(t, m.Check(nil))
}

func TestUnwired_IsHealthyAndSafe(t *testing.T) {
	var m *heartbeat.Monitor
	b := m.Register("loop", bound)
	b.Stamp()
	b.Expect(time.Hour)
	b.Stop()
	heartbeat.Stamp(context.Background())
	heartbeat.Stamp(heartbeat.WithBeat(context.Background(), b))

	assert.NoError(t, m.Check(nil))
	assert.NoError(t, (&heartbeat.Monitor{}).Check(nil))
}
