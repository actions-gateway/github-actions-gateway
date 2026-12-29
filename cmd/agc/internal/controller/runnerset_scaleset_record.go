package controller

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/actions-gateway/github-actions-gateway/api/scalesetrecord"
	"github.com/actions-gateway/github-actions-gateway/api/v2"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

// This file writes RunnerSet.status.scaleSets, the record of the scale-set names a set
// holds. Admission reserves a name for as long as its entry is held.
// See docs/design/05-security.md § Cross-tenant job acquisition via a shared scale-set name.

// defaultScaleSetDrainTimeout is spec.scaleSetDrainTimeout where it is unset.
const defaultScaleSetDrainTimeout = 24 * time.Hour

// errScaleSetRecordOutdated reports that the stored set or gateway is no longer the one
// this reconcile read. Whatever changed has queued another reconcile, so callers stop
// without registering anything and without an error.
var errScaleSetRecordOutdated = errors.New("the stored RunnerSet or ActionsGateway changed since it was read")

// recordInputs is what scaleSetRecords judges a set's entries against.
type recordInputs struct {
	gateway *v2.ActionsGateway
	// gatewayStored reports whether an ActionsGateway with this UID exists.
	gatewayStored func(types.UID) bool
	// servedBySibling reports whether another live set of this gateway has recorded the
	// name as its own. Its label alone is not enough: a set that never registers has no
	// entry, and dropping this one would leave the name unreserved.
	servedBySibling func(name string) bool
	// serve adds an entry for the live name when there is none.
	serve bool
	// liveID is the live scale set's id at GitHub, or 0 when it is not known.
	liveID int64
	now    time.Time
	// deletedAt is when the set was deleted, nil for one that is not being deleted. A set
	// being deleted gives up its live name too.
	deletedAt *metav1.Time
	// timeout is the drain timeout in effect.
	timeout time.Duration
}

// scaleSetRecords returns the entries rs should carry, worked out from the ones it
// has. It never adds an entry for any name but the live one, so an entry somebody
// removed stays removed.
func scaleSetRecords(rs *v2.RunnerSet, in recordInputs) []v2.ScaleSetRecord {
	name, scope := scaleSetNameOf(rs), scalesetrecord.GitHubScope(in.gateway.Spec.GitHubURL)
	var out []v2.ScaleSetRecord
	live := false
	for i := range rs.Status.ScaleSets {
		rec := *rs.Status.ScaleSets[i].DeepCopy()
		if !scalesetrecord.Held(&rec, rs.UID, in.gatewayStored, in.now) {
			continue
		}
		sameScope := scalesetrecord.GitHubScope(rec.GitHubURL) == scope
		switch {
		case rec.Name == name && sameScope && in.deletedAt == nil:
			live = true
			rec.GatewayUID = in.gateway.UID
			rec.RetiringSince, rec.DrainTimeout, rec.Deadline = nil, nil, nil
			if in.liveID != 0 {
				rec.ID = in.liveID
			}
		case sameScope && in.servedBySibling(rec.Name):
			continue
		case rec.RetiringSince == nil:
			since := metav1.NewTime(in.now).Rfc3339Copy()
			if in.deletedAt != nil {
				since = in.deletedAt.Rfc3339Copy()
			}
			rec.RetiringSince, rec.DrainTimeout = &since, &metav1.Duration{Duration: in.timeout}
			rec.Deadline = drainDeadline(&rec, in)
		default:
			moveDrainDeadline(&rec, in)
		}
		out = append(out, rec)
	}
	if in.serve && !live {
		out = append(out, v2.ScaleSetRecord{
			Name:         name,
			GitHubURL:    in.gateway.Spec.GitHubURL,
			GatewayUID:   in.gateway.UID,
			RunnerSetUID: rs.UID,
			ID:           in.liveID,
		})
	}
	return out
}

// drainDeadline is when rec's drain ends under the timeout in effect: never before now, so
// that a timeout already over still leaves the AGC its time to delete the scale set.
func drainDeadline(rec *v2.ScaleSetRecord, in recordInputs) *metav1.Time {
	at := metav1.NewTime(rec.RetiringSince.Add(in.timeout)).Rfc3339Copy()
	if now := metav1.NewTime(in.now).Rfc3339Copy(); at.Before(&now) {
		at = now
	}
	return &at
}

