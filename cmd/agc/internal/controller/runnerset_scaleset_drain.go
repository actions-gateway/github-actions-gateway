package controller

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"time"

	"github.com/actions-gateway/github-actions-gateway/agc/internal/provisioner"
	"github.com/actions-gateway/github-actions-gateway/agc/internal/scalesetlistener"
	"github.com/actions-gateway/github-actions-gateway/api/scalesetrecord"
	"github.com/actions-gateway/github-actions-gateway/api/v2"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// This file drains and deletes the scale sets a RunnerSet has given up. Each retiring
// entry in status.scaleSets gets a draining listener beside the live one. See
// docs/design/05-security.md § Cross-Tenant Job Acquisition via a Shared Scale-Set Name.

const (
	// scaleSetDrainGiveUp is how long past its deadline a drain keeps trying to delete the
	// scale set. It stays below scalesetrecord.LapseAfter, past which the name may be
	// another tenant's.
	scaleSetDrainGiveUp = 10 * time.Minute
	// scaleSetDrainSessionGrace is how long past the deadline a refused session is retried,
	// which covers the AGC a rollout is replacing. Longer means somebody else serves it.
	scaleSetDrainSessionGrace = time.Minute
	scaleSetDrainRetry        = 10 * time.Second
	// scaleSetDrainCancelFor is how long past the deadline a drain cancels runs. What is
	// left of scaleSetDrainGiveUp covers a last long poll and the delete.
	scaleSetDrainCancelFor = 8 * time.Minute
	// teardownDeleteTimeout bounds one delete while the gateway is being deleted, where the
	// GMC waits 90 seconds for all of them.
	teardownDeleteTimeout = 10 * time.Second
	// withheldForRetiring is the status.withheldCapacity reason for the slots that jobs of a
	// scale set given up are using.
	withheldForRetiring = "retiring"
)

// The outcomes of a retirement, as actions_gateway_scaleset_retired_total labels them.
const (
	retiredDrained         = "drained"
	retiredAlreadyGone     = "already_gone"
	retiredHandedOver      = "handed_over"
	retiredDeadline        = "deadline"
	retiredCancelled       = "cancelled"
	retiredServedElsewhere = "served_elsewhere"
	retiredNotHeld         = "not_held"
	retiredDeleteFailed    = "delete_failed"
)

// drainKey names one scale set a RunnerSet has given up.
type drainKey struct {
	set         types.NamespacedName
	name, scope string
}

func drainKeyOf(set types.NamespacedName, rec *v2.ScaleSetRecord) drainKey {
	return drainKey{set: set, name: rec.Name, scope: scalesetrecord.GitHubScope(rec.GitHubURL)}
}

// scaleSetDrain is one drain. handle is nil while it could not be started, for the reason
// problem gives.
type scaleSetDrain struct {
	id      int64
	handle  *scaleSetListenerHandle
	problem error
	retryAt time.Time
}

func (d *scaleSetDrain) ended() bool {
	if d.handle == nil {
		return false
	}
	select {
	case <-d.handle.done:
		return true
	default:
		return false
	}
}

func (r *RunnerSetReconciler) drainOf(id drainKey) *scaleSetDrain {
	r.drainsMu.Lock()
	defer r.drainsMu.Unlock()
	return r.drains[id]
}

func (r *RunnerSetReconciler) setDrain(id drainKey, d *scaleSetDrain) {
	r.drainsMu.Lock()
	defer r.drainsMu.Unlock()
	if r.drains == nil {
		r.drains = map[drainKey]*scaleSetDrain{}
	}
	r.drains[id] = d
}

// stopDrains stops every drain match accepts and waits for each to close its session.
func (r *RunnerSetReconciler) stopDrains(match func(drainKey, *scaleSetDrain) bool) {
	r.drainsMu.Lock()
	var handles []*scaleSetListenerHandle
	for id, d := range r.drains {
		if !match(id, d) {
			continue
		}
		delete(r.drains, id)
		if d.handle != nil {
			handles = append(handles, d.handle)
		}
	}
	r.drainsMu.Unlock()
	<-stopScaleSetHandles(handles)
}

