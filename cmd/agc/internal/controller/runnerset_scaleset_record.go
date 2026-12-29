package controller

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"time"

	"github.com/actions-gateway/github-actions-gateway/api/scalesetrecord"
	"github.com/actions-gateway/github-actions-gateway/api/v2"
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

// defaultScaleSetDrainTimeout is how long a name given up stays reserved.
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
		case rec.Name == name && sameScope:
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
			deadline := metav1.NewTime(since.Add(defaultScaleSetDrainTimeout))
			rec.RetiringSince, rec.Deadline = &since, &deadline
			rec.DrainTimeout = &metav1.Duration{Duration: defaultScaleSetDrainTimeout}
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

// recordScaleSets brings rs's stored entries up to date. serve records the live name,
// and must be set, and have succeeded, before that name is registered at GitHub; liveID
// is its id once known, else 0.
//
// A write is worked out from an uncached read, again on every conflict, so it cannot
// undo an edit somebody else made. On success rs carries the stored entries and their
// resourceVersion, which keeps the reconcile's later status write from undoing one
// either.
func (r *RunnerSetReconciler) recordScaleSets(ctx context.Context, log *slog.Logger, rs *v2.RunnerSet, gw *v2.ActionsGateway, serve bool, liveID int64) error {
	reader := client.Reader(r.Client)
	if r.APIReader != nil {
		reader = r.APIReader
	}
	key := client.ObjectKeyFromObject(rs)
	var stored v2.RunnerSet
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
		if stored.UID != rs.UID || !stored.DeletionTimestamp.IsZero() ||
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
	return nil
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
	}, nil
}

// applyScaleSetRetiringCondition publishes ScaleSetRetiring from rs's entries, and
// returns how long until the first of them lapses, or 0 when none is retiring.
func (r *RunnerSetReconciler) applyScaleSetRetiringCondition(rs *v2.RunnerSet) time.Duration {
	var names []string
	var next time.Duration
	for i := range rs.Status.ScaleSets {
		rec := &rs.Status.ScaleSets[i]
		if rec.RetiringSince == nil || rec.Deadline == nil {
			continue
		}
		names = append(names, fmt.Sprintf("%q on %s, deadline %s", rec.Name, rec.GitHubURL, rec.Deadline.UTC().Format(time.RFC3339)))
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
	if len(names) > 0 {
		sort.Strings(names)
		cond.Status, cond.Reason = metav1.ConditionTrue, v2.ReasonNameReserved
		cond.Message = fmt.Sprintf("holding %d scale-set name(s) this RunnerSet gave up: %s. "+
			"Another gateway can take a name %s after its deadline. Nothing serves jobs still queued on it",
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
