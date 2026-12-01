package broker

import (
	"context"
	"time"
)

// MinPollInterval is the floor on the time between two GetMessage polls that
// deliver nothing (a 202), so a server that answers an empty poll promptly (a
// short GHES poll window, an intermediary that ends the long poll, a stub that
// never holds one) cannot spin the caller into a request storm.
//
// It is a floor on the interval, not a sleep per poll: only a 202 that came back
// faster than the floor is padded out to it, so a server that holds the poll
// never waits, and the delay it can add to a job assignment is bounded by it.
const MinPollInterval = 100 * time.Millisecond

// PaceEmptyPoll waits out whatever is left of MinPollInterval after an empty
// poll that took elapsed, and reports whether the caller may poll again — false
// once ctx is cancelled. A poll that already blocked at least MinPollInterval
// returns immediately.
func PaceEmptyPoll(ctx context.Context, elapsed time.Duration) bool {
	remaining := MinPollInterval - elapsed
	if remaining <= 0 {
		return ctx.Err() == nil
	}
	t := time.NewTimer(remaining)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}