// snapshotDrains empties the drain map and returns the running listeners.
func (r *RunnerSetReconciler) snapshotDrains() []*scaleSetListenerHandle {
	r.drainsMu.Lock()
	defer r.drainsMu.Unlock()
	var handles []*scaleSetListenerHandle
	for id, d := range r.drains {
		if d.handle != nil {
			handles = append(handles, d.handle)
		}
		delete(r.drains, id)
	}
	return handles
}

// drainAssigned is how many jobs GitHub last counted on the scale sets key is draining,
// except the one named.
func (r *RunnerSetReconciler) drainAssigned(key types.NamespacedName, except drainKey) int32 {
	r.drainsMu.Lock()
	defer r.drainsMu.Unlock()
	n := 0
	for id, d := range r.drains {
		if id.set == key && id != except && d.handle != nil && !d.ended() {
			n += d.handle.listener.Status().AssignedJobs
		}
	}
	return int32(n)
}

func (r *RunnerSetReconciler) liveReader() client.Reader {
	if r.APIReader != nil {
		return r.APIReader
	}
	return r.Client
}

// reconcileDrains starts, ends and releases the drains of rs's retiring entries, and
// returns how soon it has to run again, 0 for not at all. An entry whose retirement ends
// is removed from the stored status and from rs.
func (r *RunnerSetReconciler) reconcileDrains(ctx context.Context, log *slog.Logger, rs *v2.RunnerSet, gw *v2.ActionsGateway) (time.Duration, error) {
	key := client.ObjectKeyFromObject(rs)
	retiring := map[drainKey]int64{}
	for i := range rs.Status.ScaleSets {
		if rec := &rs.Status.ScaleSets[i]; rec.RetiringSince != nil {
			retiring[drainKeyOf(key, rec)] = rec.ID
		}
	}
	r.stopDrains(func(id drainKey, d *scaleSetDrain) bool {
		scaleSetID, ok := retiring[id]
		return id.set == key && (!ok || scaleSetID != d.id)
	})
	var next time.Duration
	var errs []error
	for _, rec := range slices.Clone(rs.Status.ScaleSets) {
		if rec.RetiringSince == nil || rec.Deadline == nil {
			continue
		}
		after, err := r.reconcileDrain(ctx, log.With("scaleSet", rec.Name, "scaleSetID", rec.ID), rs, gw, &rec)
		next = soonest(next, after)
		errs = append(errs, err)
	}
	return next, errors.Join(errs...)
}

func (r *RunnerSetReconciler) reconcileDrain(ctx context.Context, log *slog.Logger, rs *v2.RunnerSet, gw *v2.ActionsGateway, rec *v2.ScaleSetRecord) (time.Duration, error) {
	if r.stopped.Load() {
		return 0, nil
	}
	key := client.ObjectKeyFromObject(rs)
	id := drainKeyOf(key, rec)
	now := r.nowFunc()()
	past := now.Sub(rec.Deadline.Time)
	// The wait until d past the deadline, at least a second so it cannot spin the queue.
	until := func(d time.Duration) time.Duration { return max(d-past, time.Second) }

	switch {
	case rec.ID == 0:
		return 0, r.releaseScaleSet(ctx, log, rs, rec, retiredDeleteFailed, "its id at GitHub was never learned")
	case id.scope != scalesetrecord.GitHubScope(gw.Spec.GitHubURL):
		if past < 0 {
			return until(0), nil
		}
		return 0, r.releaseScaleSet(ctx, log, rs, rec, retiredDeleteFailed, "this RunnerSet's gateway serves another GitHub organization, enterprise or repository")
	}

	d := r.drainOf(id)
	if d != nil && d.ended() {
		outcome, why := retirementOf(d.handle.listener)
		if outcome != "" {
			if err := r.releaseScaleSet(ctx, log, rs, rec, outcome, why); err != nil {
				return scaleSetDrainRetry, err
			}
			r.stopDrains(func(other drainKey, _ *scaleSetDrain) bool { return other == id })
			return 0, nil
		}
		d = nil
	}
	if d != nil && d.handle != nil {
		if past < scaleSetDrainGiveUp {
			return until(scaleSetDrainGiveUp), nil
		}
		r.stopDrains(func(other drainKey, _ *scaleSetDrain) bool { return other == id })
		return 0, r.releaseScaleSet(ctx, log, rs, rec, retiredDeleteFailed, "GitHub did not confirm the delete in time")
	}
	if d != nil && now.Before(d.retryAt) {
		return max(d.retryAt.Sub(now), time.Second), nil
	}
	if r.servedInNamespace(key.Namespace, rec.Name) {
		// Another set of this gateway has taken the name, and its entry has not reached the
		// cache that will drop this one.
		return scaleSetDrainRetry, nil
	}

	handle, err := r.startDrain(ctx, log, rs, gw, rec, false)
	var gone, renamed bool
	switch {
	case err == nil:
		r.setDrain(id, &scaleSetDrain{id: rec.ID, handle: handle})
		return until(scaleSetDrainGiveUp), nil
	case errors.Is(err, scalesetlistener.ErrScaleSetGone):
		gone = true
	case errors.Is(err, scalesetlistener.ErrScaleSetRenamed):
		renamed = true
	}
	held := scaleSetSessionHeld(err)
	switch {
	case gone:
		return 0, r.releaseScaleSet(ctx, log, rs, rec, retiredAlreadyGone, "")
	case renamed:
		return 0, r.releaseScaleSet(ctx, log, rs, rec, retiredDeleteFailed, err.Error())
	case held && past >= scaleSetDrainSessionGrace:
		return 0, r.releaseScaleSet(ctx, log, rs, rec, retiredServedElsewhere, "another client holds its session, so it may be in use")
	case past >= scaleSetDrainGiveUp:
		return 0, r.releaseScaleSet(ctx, log, rs, rec, retiredDeleteFailed, err.Error())
	}
	log.Warn("could not start draining a scale set this RunnerSet gave up; will retry", "sessionHeld", held, "error", err)
	r.setDrain(id, &scaleSetDrain{id: rec.ID, problem: err, retryAt: now.Add(scaleSetDrainRetry)})
	return scaleSetDrainRetry, nil
}

