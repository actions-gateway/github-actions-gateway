package controller

import (
	"context"
	"testing"
	"time"

	gmcv2 "github.com/actions-gateway/github-actions-gateway/api/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

// deletingV2GatewayFor returns a v2 ActionsGateway that has been deleting for `since`,
// which is what the worker-drain deadline is measured against.
func deletingV2GatewayFor(since time.Duration) *gmcv2.ActionsGateway {
	ag := deletingV2Gateway()
	deleted := metav1.NewTime(time.Now().Add(-since))
	ag.DeletionTimestamp = &deleted
	return ag
}

// workingRunnerSet is a RunnerSet bound to gw reporting live worker pods.
func workingRunnerSet(name, ns string, active, pending int32) *gmcv2.RunnerSet {
	rs := boundRunnerSet(name, ns, "gw")
	rs.Status.ActiveJobs = active
	rs.Status.PendingJobs = pending
	return rs
}

// TestReconcileDeleteV2_HoldsForWorkerDrain covers the GMC half of worker drain. The AGC reaps the
// tenant's worker pods when it sees the gateway's deletion timestamp, but the GMC
// deletes its Deployment — and, a few round trips later, its RoleBinding and
// ServiceAccount — far faster than the AGC can act. Teardown therefore has to hold
// before it deletes anything, or the pods are stranded with no reaper.
func TestReconcileDeleteV2_HoldsForWorkerDrain(t *testing.T) {
	scheme := actionsGatewayV2TestScheme(t)
	ns := "team-a"
	ag := deletingV2GatewayFor(10 * time.Second)
	dep := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: agcNameV2(ag), Namespace: ns}}

	c := fake.NewClientBuilder().WithScheme(scheme).
		WithObjects(ag, dep, workingRunnerSet("busy", ns, 1, 0)).Build()
	r := &ActionsGatewayV2Reconciler{Client: c, Scheme: scheme}

	res, err := r.reconcileDelete(context.Background(), ag)
	require.NoError(t, err)
	assert.Positive(t, res.RequeueAfter, "teardown must requeue while workers are still up")

	assert.NoError(t, c.Get(context.Background(), types.NamespacedName{Namespace: ns, Name: agcNameV2(ag)}, &appsv1.Deployment{}),
		"the AGC Deployment must survive the wait — it is the only thing that can reap the workers")
}

// TestReconcileDeleteV2_ProceedsOnceDrained: zero counts release the gate immediately.
// The counts fall as soon as the AGC ISSUES its deletes, because its reaper stops
// counting a pod that already carries a deletion timestamp — from that moment the
// kubelet finishes the pod with no controller involved.
func TestReconcileDeleteV2_ProceedsOnceDrained(t *testing.T) {
	scheme := actionsGatewayV2TestScheme(t)
	ns := "team-a"
	ag := deletingV2GatewayFor(10 * time.Second)
	dep := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: agcNameV2(ag), Namespace: ns}}

	c := fake.NewClientBuilder().WithScheme(scheme).
		WithObjects(ag, dep, workingRunnerSet("drained", ns, 0, 0)).Build()
	r := &ActionsGatewayV2Reconciler{Client: c, Scheme: scheme}

	_, err := r.reconcileDelete(context.Background(), ag)
	require.NoError(t, err)
	assert.Error(t, c.Get(context.Background(), types.NamespacedName{Namespace: ns, Name: agcNameV2(ag)}, &appsv1.Deployment{}),
		"a drained gateway must tear down on the first pass, with no added latency")
}

// TestReconcileDeleteV2_HoldsForAFinishedWorker: a worker pod whose job
// finished is in no job count, yet only the AGC deletes it before completedPodTTL.
// Zero counts alone must not release the gate while such a pod has no deletion
// timestamp; once it does, teardown proceeds.
func TestReconcileDeleteV2_HoldsForAFinishedWorker(t *testing.T) {
	scheme := actionsGatewayV2TestScheme(t)
	ns := "team-a"
	ag := deletingV2GatewayFor(10 * time.Second)
	dep := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: agcNameV2(ag), Namespace: ns}}
	finished := workerPod("drained-w1", ns, "drained")
	finished.Status.Phase = corev1.PodSucceeded

	c := fake.NewClientBuilder().WithScheme(scheme).
		WithObjects(ag, dep, workloadNP(ag), workingRunnerSet("drained", ns, 0, 0), finished).Build()
	r := &ActionsGatewayV2Reconciler{Client: c, Scheme: scheme}

	_, err := r.reconcileDelete(context.Background(), ag)
	require.NoError(t, err)
	assert.NoError(t, c.Get(context.Background(), types.NamespacedName{Namespace: ns, Name: agcNameV2(ag)}, &appsv1.Deployment{}),
		"the AGC is the finished worker's only reaper, so it must survive the wait")

	require.NoError(t, c.Delete(context.Background(), workerPod("drained-w1", ns, "drained")))
	_, err = r.reconcileDelete(context.Background(), ag)
	require.NoError(t, err)
	assert.Error(t, c.Get(context.Background(), types.NamespacedName{Namespace: ns, Name: agcNameV2(ag)}, &appsv1.Deployment{}),
		"with the finished worker deleted, teardown proceeds")
}

