package provisioner

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"
)

// ledgerWriteTimeout bounds one update of a recovery-claim or failure ledger while
// it holds claimMu or ledgerMu, which every set of this AGC shares. It is well under the
// watch path's disruptedWorkerRecoveryBudget, so a claim queued behind a stalled one can
// still be made before its own budget ends.
const ledgerWriteTimeout = 10 * time.Second

// errLedgerTimedOut reports a ledger update cut off by its context. The apiserver can
// still have applied the write, or apply it later, so a caller must not read it as
// "nothing was recorded".
var errLedgerTimedOut = errors.New("the ledger update timed out, so whether it was recorded is unknown")

// boundLedgerWrite returns the context one ledger update runs on. Call it with the
// ledger's mutex held, so the wait for the mutex does not spend the update's time.
func (p *Provisioner) boundLedgerWrite(ctx context.Context) (context.Context, context.CancelFunc) {
	if p.ledgerWriteContext != nil {
		return p.ledgerWriteContext(ctx)
	}
	return context.WithTimeout(ctx, ledgerWriteTimeout)
}

// markLedgerTimeout adds errLedgerTimedOut to *err where the update's context has ended.
func markLedgerTimeout(ctx context.Context, err *error) {
	if *err != nil && ctx.Err() != nil {
		*err = fmt.Errorf("%w: %w", errLedgerTimedOut, *err)
	}
}

// reserveUntilRecorded is reserveScaleSetRerun, asked again while ctx lasts where the
// ledger update timed out. A call that finds the slot a timed-out one took returns that
// one's outcome, so the slot is reported as taken.
func (p *Provisioner) reserveUntilRecorded(ctx context.Context, target Target, runID string, d *rerunDisruption, cause string, maxRetries int, park *pendingRerun, log *slog.Logger) (rerunReservation, int, error) {
	asked := *d
	unconfirmed := rerunResumed
	for {
		// The reservation writes its verdict on the scope into d.
		*d = asked
		outcome, number, err := p.reserveScaleSetRerun(ctx, target, runID, d, cause, maxRetries, park)
		if !errors.Is(err, errLedgerTimedOut) {
			if outcome == rerunResumed {
				outcome = unconfirmed
			}
			return outcome, number, err
		}
		if outcome != rerunResumed {
			unconfirmed = outcome
		}
		log.Warn("the run's re-run budget decision timed out; asking again",
			"runID", runID, "cause", cause, "error", err)
		select {
		case <-ctx.Done():
			return outcome, number, err
		case <-p.rerunRetryTick():
		}
	}
}