// retirementOf maps how l's drain ended to a retirement outcome, "" for a drain that was
// stopped and has to start again.
func retirementOf(l *scalesetlistener.Listener) (outcome, why string) {
	switch l.DrainOutcome() {
	case scalesetlistener.DrainEmptied:
		return retiredDrained, ""
	case scalesetlistener.DrainGone:
		return retiredAlreadyGone, ""
	case scalesetlistener.DrainDeadline:
		return retiredDeadline, leftAtDeadline(l)
	case scalesetlistener.DrainCancelled:
		return retiredCancelled, fmt.Sprintf("%d job(s) were cancelled with their runs", l.CancelReport().Cancelled)
	case scalesetlistener.DrainKept:
		return retiredServedElsewhere, "the gateway reports ScaleSetNameCollision, so it may be another tenant's too"
	case scalesetlistener.DrainNotHeld:
		return retiredNotHeld, "the record of it was removed or had lapsed"
	default:
		return "", ""
	}
}

// leftAtDeadline says what l deleted its scale set with.
func leftAtDeadline(l *scalesetlistener.Listener) string {
	left := fmt.Sprintf("%d job(s) were assigned to it when last read", l.Status().AssignedJobs)
	report := l.CancelReport()
	if report.Cancelled > 0 {
		left += fmt.Sprintf(", after %d were cancelled with their runs", report.Cancelled)
	}
	if report.Failed > 0 {
		left += fmt.Sprintf("; %d could not be cancelled: %v", report.Failed, report.Err)
	}
	return left
}

// servedInNamespace reports whether a live listener in namespace serves name.
func (r *RunnerSetReconciler) servedInNamespace(namespace, name string) bool {
	r.scaleSetListenersMu.Lock()
	defer r.scaleSetListenersMu.Unlock()
	for key, h := range r.scaleSetListeners {
		if key.Namespace == namespace && h.scaleSetName == name {
			return true
		}
	}
	return false
}

