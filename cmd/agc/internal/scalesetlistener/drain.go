package scalesetlistener

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/actions-gateway/github-actions-gateway/scaleset"
)

// defaultDrainReadingGap is the least time between the two zero readings that say a queue
// is empty. A long poll holds for about 50 seconds, so a drain usually takes two of them.
const defaultDrainReadingGap = time.Minute

// ErrScaleSetGone is returned by Start when the scale set to drain no longer exists, so
// there is nothing left to drain or delete.
var ErrScaleSetGone = errors.New("the scale set to drain no longer exists at GitHub")

// ErrScaleSetRenamed is returned by Start when the recorded id carries another name, so it
// is not the scale set the record is about.
var ErrScaleSetRenamed = errors.New("the scale set to drain carries another name at GitHub")

// DrainState is what the stored record allows a draining Listener to do.
type DrainState struct {
	// Held reports whether the name is still reserved for this owner. Once it is not, the
	// scale set may be another tenant's.
	Held bool
	// Due reports whether the deadline has passed: the scale set is deleted with whatever
	// is left on it.
	Due bool
	// Cancel, with Due, first cancels the runs of the jobs that have not started. The scale
	// set is deleted as Due says once Cancel is false again.
	Cancel bool
	// KeepScaleSet ends the drain without deleting, and cancels nothing: the jobs may be
	// another tenant's.
	KeepScaleSet bool
}

// DrainOutcome says how a drain ended.
type DrainOutcome string

const (
	// DrainUnfinished is a drain that is running, or was stopped before it ended.
	DrainUnfinished DrainOutcome = ""
	// DrainEmptied deleted the scale set with its queue empty.
	DrainEmptied DrainOutcome = "drained"
	// DrainDeadline deleted the scale set at the deadline.
	DrainDeadline DrainOutcome = "deadline"
	// DrainCancelled deleted the scale set after cancelling the run of every job that had not
	// started.
	DrainCancelled DrainOutcome = "cancelled"
	// DrainNotHeld stopped because the record was gone, and deleted nothing.
	DrainNotHeld DrainOutcome = "not_held"
	// DrainKept ended the drain and left the scale set, as DrainState.KeepScaleSet asked.
	DrainKept DrainOutcome = "kept"
	// DrainGone found the scale set already deleted.
	DrainGone DrainOutcome = "gone"
)

// DrainConfig makes a Listener serve a scale set its owner has given up until the queue is
// empty, and then delete it. Such a Listener never looks for, adopts or creates one.
// See docs/design/05-security.md § Cross-Tenant Job Acquisition via a Shared Scale-Set Name.
type DrainConfig struct {
	// ScaleSetID is the recorded id. Required.
	ScaleSetID int
	// Check reads the stored record. It is asked before each poll, each worker start and
	// the delete, and an error permits none of them. Required.
	Check func(ctx context.Context) (DrainState, error)
	// RerunPending reports whether a job that ran under this name is waiting to be run
	// again, which GitHub does not count. Required.
	RerunPending func(ctx context.Context) (bool, error)
	// CancelRun cancels job's run, and succeeds where the run is already over. Required.
	CancelRun func(ctx context.Context, job Job) error
	// ReadingGap is the least time between the two zero readings. Non-positive selects
	// defaultDrainReadingGap.
	ReadingGap time.Duration
}

// drainProgress is the state of the empty-queue test. The run goroutine owns it.
type drainProgress struct {
	// zeroAt is when the first zero reading was taken, or zero when there is none.
	zeroAt time.Time
	// unanswered is set once a poll that offered a slot after zeroAt delivered nothing.
	unanswered bool
	// cancelling is set once DrainState.Cancel asked for it. zeroAt is then unused, and
	// slots is what the next poll offers.
	cancelling bool
	slots      int
	// caughtUp is set once a poll delivered nothing since cancelling was set, so every start
	// GitHub had reported has been read.
	caughtUp bool
	// noRerun is set when no re-run was waiting before the last poll.
	noRerun bool
}

type drainStep int

const (
	drainPoll drainStep = iota // go on to the poll
	drainAgain
	drainStop
)

func (cfg *DrainConfig) validate() error {
	switch {
	case cfg.ScaleSetID == 0:
		return errors.New("scalesetlistener: Config.Drain.ScaleSetID is required")
	case cfg.Check == nil:
		return errors.New("scalesetlistener: Config.Drain.Check is required")
	case cfg.RerunPending == nil:
		return errors.New("scalesetlistener: Config.Drain.RerunPending is required")
	case cfg.CancelRun == nil:
		return errors.New("scalesetlistener: Config.Drain.CancelRun is required")
	}
	return nil
}