// TestReconcileDeleteV2_WorkerDrainTimesOut: an AGC that is crashed, scaled to zero or
// never healthy updates no counts, so the gate would hold the gateway forever. Past the
// deadline teardown proceeds and says what it is leaving behind.
func TestReconcileDeleteV2_WorkerDrainTimesOut(t *testing.T) {
	scheme := actionsGatewayV2TestScheme(t)
	ns := "team-a"
	ag := deletingV2GatewayFor(workerDrainTimeout + time.Minute)
	dep := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: agcNameV2(ag), Namespace: ns}}

	c := fake.NewClientBuilder().WithScheme(scheme).
		WithObjects(ag, dep, workingRunnerSet("stuck", ns, 2, 1)).Build()
	r := &ActionsGatewayV2Reconciler{Client: c, Scheme: scheme}

	_, err := r.reconcileDelete(context.Background(), ag)
	require.NoError(t, err)
	assert.Error(t, c.Get(context.Background(), types.NamespacedName{Namespace: ns, Name: agcNameV2(ag)}, &appsv1.Deployment{}),
		"teardown must not be held open forever by an AGC that will never reap")
}

// TestUndrainedRunnerSets_ScopeAndReporting: only sets bound to this gateway count, and
// the report names the counts so the operator can see what is holding teardown.
func TestUndrainedRunnerSets_ScopeAndReporting(t *testing.T) {
	ns := "team-a"
	ag := deletingV2GatewayFor(time.Second)

	neighbour := workingRunnerSet("neighbour", ns, 5, 5)
	neighbour.Spec.GatewayRef = gmcv2.ObjectRef{Name: "other-gw"}

	r := v2RollupReconciler(t,
		workingRunnerSet("busy", ns, 2, 3),
		workingRunnerSet("idle", ns, 0, 0),
		neighbour,
	)

	got := r.undrainedRunnerSets(context.Background(), ag)
	require.Len(t, got, 1, "an idle set and another gateway's set must not hold this teardown")
	assert.Equal(t, "busy (2 active, 3 pending)", got[0])
}

// workerPod is a pod the AGC provisioned for RunnerSet rs: selected by the workload
// NetworkPolicy and carrying the RunnerSet owner label.
func workerPod(name, ns, rs string) *corev1.Pod {
	return &corev1.Pod{ObjectMeta: metav1.ObjectMeta{
		Name: name, Namespace: ns,
		Labels: map[string]string{labelComponent: componentWorkload, labelRunnerSetOwner: rs},
	}}
}

// workloadNP is the gateway's workload NetworkPolicy, seeded so teardown has it to delete.
func workloadNP(ag *gmcv2.ActionsGateway) *networkingv1.NetworkPolicy {
	return &networkingv1.NetworkPolicy{ObjectMeta: metav1.ObjectMeta{Name: workloadNPNameV2(ag), Namespace: ag.Namespace}}
}