// startDrain opens the draining listener for rec. now makes it delete the scale set at
// once, whatever rec's deadline.
func (r *RunnerSetReconciler) startDrain(ctx context.Context, log *slog.Logger, rs *v2.RunnerSet, gw *v2.ActionsGateway, rec *v2.ScaleSetRecord, now bool) (*scaleSetListenerHandle, error) {
	key := client.ObjectKeyFromObject(rs)
	id := drainKeyOf(key, rec)
	ssClient, err := r.buildScaleSetClient(rs, gw)
	if err != nil {
		return nil, fmt.Errorf("build scale-set client: %w", err)
	}
	target := r.provisionerTarget(rs)
	check := r.drainCheck(rs, gw, rec)
	cfg := r.scaleSetListenerConfig(log, rs, ssClient, rec.Name, target)
	cfg.OwnerName = key.String() + "/" + rec.Name
	cfg.Guards = r.scaleSetGuardStoreAt(rs, retiredGuardKey(rec))
	cfg.Metrics = r.ScaleSetMetrics.DrainRecorderFor(key.Namespace, key.Name)
	cfg.Events = &scaleSetStatusSink{key: key, cond: r.condUpdater(), ev: r.eventRecorder()}
	advertise := r.Provisioner.AdvertiseCapacity(target, defaultScaleSetMaxCapacity)
	cfg.Capacity = func(ctx context.Context) int {
		// With no template no worker can be built, so it takes no job it was not offered.
		if _, err := target.Resolve(ctx); err != nil {
			return 0
		}
		return int(advertise(ctx).Total - r.liveAssigned(key) - r.drainAssigned(key, id))
	}
	cfg.Drain = &scalesetlistener.DrainConfig{
		ScaleSetID: int(rec.ID),
		ReadingGap: r.ScaleSetDrainReadingGap,
		Check: func(ctx context.Context) (scalesetlistener.DrainState, error) {
			state, err := check(ctx)
			if now {
				state.Due, state.Cancel = true, false
			}
			return state, err
		},
		CancelRun: func(ctx context.Context, job scalesetlistener.Job) error {
			return r.Provisioner.CancelLeftJob(ctx, target, provisioner.ScaleSetJob{
				JobID: job.JobID, Owner: job.Owner, Repository: job.Repository, RunID: job.RunID,
			})
		},
		RerunPending: func(ctx context.Context) (bool, error) {
			return r.Provisioner.RerunPending(ctx, target, func(runner string) bool {
				name, known := scalesetlistener.ScaleSetOf(runner)
				return !known || name == rec.Name
			})
		},
	}
	l, err := scalesetlistener.New(cfg)
	if err != nil {
		return nil, err
	}
	lctx, cancel := context.WithCancel(ctx)
	done, err := l.Start(lctx)
	if err != nil {
		cancel()
		return nil, err
	}
	log.Info("draining a scale set this RunnerSet gave up", "deadline", rec.Deadline.UTC().Format(time.RFC3339))
	wake := r.wakeCh
	go func() {
		<-done
		wakeReconciler(wake, key.Namespace, key.Name)
	}()
	return &scaleSetListenerHandle{listener: l, client: ssClient, scaleSetName: rec.Name, cancel: cancel, done: done}, nil
}

// liveAssigned is how many jobs GitHub last counted on key's live scale set.
func (r *RunnerSetReconciler) liveAssigned(key types.NamespacedName) int32 {
	r.scaleSetListenersMu.Lock()
	defer r.scaleSetListenersMu.Unlock()
	if h, ok := r.scaleSetListeners[key]; ok && h.listener != nil {
		return int32(h.listener.Status().AssignedJobs)
	}
	return 0
}

// drainCheck returns the draining listener's reading of the stored entry. It reads past
// the cache, because an entry that is gone may have freed the name for another tenant.
func (r *RunnerSetReconciler) drainCheck(rs *v2.RunnerSet, gw *v2.ActionsGateway, rec *v2.ScaleSetRecord) func(context.Context) (scalesetlistener.DrainState, error) {
	key, uid, id := client.ObjectKeyFromObject(rs), rs.UID, drainKeyOf(client.ObjectKeyFromObject(rs), rec)
	gwKey, scaleSetID := client.ObjectKeyFromObject(gw), rec.ID
	return func(ctx context.Context) (scalesetlistener.DrainState, error) {
		var stored v2.RunnerSet
		if err := r.liveReader().Get(ctx, key, &stored); err != nil {
			return scalesetlistener.DrainState{}, client.IgnoreNotFound(err)
		}
		now := r.nowFunc()()
		for i := range stored.Status.ScaleSets {
			rec := &stored.Status.ScaleSets[i]
			if drainKeyOf(key, rec) != id {
				continue
			}
			if stored.UID != uid || rec.ID != scaleSetID || rec.RetiringSince == nil ||
				!scalesetrecord.Held(rec, uid, func(types.UID) bool { return false }, now) {
				break
			}
			var live v2.ActionsGateway
			if err := r.liveReader().Get(ctx, gwKey, &live); err != nil {
				return scalesetlistener.DrainState{}, fmt.Errorf("read ActionsGateway: %w", err)
			}
			return scalesetlistener.DrainState{
				Held:         true,
				Due:          !now.Before(rec.Deadline.Time),
				Cancel:       cancelsLeftJobs(&stored) && now.Before(rec.Deadline.Add(scaleSetDrainCancelFor)),
				KeepScaleSet: meta.IsStatusConditionTrue(live.Status.Conditions, v2.ConditionScaleSetNameCollision),
			}, nil
		}
		return scalesetlistener.DrainState{}, nil
	}
}

