package controller

import (
	"context"
	"fmt"
	"log/slog"

	"github.com/actions-gateway/github-actions-gateway/agc/internal/provisioner"
	"github.com/actions-gateway/github-actions-gateway/api/v2"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
)

// gatewayPhase is where a RunnerSet's gateway is in its life.
type gatewayPhase int

const (
	gatewayMissing gatewayPhase = iota
	gatewayLive
	gatewayTerminating
)

// gatewayPhaseOf reads the RunnerSet's referenced ActionsGateway. Only a terminating
// one triggers teardown. A missing one is also the gap between deleting and re-applying
// a gateway, where reaping would destroy live workers, and a restarted AGC cannot tell
// that gap from a teardown. The deletion timestamp is set before the GMC deletes
// anything, which is the only window in which the AGC still holds the RBAC to reap.
func gatewayPhaseOf(ctx context.Context, c client.Client, rs *v2.RunnerSet) (gatewayPhase, error) {
	var gw v2.ActionsGateway
	key := types.NamespacedName{Namespace: rs.Namespace, Name: rs.Spec.GatewayRef.Name}
	if err := c.Get(ctx, key, &gw); err != nil {
		if apierrors.IsNotFound(err) {
			return gatewayMissing, nil
		}
		return gatewayMissing, fmt.Errorf("read ActionsGateway: %w", err)
	}
	if !gw.DeletionTimestamp.IsZero() {
		return gatewayTerminating, nil
	}
	return gatewayLive, nil
}

// reconcileGatewayTerminating quiesces a RunnerSet whose ActionsGateway is being
// deleted: it stops both acquisition tiers, then deletes every worker pod the set
// still has. The pods are owned by the RunnerSet, which outlives the gateway, so the
// AGC is their only reaper; left alone they pin their nodes until the kubelet's
// activeDeadlineSeconds fires. See docs/design/02-architecture.md §2.2, "Worker-Pod
// Reaper".
//
// It runs before reference resolution: a set whose template or proxy is also missing
// still has to reap. Deletes are issued, not awaited; the kubelet finishes a pod that
// carries a deletion timestamp with no controller involved.
//
// Last, it removes the set's finalizer, whether or not the set is being deleted: once
// this AGC is gone nothing else would. The GMC waits for that, so everything the AGC
// has to finish comes before it.
func (r *RunnerSetReconciler) reconcileGatewayTerminating(ctx context.Context, log *slog.Logger, rs *v2.RunnerSet) (ctrl.Result, error) {
	key := types.NamespacedName{Namespace: rs.Namespace, Name: rs.Name}

	// Capture the deregistration hook before stopping the listener: the scale-set
	// client belongs to the listener handle, and stopScaleSetListener drops it.
	deregister := r.deregisterScaleSetRunner(rs, log)
	r.stopScaleSetListener(key)
	r.stopDrains(func(id drainKey, _ *scaleSetDrain) bool { return id.set == key })

	reaped, err := reapAllWorkerPodsByLabel(ctx, r.Client, rs.Namespace, rs.Name,
		provisioner.LabelRunnerSet, reapReasonGatewayDeleted, log, r.Metrics,
		reapHooks{deregisterRunner: deregister})
	if err != nil {
		return ctrl.Result{}, err
	}
	if reaped > 0 {
		// Operator-visible: a job running at teardown is killed with the gateway, and
		// that has to be legible as a deliberate reap rather than a mystery deletion.
		r.recordEvent(rs, corev1.EventTypeWarning, "WorkerPodsReapedOnGatewayTeardown", "ReapWorkerPods",
			"ActionsGateway %q is terminating; deleted %d worker pod(s) because this AGC is their only reaper "+
				"and is torn down with the gateway; any job they were running is lost",
			rs.Spec.GatewayRef.Name, reaped)
	}

	// A retirement whose clock has started outlives the gateway, and one still waiting
	// for its clock would end with it.
	recordErr := r.recordUnservedScaleSets(ctx, log, rs)
	if recordErr == nil && !rs.DeletionTimestamp.IsZero() && len(rs.Status.ScaleSets) > 0 {
		var gw v2.ActionsGateway
		if err := r.Get(ctx, types.NamespacedName{Namespace: rs.Namespace, Name: rs.Spec.GatewayRef.Name}, &gw); err == nil {
			r.deleteScaleSetsAtTeardown(ctx, log, rs, &gw)
		}
	}
	r.applyScaleSetRetiringCondition(rs)

	r.setReadyCondition(rs, false, v2.ReasonGatewayTerminating,
		fmt.Sprintf("ActionsGateway %q is being deleted; acquisition stopped and worker pods reaped", rs.Spec.GatewayRef.Name))
	// No listeners running and no worker pods left, so every capacity/sidecar alarm
	// describes a state that no longer exists — the same clearing the unresolved-
	// reference path does.
	r.setReapBlockingSidecarStatus(rs, nil, nil)
	r.clearWorkerCapacityConditions(rs)
	rs.Status.ActiveSessions = 0
	rs.Status.ActiveJobs = 0
	rs.Status.PendingJobs = 0
	clearAdvertisedCapacity(rs)
	rs.Status.ObservedGeneration = rs.Generation
	if err := r.Status().Update(ctx, rs); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if recordErr != nil {
		return ctrl.Result{}, recordErr
	}
	if !controllerutil.RemoveFinalizer(rs, runnerSetFinalizer) {
		return ctrl.Result{}, nil
	}
	if err := r.Update(ctx, rs); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	return ctrl.Result{}, nil
}
