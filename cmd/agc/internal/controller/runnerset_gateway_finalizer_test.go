package controller

import (
	"context"
	"errors"
	"log/slog"
	"testing"
	"time"

	"github.com/actions-gateway/github-actions-gateway/api/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

func terminatingRecordGateway() *v2.ActionsGateway {
	gw := terminatingGateway("gw", "ns")
	gw.UID = "gw-uid"
	return gw
}

func held(rs *v2.RunnerSet) *v2.RunnerSet {
	rs.Finalizers = []string{runnerSetFinalizer}
	return rs
}

func finalizerReconciler(t *testing.T, funcs interceptor.Funcs, objs ...client.Object) *RunnerSetReconciler {
	t.Helper()
	c := fake.NewClientBuilder().WithScheme(runnerSetTestScheme(t)).WithObjects(objs...).
		WithStatusSubresource(&v2.RunnerSet{}).WithInterceptorFuncs(funcs).Build()
	return &RunnerSetReconciler{Client: c, Log: slog.Default(), Metrics: reapTestMetrics(),
		Recorder: events.NewFakeRecorder(8), Now: func() time.Time { return recordNow }}
}

func reconciledSet(t *testing.T, r *RunnerSetReconciler) (*v2.RunnerSet, error) {
	t.Helper()
	key := client.ObjectKey{Namespace: "ns", Name: "set"}
	_, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: key})
	var got v2.RunnerSet
	require.NoError(t, r.Get(context.Background(), key, &got))
	return &got, err
}

// The AGC is the only thing that removes the finalizer, so one added while its gateway
// is going away, or already gone, would hang the set's own deletion later.
func TestRunnerSetReconcile_FinalizerFollowsTheGateway(t *testing.T) {
	for name, tc := range map[string]struct {
		gateway *v2.ActionsGateway
		held    bool
		want    bool
	}{
		"added under a live gateway":             {recordGateway(), false, true},
		"removed under a terminating gateway":    {terminatingRecordGateway(), true, false},
		"not added under a terminating gateway":  {terminatingRecordGateway(), false, false},
		"not added when the gateway is missing":  {nil, false, false},
		"left in place when the gateway is gone": {nil, true, true},
	} {
		t.Run(name, func(t *testing.T) {
			rs := recordSet("ci")
			if tc.held {
				held(rs)
			}
			objs := []client.Object{rs}
			if tc.gateway != nil {
				objs = append(objs, tc.gateway)
			}
			r := finalizerReconciler(t, interceptor.Funcs{}, objs...)
			for range 2 {
				got, err := reconciledSet(t, r)
				require.NoError(t, err)
				assert.Equal(t, tc.want, len(got.Finalizers) == 1, "finalizers %v", got.Finalizers)
			}
		})
	}
}

// A name given up just before its gateway was deleted has no clock yet. It gets one
// before the finalizer goes, because without it the entry stops counting with the gateway.
func TestRunnerSetReconcile_TerminatingGatewayStartsAPendingRetirement(t *testing.T) {
	running := retiringRecord("ci-older", 7, time.Hour)
	r := finalizerReconciler(t, interceptor.Funcs{}, terminatingRecordGateway(),
		held(recordSet("ci-large", running, liveRecord("ci", 29))))

	got, err := reconciledSet(t, r)
	require.NoError(t, err)
	assert.Empty(t, got.Finalizers)
	require.Len(t, got.Status.ScaleSets, 2, "the live name is not recorded: nothing serves it")
	assert.True(t, got.Status.ScaleSets[0].Deadline.Equal(running.Deadline), "a running clock is not restarted")
	pending := got.Status.ScaleSets[1]
	require.NotNil(t, pending.RetiringSince)
	require.NotNil(t, pending.Deadline)
	assert.True(t, pending.Deadline.Time.Equal(recordNow.Add(defaultScaleSetDrainTimeout)))
	assert.True(t, meta.IsStatusConditionTrue(got.Status.Conditions, v2.ConditionScaleSetRetiring))
}

func TestRunnerSetReconcile_TerminatingGatewayKeepsTheFinalizerUntilTheRecordIsStored(t *testing.T) {
	fail := true
	funcs := interceptor.Funcs{SubResourceUpdate: func(ctx context.Context, c client.Client, sub string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
		if fail {
			fail = false
			return errors.New("apiserver unavailable")
		}
		return c.SubResource(sub).Update(ctx, obj, opts...)
	}}
	r := finalizerReconciler(t, funcs, terminatingRecordGateway(), held(recordSet("ci-large", liveRecord("ci", 29))))

	got, err := reconciledSet(t, r)
	require.Error(t, err)
	assert.Contains(t, got.Finalizers, runnerSetFinalizer, "the GMC must keep this AGC for the retry")

	got, err = reconciledSet(t, r)
	require.NoError(t, err)
	assert.Empty(t, got.Finalizers)
	require.Len(t, got.Status.ScaleSets, 1)
	assert.NotNil(t, got.Status.ScaleSets[0].Deadline)
}