// releaseScaleSet removes rec from rs's stored entries, which frees its name, and reports
// the outcome. why explains an outcome that left something at GitHub.
func (r *RunnerSetReconciler) releaseScaleSet(ctx context.Context, log *slog.Logger, rs *v2.RunnerSet, rec *v2.ScaleSetRecord, outcome, why string) error {
	key := client.ObjectKeyFromObject(rs)
	id := drainKeyOf(key, rec)
	var stored v2.RunnerSet
	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		stored = v2.RunnerSet{}
		if err := r.liveReader().Get(ctx, key, &stored); err != nil {
			return err
		}
		if stored.UID != rs.UID {
			return errScaleSetRecordOutdated
		}
		left := slices.DeleteFunc(slices.Clone(stored.Status.ScaleSets), func(e v2.ScaleSetRecord) bool {
			return drainKeyOf(key, &e) == id && e.RetiringSince != nil && e.ID == rec.ID
		})
		if len(left) == len(stored.Status.ScaleSets) {
			return nil
		}
		stored.Status.ScaleSets = left
		return r.Status().Update(ctx, &stored)
	})
	if apierrors.IsNotFound(err) || errors.Is(err, errScaleSetRecordOutdated) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("release scale-set name %q: %w", rec.Name, err)
	}
	rs.Status.ScaleSets, rs.ResourceVersion = stored.Status.ScaleSets, stored.ResourceVersion
	if err := r.dropRetiredGuards(ctx, rs, rec); err != nil {
		log.Warn("could not remove the saved job state of a released scale set", "error", err)
	}
	r.reportRetired(log, rs, rec, outcome, why)
	return nil
}

// reportRetired counts one ended retirement and records its Event.
func (r *RunnerSetReconciler) reportRetired(log *slog.Logger, rs *v2.RunnerSet, rec *v2.ScaleSetRecord, outcome, why string) {
	r.ScaleSetMetrics.IncScaleSetsRetired(rs.Namespace, rs.Name, outcome)
	log.Info("scale-set name released", "scaleSet", rec.Name, "scaleSetID", rec.ID, "outcome", outcome, "why", why)
	const byHand = "https://actions-gateway.com/operations/security-operations/#retire-a-scale-set-when-its-runner-set-is-renamed-or-deleted"
	switch outcome {
	case retiredDrained:
		r.recordEvent(rs, corev1.EventTypeNormal, "ScaleSetRetired", "RetireScaleSet",
			"no job was left on scale set %q (id %d), so it was deleted at GitHub and its name is free", rec.Name, rec.ID)
	case retiredAlreadyGone:
		r.recordEvent(rs, corev1.EventTypeNormal, "ScaleSetRetired", "RetireScaleSet",
			"scale set %q (id %d) no longer exists at GitHub, so its name is free", rec.Name, rec.ID)
	case retiredHandedOver:
		r.recordEvent(rs, corev1.EventTypeNormal, "ScaleSetHandedOver", "RetireScaleSet",
			"scale set %q (id %d) is kept: another RunnerSet of this gateway serves the name now", rec.Name, rec.ID)
	case retiredDeadline:
		r.recordEvent(rs, corev1.EventTypeWarning, "ScaleSetDrainTimedOut", "RetireScaleSet",
			"scale set %q (id %d) was deleted at GitHub without waiting any longer for its queue to empty, and its name is free: %s. "+
				"GitHub does not count jobs still queued, and any there go to whichever runner set next takes the name", rec.Name, rec.ID, why)
	case retiredCancelled:
		r.recordEvent(rs, corev1.EventTypeNormal, "ScaleSetJobsCancelled", "RetireScaleSet",
			"scale set %q (id %d) was deleted at GitHub at its drain deadline and its name is free: %s, because spec.scaleSetDrainTimeoutAction is Cancel", rec.Name, rec.ID, why)
	default:
		r.recordEvent(rs, corev1.EventTypeWarning, "ScaleSetNotDeleted", "RetireScaleSet",
			"the name of scale set %q (id %d on %s) was released without deleting it at GitHub: %s. "+
				"Jobs may still be queued on it; check it by hand: %s", rec.Name, rec.ID, rec.GitHubURL, why, byHand)
	}
}