// TestReconcileDeleteV2_WorkerDrainTimeoutKeepsWorkloadPolicy: past the drain
// deadline teardown proceeds without the AGC, but a worker pod it never reaped is still
// running job code. Deleting the workload NetworkPolicy then would leave that pod with
// no egress restriction for up to maxWorkerLifetime, so the policy — and the gateway's
// finalizer — stay until the pod is gone. Everything else is still torn down.
func TestReconcileDeleteV2_WorkerDrainTimeoutKeepsWorkloadPolicy(t *testing.T) {
	scheme := actionsGatewayV2TestScheme(t)
	ns := "team-a"
	ag := deletingV2GatewayFor(workerDrainTimeout + time.Minute)
	dep := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: agcNameV2(ag), Namespace: ns}}

	c := fake.NewClientBuilder().WithScheme(scheme).
		WithObjects(ag, dep, workloadNP(ag), workingRunnerSet("stuck", ns, 1, 0), workerPod("stuck-w1", ns, "stuck")).Build()
	r := &ActionsGatewayV2Reconciler{Client: c, Scheme: scheme}

	res, err := r.reconcileDelete(context.Background(), ag)
	require.NoError(t, err)
	assert.Positive(t, res.RequeueAfter, "teardown must poll until the worker pod is gone")
	assert.NoError(t, c.Get(context.Background(), client.ObjectKeyFromObject(workloadNP(ag)), &networkingv1.NetworkPolicy{}),
		"the workload NetworkPolicy must outlive a worker pod still running job code")
	assert.Error(t, c.Get(context.Background(), types.NamespacedName{Namespace: ns, Name: agcNameV2(ag)}, &appsv1.Deployment{}),
		"the rest of the control plane is still torn down")
	var got gmcv2.ActionsGateway
	require.NoError(t, c.Get(context.Background(), client.ObjectKeyFromObject(ag), &got))
	assert.Contains(t, got.Finalizers, gmcv2.ActionsGatewayFinalizer, "the finalizer holds the policy's teardown open")

	// The pod goes: the next pass deletes the policy and releases the gateway.
	require.NoError(t, c.Delete(context.Background(), workerPod("stuck-w1", ns, "stuck")))
	_, err = r.reconcileDelete(context.Background(), &got)
	require.NoError(t, err)
	assert.True(t, apierrors.IsNotFound(c.Get(context.Background(), client.ObjectKeyFromObject(workloadNP(ag)), &networkingv1.NetworkPolicy{})),
		"with no worker pod left the workload NetworkPolicy is deleted")
}

// TestReconcileDeleteV2_TerminatingWorkerKeepsWorkloadPolicy: the healthy path.
// The AGC's counts reach zero as soon as it ISSUES its deletes, while the kubelet is
// still running the pod through its terminationGracePeriodSeconds, which the tenant
// template sets. A pod carrying a deletion timestamp is still running job code.
func TestReconcileDeleteV2_TerminatingWorkerKeepsWorkloadPolicy(t *testing.T) {
	scheme := actionsGatewayV2TestScheme(t)
	ns := "team-a"
	ag := deletingV2GatewayFor(10 * time.Second)
	pod := workerPod("drained-w1", ns, "drained")
	now := metav1.Now()
	pod.DeletionTimestamp = &now
	pod.Finalizers = []string{"test.actions-gateway.com/hold"}

	c := fake.NewClientBuilder().WithScheme(scheme).
		WithObjects(ag, workloadNP(ag), workingRunnerSet("drained", ns, 0, 0), pod).Build()
	r := &ActionsGatewayV2Reconciler{Client: c, Scheme: scheme}

	_, err := r.reconcileDelete(context.Background(), ag)
	require.NoError(t, err)
	assert.NoError(t, c.Get(context.Background(), client.ObjectKeyFromObject(workloadNP(ag)), &networkingv1.NetworkPolicy{}),
		"a terminating worker pod is still running job code and must stay confined")
}

// TestReconcileDeleteV2_OtherGatewaysWorkersDoNotHold: the hold is scoped to
// this gateway's RunnerSets and to pods whose RunnerSet no longer exists, so a
// neighbour gateway's busy workers in the same namespace never pin this teardown.
func TestReconcileDeleteV2_OtherGatewaysWorkersDoNotHold(t *testing.T) {
	scheme := actionsGatewayV2TestScheme(t)
	ns := "team-a"
	ag := deletingV2GatewayFor(10 * time.Second)
	neighbour := boundRunnerSet("neighbour", ns, "other-gw")

	c := fake.NewClientBuilder().WithScheme(scheme).
		WithObjects(ag, workloadNP(ag), neighbour, workerPod("neighbour-w1", ns, "neighbour")).Build()
	r := &ActionsGatewayV2Reconciler{Client: c, Scheme: scheme}

	_, err := r.reconcileDelete(context.Background(), ag)
	require.NoError(t, err)
	assert.True(t, apierrors.IsNotFound(c.Get(context.Background(), client.ObjectKeyFromObject(workloadNP(ag)), &networkingv1.NetworkPolicy{})),
		"another gateway's worker pods must not hold this gateway's teardown")
}

