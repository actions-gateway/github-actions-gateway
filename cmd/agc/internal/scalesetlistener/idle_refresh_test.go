package scalesetlistener_test

import (
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// At the shipped interval a set that has just opened its session spends no refresh, however
// many empty polls it makes and whatever capacity it advertises.
func TestListener_IdleRefreshIsPaced(t *testing.T) {
	for _, capacity := range []int{0, 1} {
		t.Run(fmt.Sprintf("capacity %d", capacity), func(t *testing.T) {
			srv := newQuickPollServer(t)
			_, ssID := startListener(t, srv, fixedCapacity(capacity), &recordingProvisioner{srv: srv}, newCountingMetrics())

			polls := fmt.Sprintf("poll id=%d ", ssID)
			require.Eventually(t, func() bool { return callCount(srv, polls) >= 10 }, 20*time.Second, 10*time.Millisecond)
			assert.Zero(t, srv.RefreshSessionCalls())
		})
	}
}