// deleteScaleSetsAtTeardown tries once to delete each scale set a RunnerSet being deleted
// together with its gateway holds. After one failure in this process no other is tried:
// the GMC waits 90 seconds for every set's finalizer, and one left behind is stuck.
func (r *RunnerSetReconciler) deleteScaleSetsAtTeardown(ctx context.Context, log *slog.Logger, rs *v2.RunnerSet, gw *v2.ActionsGateway) {
	for _, rec := range slices.Clone(rs.Status.ScaleSets) {
		if r.teardownDeleteFailed.Load() || rec.RetiringSince == nil || rec.ID == 0 ||
			scalesetrecord.GitHubScope(rec.GitHubURL) != scalesetrecord.GitHubScope(gw.Spec.GitHubURL) {
			continue
		}
		tctx, cancel := context.WithTimeout(ctx, teardownDeleteTimeout)
		outcome, why := retiredDeleteFailed, ""
		h, err := r.startDrain(tctx, log, rs, gw, &rec, true)
		switch {
		case errors.Is(err, scalesetlistener.ErrScaleSetGone):
			outcome = retiredAlreadyGone
		case err != nil:
			why = err.Error()
		default:
			<-h.done
			h.cancel()
			if end, reason := retirementOf(h.listener); end != "" {
				outcome, why = end, reason
			} else {
				why = "GitHub did not confirm the delete before the gateway was torn down"
			}
		}
		cancel()
		if outcome == retiredDeleteFailed {
			r.teardownDeleteFailed.Store(true)
		}
		if err := r.releaseScaleSet(ctx, log, rs, &rec, outcome, why); err != nil {
			log.Warn("could not remove the record of a scale set at gateway teardown", "error", err)
		}
	}
}

// HoldsScaleSetOf implements provisioner.ScaleSetHolder. A RunnerSet with no entries has
// recorded nothing, unless it is being deleted, which releases them all.
func (t *runnerSetTarget) HoldsScaleSetOf(ctx context.Context, runner string) (bool, error) {
	name, known := scalesetlistener.ScaleSetOf(runner)
	if !known {
		return true, nil
	}
	reader := t.reader
	if reader == nil {
		reader = t.client
	}
	var rs v2.RunnerSet
	if err := reader.Get(ctx, t.key, &rs); err != nil {
		return false, client.IgnoreNotFound(err)
	}
	if rs.UID != t.uid {
		return false, nil
	}
	if len(rs.Status.ScaleSets) == 0 {
		return rs.DeletionTimestamp.IsZero(), nil
	}
	return slices.ContainsFunc(rs.Status.ScaleSets, func(rec v2.ScaleSetRecord) bool { return rec.Name == name }), nil
}

// withholdForDrains lowers a live scale set's advertisement by the jobs its set is still
// running for scale sets it gave up, which go first.
func withholdForDrains(total int32, withheld map[string]int32, draining int32) int32 {
	taken := min(max(draining, 0), total)
	withheld[withheldForRetiring] = taken
	return total - taken
}

// retiredGuardKey is the guard ConfigMap key for a scale set given up. The name is hashed
// because a runner label may hold characters a ConfigMap key may not.
func retiredGuardKey(rec *v2.ScaleSetRecord) string {
	sum := sha256.Sum256([]byte(scalesetrecord.GitHubScope(rec.GitHubURL) + "/" + rec.Name))
	return fmt.Sprintf("%s%x.json", retiredGuardKeyPrefix, sum[:10])
}