// moveDrainDeadline moves a retiring entry's deadline when the timeout in effect is no
// longer the one it came from. A deadline somebody brought forward otherwise stays where
// they put it. A longer timeout never moves it earlier, a shorter one never later, and
// neither moves one the AGC has given up on.
func moveDrainDeadline(rec *v2.ScaleSetRecord, in recordInputs) {
	if rec.DrainTimeout == nil || rec.DrainTimeout.Duration == in.timeout || in.now.Sub(rec.Deadline.Time) >= scaleSetDrainGiveUp {
		return
	}
	at := drainDeadline(rec, in)
	if in.timeout > rec.DrainTimeout.Duration {
		if rec.Deadline.Before(at) {
			rec.Deadline = at
		}
	} else if in.now.Before(rec.Deadline.Time) && at.Before(rec.Deadline) {
		rec.Deadline = at
	}
	rec.DrainTimeout = &metav1.Duration{Duration: in.timeout}
}

// recordScaleSets brings rs's stored entries up to date. serve records the live name,
// and must be set, and have succeeded, before that name is registered at GitHub; liveID
// is its id once known, else 0.
//
// A write is worked out from an uncached read, again on every conflict, so it cannot
// undo an edit somebody else made. On success rs carries the stored entries and their
// resourceVersion, which keeps the reconcile's later status write from undoing one
// either.
//
// A name rs takes back, or takes from another set of its gateway, stops draining first,
// since GitHub gives a scale set one session.
func (r *RunnerSetReconciler) recordScaleSets(ctx context.Context, log *slog.Logger, rs *v2.RunnerSet, gw *v2.ActionsGateway, serve bool, liveID int64) error {
	reader := r.liveReader()
	key := client.ObjectKeyFromObject(rs)
	deleting := !rs.DeletionTimestamp.IsZero()
	if !deleting {
		name := scaleSetNameOf(rs)
		r.stopDrains(func(id drainKey, _ *scaleSetDrain) bool {
			return id.set.Namespace == rs.Namespace && id.name == name
		})
	}
	var stored v2.RunnerSet
	var before []v2.ScaleSetRecord
	var want []v2.ScaleSetRecord
	wrote := false
	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		stored = v2.RunnerSet{}
		if err := reader.Get(ctx, key, &stored); err != nil {
			if apierrors.IsNotFound(err) {
				return errScaleSetRecordOutdated
			}
			return err
		}
		if stored.UID != rs.UID || stored.DeletionTimestamp.IsZero() == deleting ||
			stored.Spec.GatewayRef.Name != rs.Spec.GatewayRef.Name || scaleSetNameOf(&stored) != scaleSetNameOf(rs) {
			return errScaleSetRecordOutdated
		}
		in, err := r.recordInputs(ctx, reader, &stored, gw)
		if err != nil {
			return err
		}
		in.serve, in.liveID = serve, liveID
		want = scaleSetRecords(&stored, in)
		if equality.Semantic.DeepEqual(want, stored.Status.ScaleSets) {
			return nil
		}
		before = stored.Status.ScaleSets
		if err := r.moveRetiredGuards(ctx, rs, newlyRetiring(before, want), takenBack(before, want)); err != nil {
			return fmt.Errorf("move the saved job state of a scale set given up or taken back: %w", err)
		}
		stored.Status.ScaleSets = want
		wrote = true
		return r.Status().Update(ctx, &stored)
	})
	if err != nil {
		return err
	}
	if wrote {
		// The response to an update keeps a field the API server dropped, so only a read
		// shows whether the installed CRD has it.
		stored = v2.RunnerSet{}
		if err := reader.Get(ctx, key, &stored); err != nil {
			return fmt.Errorf("read back the recorded scale sets: %w", err)
		}
		if len(want) > 0 && len(stored.Status.ScaleSets) == 0 {
			log.Warn("the scale-set record was not stored; upgrade the RunnerSet CRD, or a renamed set's old scale-set name is free for another tenant at once")
		}
	}
	rs.Status.ScaleSets = stored.Status.ScaleSets
	rs.ResourceVersion = stored.ResourceVersion
	if wrote && len(stored.Status.ScaleSets) >= len(want) {
		r.reportRecordChanges(ctx, log, rs, before, want)
	}
	return nil
}