// DrainOutcome returns how the drain ended. It is final once Start's channel has closed.
func (l *Listener) DrainOutcome() DrainOutcome {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.drainOutcome
}

func (l *Listener) endDrain(outcome DrainOutcome) drainStep {
	l.mu.Lock()
	l.drainOutcome = outcome
	l.mu.Unlock()
	l.log.Info("scaleset: drain ended", "scaleSet", l.cfg.ScaleSetName, "scaleSetID", l.cfg.Drain.ScaleSetID, "outcome", string(outcome))
	return drainStop
}

// checkDrainedScaleSet finds the scale set to drain by its recorded id.
func (l *Listener) checkDrainedScaleSet(ctx context.Context) (int, error) {
	id := l.cfg.Drain.ScaleSetID
	ss, err := l.cfg.Client.GetRunnerScaleSet(ctx, id)
	switch {
	case isNotFound(err):
		return 0, ErrScaleSetGone
	case err != nil:
		return 0, err
	case ss.Name != l.cfg.ScaleSetName:
		return 0, fmt.Errorf("%w: id %d is %q", ErrScaleSetRenamed, id, ss.Name)
	}
	return id, nil
}

// mayStartWorker reports whether a draining Listener still holds the name it would start a
// worker for. A Listener that is not draining always may.
func (l *Listener) mayStartWorker(ctx context.Context) bool {
	if l.cfg.Drain == nil {
		return true
	}
	state, err := l.cfg.Drain.Check(ctx)
	return err == nil && state.Held && !state.Due
}

// advanceDrain runs before each poll: it stops a drain whose record is gone, deletes at the
// deadline, and otherwise moves the empty-queue test on.
//
// The queue is empty when nothing is assigned, a poll that offered a slot then delivered
// nothing, and nothing is assigned ReadingGap after the first reading. The poll is what
// finds a queued job, and the assigned count is what finds one this Listener lost track of,
// which would also hide queued ones from the poll.
func (l *Listener) advanceDrain(ctx context.Context, ssID int, sess *scaleset.RunnerScaleSetSession) drainStep {
	state, err := l.cfg.Drain.Check(ctx)
	if err != nil {
		l.log.Warn("scaleset: could not read the scale-set record; taking no job until it can be read",
			"scaleSet", l.cfg.ScaleSetName, "err", err)
		return l.drainBackoff(ctx)
	}
	if !state.Held {
		return l.endDrain(DrainNotHeld)
	}
	if l.sessionGone {
		l.drain = drainProgress{}
		return drainPoll
	}
	if state.Due && state.Cancel && !state.KeepScaleSet {
		return l.advanceCancel(ctx, ssID, sess)
	}
	if state.Due {
		return l.deleteDrained(ctx, ssID, sess, DrainDeadline)
	}
	if l.drain.cancelling || len(l.toCancel) > 0 {
		l.stopCancelling()
	}
	if l.drain.zeroAt.IsZero() {
		// A re-run made just before this reading is a queued job the next poll finds, so none
		// may be waiting when it is taken.
		if l.holdsNothing(ctx) && l.nothingAssigned(ctx, ssID) {
			l.drain.zeroAt = time.Now()
		}
		return drainPoll
	}
	if !l.drain.unanswered || time.Since(l.drain.zeroAt) < l.drainGap {
		return drainPoll
	}
	empty := l.holdsNothing(ctx) && l.nothingAssigned(ctx, ssID)
	l.drain = drainProgress{}
	if !empty {
		return drainPoll
	}
	return l.deleteDrained(ctx, ssID, sess, DrainEmptied)
}

// drainPolled records what a poll that offered capacity slots found.
func (l *Listener) drainPolled(delivered bool, capacity int) {
	switch {
	case l.drain.cancelling && !l.drain.caughtUp:
		l.drain.caughtUp = !delivered
	case l.drain.cancelling:
		l.drain.unanswered = !delivered
	case delivered:
		l.drain = drainProgress{}
	case capacity > 0 && !l.drain.zeroAt.IsZero():
		l.drain.unanswered = true
	}
}

// drainCapacity is what a draining Listener offers on its next poll. After a zero reading
// it offers at least one slot, even for an owner with no room, because no other call shows
// a queued job.
func (l *Listener) drainCapacity(capacity int) int {
	if l.drain.cancelling {
		return l.drain.slots
	}
	if !l.drain.zeroAt.IsZero() {
		return max(capacity, 1)
	}
	return capacity
}