// TestReconcileDeleteV2_OrphanedWorkerKeepsWorkloadPolicy: a RunnerSet
// deleted with its gateway sheds its finalizer without waiting for its pods, so a
// terminating worker can outlive the set that bound it. Its owner gone, the pod still
// runs job code, so it holds the policy too.
func TestReconcileDeleteV2_OrphanedWorkerKeepsWorkloadPolicy(t *testing.T) {
	scheme := actionsGatewayV2TestScheme(t)
	ns := "team-a"
	ag := deletingV2GatewayFor(10 * time.Second)
	pod := workerPod("gone-w1", ns, "gone")
	now := metav1.Now()
	pod.DeletionTimestamp = &now
	pod.Finalizers = []string{"test.actions-gateway.com/hold"}

	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(ag, workloadNP(ag), pod).Build()
	r := &ActionsGatewayV2Reconciler{Client: c, Scheme: scheme}

	_, err := r.reconcileDelete(context.Background(), ag)
	require.NoError(t, err)
	assert.NoError(t, c.Get(context.Background(), client.ObjectKeyFromObject(workloadNP(ag)), &networkingv1.NetworkPolicy{}),
		"a terminating worker whose RunnerSet is already gone must stay confined")
}

// TestReconcileDeleteV2_TerminatingNamespaceSkipsHold: deleting the
// namespace revokes the reader binding the Pod list rides on, and the namespace
// controller deletes the policy and the pods itself, so the hold neither can run nor
// protects anything there.
func TestReconcileDeleteV2_TerminatingNamespaceSkipsHold(t *testing.T) {
	scheme := actionsGatewayV2TestScheme(t)
	ns := "team-a"
	ag := deletingV2GatewayFor(10 * time.Second)
	now := metav1.Now()
	nsObj := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns, DeletionTimestamp: &now, Finalizers: []string{"kubernetes"}}}

	c := fake.NewClientBuilder().WithScheme(scheme).
		WithObjects(ag, nsObj, workloadNP(ag), workingRunnerSet("drained", ns, 0, 0), workerPod("drained-w1", ns, "drained")).Build()
	r := &ActionsGatewayV2Reconciler{Client: c, Scheme: scheme}

	_, err := r.reconcileDelete(context.Background(), ag)
	require.NoError(t, err)
	assert.True(t, apierrors.IsNotFound(c.Get(context.Background(), client.ObjectKeyFromObject(workloadNP(ag)), &networkingv1.NetworkPolicy{})),
		"a terminating namespace must not hold the gateway on a Pod list it can no longer authorize")
}

// TestReconcileDeleteV2_WaitsForRunnerSetFinalizers: the AGC is the only thing that
// removes a set's finalizer, so it must outlive the wait. The wait ends at the drain
// deadline, and is skipped where nothing could end it.
func TestReconcileDeleteV2_WaitsForRunnerSetFinalizers(t *testing.T) {
	const ns = "team-a"
	heldSet := func(gw string) *gmcv2.RunnerSet {
		rs := boundRunnerSet("idle", ns, gw)
		rs.Finalizers = []string{gmcv2.RunnerSetFinalizer}
		return rs
	}
	terminatingNS := func() *corev1.Namespace {
		now := metav1.Now()
		return &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns, DeletionTimestamp: &now, Finalizers: []string{"test/hold"}}}
	}
	for name, tc := range map[string]struct {
		since time.Duration
		objs  []client.Object
		waits bool
	}{
		"a bound set still holds it":      {10 * time.Second, []client.Object{heldSet("gw")}, true},
		"released":                        {10 * time.Second, []client.Object{boundRunnerSet("idle", ns, "gw")}, false},
		"another gateway's set holds it":  {10 * time.Second, []client.Object{heldSet("other-gw")}, false},
		"past the deadline":               {workerDrainTimeout + time.Minute, []client.Object{heldSet("gw")}, false},
		"the namespace is being deleted":  {10 * time.Second, []client.Object{heldSet("gw"), terminatingNS()}, false},
		"held under some other finalizer": {10 * time.Second, []client.Object{func() client.Object { rs := heldSet("gw"); rs.Finalizers = []string{"example.com/hold"}; return rs }()}, false},
	} {
		t.Run(name, func(t *testing.T) {
			scheme := actionsGatewayV2TestScheme(t)
			ag := deletingV2GatewayFor(tc.since)
			dep := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: agcNameV2(ag), Namespace: ns}}
			c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(ag, dep).WithObjects(tc.objs...).Build()
			r := &ActionsGatewayV2Reconciler{Client: c, Scheme: scheme}

			_, err := r.reconcileDelete(context.Background(), ag)
			require.NoError(t, err)
			err = c.Get(context.Background(), client.ObjectKeyFromObject(dep), &appsv1.Deployment{})
			if tc.waits {
				assert.NoError(t, err, "the AGC must outlive the wait")
			} else {
				assert.True(t, apierrors.IsNotFound(err), "teardown must proceed, got %v", err)
			}
		})
	}
}