// newlyRetiring returns the entry after marks as given up and before did not, or nil. A
// set has one live entry, so there is at most one.
func newlyRetiring(before, after []v2.ScaleSetRecord) *v2.ScaleSetRecord {
	for i := range after {
		if after[i].RetiringSince == nil {
			continue
		}
		if old := sameRecord(before, &after[i]); old != nil && old.RetiringSince == nil {
			return &after[i]
		}
	}
	return nil
}

// takenBack returns the live entry of after where before had given it up, or nil.
func takenBack(before, after []v2.ScaleSetRecord) *v2.ScaleSetRecord {
	for i := range after {
		if after[i].RetiringSince != nil {
			continue
		}
		if old := sameRecord(before, &after[i]); old != nil && old.RetiringSince != nil {
			return &after[i]
		}
	}
	return nil
}

// sameRecord returns the entry of records with rec's list keys, or nil.
func sameRecord(records []v2.ScaleSetRecord, rec *v2.ScaleSetRecord) *v2.ScaleSetRecord {
	for i := range records {
		if records[i].Name == rec.Name && records[i].GitHubURL == rec.GitHubURL {
			return &records[i]
		}
	}
	return nil
}

// reportRecordChanges reports the retirement a write started and the ones it ended.
func (r *RunnerSetReconciler) reportRecordChanges(ctx context.Context, log *slog.Logger, rs *v2.RunnerSet, before, after []v2.ScaleSetRecord) {
	if rec := newlyRetiring(before, after); rec != nil {
		r.recordEvent(rs, corev1.EventTypeNormal, "ScaleSetRetiring", "RetireScaleSet",
			"this RunnerSet gave up scale set %q (id %d); its remaining jobs run until %s, then it is deleted at GitHub",
			rec.Name, rec.ID, rec.Deadline.UTC().Format(time.RFC3339))
	}
	now := r.nowFunc()()
	for i := range before {
		rec := &before[i]
		if rec.RetiringSince == nil || sameRecord(after, rec) != nil {
			continue
		}
		if err := r.dropRetiredGuards(ctx, rs, rec); err != nil {
			log.Warn("could not remove the saved job state of a released scale set", "error", err)
		}
		if scalesetrecord.Held(rec, rs.UID, func(types.UID) bool { return false }, now) {
			r.reportRetired(log, rs, rec, retiredHandedOver, "")
		} else {
			r.reportRetired(log, rs, rec, retiredNotHeld, "the record of it had lapsed or belonged to another RunnerSet")
		}
	}
}

// scaleSetRecordsCurrent reports whether the entries on rs, as read from the cache,
// already say what recordScaleSets would write.
func (r *RunnerSetReconciler) scaleSetRecordsCurrent(ctx context.Context, rs *v2.RunnerSet, gw *v2.ActionsGateway, serve bool, liveID int64) bool {
	in, err := r.recordInputs(ctx, r.Client, rs, gw)
	if err != nil {
		return false
	}
	in.serve, in.liveID = serve, liveID
	return equality.Semantic.DeepEqual(scaleSetRecords(rs, in), rs.Status.ScaleSets)
}

// recordUnservedScaleSets updates the entries of a set that is not being served,
// without recording its live name. A set whose gateway is missing is left alone.
func (r *RunnerSetReconciler) recordUnservedScaleSets(ctx context.Context, log *slog.Logger, rs *v2.RunnerSet) error {
	if len(rs.Status.ScaleSets) == 0 {
		return nil
	}
	var gw v2.ActionsGateway
	if err := r.Get(ctx, types.NamespacedName{Namespace: rs.Namespace, Name: rs.Spec.GatewayRef.Name}, &gw); err != nil {
		return client.IgnoreNotFound(err)
	}
	if r.scaleSetRecordsCurrent(ctx, rs, &gw, false, 0) {
		return nil
	}
	if err := r.recordScaleSets(ctx, log, rs, &gw, false, 0); err != nil && !errors.Is(err, errScaleSetRecordOutdated) {
		return fmt.Errorf("record the scale-set names this set gave up: %w", err)
	}
	return nil
}