// nothingAssigned reads GitHub's counts. Counts that cannot be read are not zero.
func (l *Listener) nothingAssigned(ctx context.Context, ssID int) bool {
	assigned, known := l.countAssigned(ctx, ssID)
	return known && assigned == 0
}

// countAssigned reads how many jobs GitHub has given the scale set. known is false where it
// did not say.
func (l *Listener) countAssigned(ctx context.Context, ssID int) (assigned int, known bool) {
	counts, known := l.readJobCounts(ctx, ssID)
	return max(counts.Assigned, counts.Running, counts.Available), known
}

// readJobCounts fetches the scale set's job counts by id and records the assigned and
// running ones for Status. known is false where GitHub did not say, which is not zero.
// It leaves the available-jobs gauge alone: this call reads zero with a job waiting.
func (l *Listener) readJobCounts(ctx context.Context, ssID int) (counts scaleset.JobCounts, known bool) {
	read, err := l.cfg.Client.GetJobCounts(ctx, ssID)
	if err != nil {
		l.log.Warn("scaleset: could not read the scale set's job counts",
			"scaleSet", l.cfg.ScaleSetName, "err", err)
		return scaleset.JobCounts{}, false
	}
	l.mu.Lock()
	l.lastStats.TotalAssignedJobs, l.lastStats.TotalRunningJobs = read.Assigned, read.Running
	l.mu.Unlock()
	return *read, true
}

// holdsNothing reports whether neither this Listener nor its owner still has a job of the
// old name to finish.
func (l *Listener) holdsNothing(ctx context.Context) bool {
	return len(l.deferred) == 0 && !l.awaitingConclusion() && l.noRerunWaiting(ctx)
}

// noRerunWaiting reports whether no job of the old name is waiting to be run again. One that
// cannot be read is not a no.
func (l *Listener) noRerunWaiting(ctx context.Context) bool {
	pending, err := l.cfg.Drain.RerunPending(ctx)
	if err != nil {
		l.log.Warn("scaleset: could not read the re-runs waiting for a draining scale set",
			"scaleSet", l.cfg.ScaleSetName, "err", err)
	}
	return err == nil && !pending
}

// deleteDrained deletes the scale set while this Listener's session on it is open, which is
// what shows that nobody else is serving it. The lookup by name decides whether it is gone,
// since GitHub accepts a repeated delete.
func (l *Listener) deleteDrained(ctx context.Context, ssID int, sess *scaleset.RunnerScaleSetSession, outcome DrainOutcome) drainStep {
	if err := l.cfg.Client.RefreshSession(ctx, ssID, sess); err != nil {
		if isNotFound(err) {
			l.sessionGone = true
			return drainPoll
		}
		return l.drainFailed(ctx, "confirm the session is open", err)
	}
	if _, err := l.checkDrainedScaleSet(ctx); err != nil {
		if errors.Is(err, ErrScaleSetGone) {
			return l.endDrain(DrainGone)
		}
		return l.drainFailed(ctx, "find the scale set", err)
	}
	state, err := l.cfg.Drain.Check(ctx)
	switch {
	case err != nil:
		return l.drainFailed(ctx, "read the scale-set record", err)
	case !state.Held:
		return l.endDrain(DrainNotHeld)
	case state.KeepScaleSet:
		return l.endDrain(DrainKept)
	}
	deleteErr := l.cfg.Client.DeleteRunnerScaleSet(ctx, ssID)
	left, err := l.cfg.Client.GetRunnerScaleSetByName(ctx, l.cfg.ScaleSetName)
	if err != nil {
		return l.drainFailed(ctx, "look the scale set up after deleting it", errors.Join(deleteErr, err))
	}
	if left != nil && left.ID == ssID {
		if deleteErr == nil {
			deleteErr = errors.New("it is still registered")
		}
		return l.drainFailed(ctx, "delete the scale set", deleteErr)
	}
	return l.endDrain(outcome)
}

func (l *Listener) drainFailed(ctx context.Context, what string, err error) drainStep {
	l.log.Warn("scaleset: could not finish a drain; retrying", "scaleSet", l.cfg.ScaleSetName, "step", what, "err", err)
	return l.drainBackoff(ctx)
}

func (l *Listener) drainBackoff(ctx context.Context) drainStep {
	if !l.backoff(ctx) {
		return drainStop
	}
	return drainAgain
}