// recordInputs reads the gateways of rs's namespace through reader. It returns
// errScaleSetRecordOutdated when gw is not the gateway stored there, or has started
// terminating since it was read.
func (r *RunnerSetReconciler) recordInputs(ctx context.Context, reader client.Reader, rs *v2.RunnerSet, gw *v2.ActionsGateway) (recordInputs, error) {
	var gateways v2.ActionsGatewayList
	if err := reader.List(ctx, &gateways, client.InNamespace(rs.Namespace)); err != nil {
		return recordInputs{}, fmt.Errorf("list ActionsGateways: %w", err)
	}
	stored := make(map[types.UID]bool, len(gateways.Items))
	current := false
	for i := range gateways.Items {
		g := &gateways.Items[i]
		stored[g.UID] = true
		if g.Name == gw.Name && g.UID == gw.UID && (g.DeletionTimestamp.IsZero() || !gw.DeletionTimestamp.IsZero()) {
			current = true
		}
	}
	if !current {
		return recordInputs{}, errScaleSetRecordOutdated
	}
	var siblings v2.RunnerSetList
	if err := r.List(ctx, &siblings, client.InNamespace(rs.Namespace)); err != nil {
		return recordInputs{}, fmt.Errorf("list RunnerSets: %w", err)
	}
	served := map[string]bool{}
	for i := range siblings.Items {
		s := &siblings.Items[i]
		if s.Name != rs.Name && s.Spec.GatewayRef.Name == gw.Name && s.DeletionTimestamp.IsZero() && holdsLiveName(s, gw.UID) {
			served[scaleSetNameOf(s)] = true
		}
	}
	return recordInputs{
		gateway:         gw,
		gatewayStored:   func(uid types.UID) bool { return stored[uid] },
		servedBySibling: func(name string) bool { return served[name] },
		now:             r.nowFunc()(),
		deletedAt:       rs.DeletionTimestamp,
		timeout:         scaleSetDrainTimeout(rs),
	}, nil
}

// scaleSetDrainTimeout is the drain timeout in effect for rs.
func scaleSetDrainTimeout(rs *v2.RunnerSet) time.Duration {
	if t := rs.Spec.ScaleSetDrainTimeout; t != nil {
		return t.Duration
	}
	return defaultScaleSetDrainTimeout
}

// cancelsLeftJobs reports whether rs cancels the jobs left at a drain deadline.
func cancelsLeftJobs(rs *v2.RunnerSet) bool {
	return rs.Spec.ScaleSetDrainTimeoutAction == v2.ScaleSetDrainTimeoutCancel
}

// drainStateOf describes the drain of rec, and returns the condition reason it gives.
func (r *RunnerSetReconciler) drainStateOf(rs *v2.RunnerSet, rec *v2.ScaleSetRecord) (state, reason string) {
	switch d := r.drainOf(drainKeyOf(client.ObjectKeyFromObject(rs), rec)); {
	case d == nil:
		return "nothing serves jobs still queued on it", v2.ReasonNameReserved
	case d.handle != nil:
		state := fmt.Sprintf("draining, %d job(s) assigned", d.handle.listener.Status().AssignedJobs)
		if report := d.handle.listener.CancelReport(); report.Cancelled+report.Failed > 0 {
			state += fmt.Sprintf(", %d cancelled, %d not yet", report.Cancelled, report.Failed)
		}
		return state, v2.ReasonScaleSetDraining
	case scaleSetSessionHeld(d.problem):
		return "another client holds its session, so it is not being drained", v2.ReasonScaleSetSessionHeld
	default:
		return fmt.Sprintf("not being drained: %v", d.problem), v2.ReasonScaleSetDrainFailing
	}
}

// applyScaleSetRetiringCondition publishes ScaleSetRetiring from rs's entries, and
// returns how long until the first of them lapses, or 0 when none is retiring.
func (r *RunnerSetReconciler) applyScaleSetRetiringCondition(rs *v2.RunnerSet) time.Duration {
	var names []string
	var reasons []string
	var next time.Duration
	for i := range rs.Status.ScaleSets {
		rec := &rs.Status.ScaleSets[i]
		if rec.RetiringSince == nil || rec.Deadline == nil {
			continue
		}
		state, reason := r.drainStateOf(rs, rec)
		names = append(names, fmt.Sprintf("%q on %s, deadline %s, %s", rec.Name, rec.GitHubURL, rec.Deadline.UTC().Format(time.RFC3339), state))
		reasons = append(reasons, reason)
		// At least a second, so an entry read just before it lapses cannot spin the queue.
		left := max(scalesetrecord.LapsesAt(rec).Sub(r.nowFunc()()), time.Second)
		next = soonest(next, left)
	}
	cond := metav1.Condition{
		Type:               v2.ConditionScaleSetRetiring,
		Status:             metav1.ConditionFalse,
		Reason:             v2.ReasonNoNameRetiring,
		Message:            "this RunnerSet holds no scale-set name but its live one",
		ObservedGeneration: rs.Generation,
	}
	r.ScaleSetMetrics.SetScaleSetsRetiring(rs.Namespace, rs.Name, len(names))
	if len(names) > 0 {
		sort.Strings(names)
		cond.Status = metav1.ConditionTrue
		// The one that most needs somebody to look.
		for _, reason := range []string{v2.ReasonScaleSetDraining, v2.ReasonNameReserved, v2.ReasonScaleSetSessionHeld, v2.ReasonScaleSetDrainFailing} {
			if slices.Contains(reasons, reason) {
				cond.Reason = reason
			}
		}
		cond.Message = fmt.Sprintf("holding %d scale-set name(s) this RunnerSet gave up: %s. "+
			"Another gateway can take a name once it is released, at the latest %s after its deadline",
			len(names), strings.Join(names, "; "), scalesetrecord.LapseAfter)
	}
	meta.SetStatusCondition(&rs.Status.Conditions, cond)
	return next
}

// holdsLiveName reports whether rs has a live entry for its own name under the gateway
// with this UID.
func holdsLiveName(rs *v2.RunnerSet, gateway types.UID) bool {
	for i := range rs.Status.ScaleSets {
		rec := &rs.Status.ScaleSets[i]
		if rec.Name == scaleSetNameOf(rs) && rec.RetiringSince == nil && rec.GatewayUID == gateway && rec.RunnerSetUID == rs.UID {
			return true
		}
	}
	return false
}

// scaleSetsChanged admits only an update that changes the recorded entries, since a set
// takes a name over when its own entry is stored.
func scaleSetsChanged() predicate.Predicate {
	return predicate.Funcs{UpdateFunc: func(e event.UpdateEvent) bool {
		before, ok := e.ObjectOld.(*v2.RunnerSet)
		after, ok2 := e.ObjectNew.(*v2.RunnerSet)
		return ok && ok2 && !equality.Semantic.DeepEqual(before.Status.ScaleSets, after.Status.ScaleSets)
	}}
}

// siblingsRetiring maps a RunnerSet to the other sets of its gateway that are retiring
// the name it now serves, so each drops its entry.
func (r *RunnerSetReconciler) siblingsRetiring(ctx context.Context, obj client.Object) []reconcile.Request {
	rs, ok := obj.(*v2.RunnerSet)
	if !ok {
		return nil
	}
	var sets v2.RunnerSetList
	if err := r.List(ctx, &sets, client.InNamespace(rs.Namespace)); err != nil {
		return nil
	}
	name := scaleSetNameOf(rs)
	var out []reconcile.Request
	for i := range sets.Items {
		s := &sets.Items[i]
		if s.Name == rs.Name || s.Spec.GatewayRef.Name != rs.Spec.GatewayRef.Name {
			continue
		}
		for j := range s.Status.ScaleSets {
			if s.Status.ScaleSets[j].Name == name && s.Status.ScaleSets[j].RetiringSince != nil {
				out = append(out, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(s)})
				break
			}
		}
	}
	return out
}
