package controller

import (
	"context"
	"errors"
	"log/slog"
	"testing"
	"time"

	"github.com/actions-gateway/github-actions-gateway/agc/internal/provisioner"
	"github.com/actions-gateway/github-actions-gateway/api/v2"
	"github.com/actions-gateway/github-actions-gateway/scaleset"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

var recordNow = time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)

const recordURL = "https://github.com/x"

func recordGateway() *v2.ActionsGateway {
	gw := gwObj("gw", "ns", "")
	gw.UID = "gw-uid"
	return gw
}

func recordSet(label string, records ...v2.ScaleSetRecord) *v2.RunnerSet {
	return rsObj("set", "ns", func(rs *v2.RunnerSet) {
		rs.UID = "rs-uid"
		rs.Spec.RunnerLabels = []string{label}
		rs.Status.ScaleSets = records
	})
}

func liveRecord(name string, id int64) v2.ScaleSetRecord {
	return v2.ScaleSetRecord{Name: name, GitHubURL: recordURL, GatewayUID: "gw-uid", RunnerSetUID: "rs-uid", ID: id}
}

// retiringRecord is an entry whose deadline is that long after recordNow.
func retiringRecord(name string, id int64, left time.Duration) v2.ScaleSetRecord {
	rec := liveRecord(name, id)
	deadline := metav1.NewTime(recordNow.Add(left))
	since := metav1.NewTime(deadline.Add(-defaultScaleSetDrainTimeout))
	rec.RetiringSince, rec.Deadline = &since, &deadline
	rec.DrainTimeout = &metav1.Duration{Duration: defaultScaleSetDrainTimeout}
	return rec
}

// deletedAnHourAgo is rs deleted an hour before recordNow.
func deletedAnHourAgo(rs *v2.RunnerSet) *v2.RunnerSet {
	at := metav1.NewTime(recordNow.Add(-time.Hour))
	rs.DeletionTimestamp = &at
	return rs
}

func TestScaleSetRecords(t *testing.T) {
	other := func(rec v2.ScaleSetRecord, mut func(*v2.ScaleSetRecord)) v2.ScaleSetRecord {
		mut(&rec)
		return rec
	}
	for name, tc := range map[string]struct {
		rs       *v2.RunnerSet
		url      string
		siblings []string
		unserved bool
		liveID   int64
		want     []v2.ScaleSetRecord
	}{
		"first reconcile records the live name with no id": {
			rs: recordSet("ci"), want: []v2.ScaleSetRecord{liveRecord("ci", 0)},
		},
		"the id is filled in once known": {
			rs: recordSet("ci", liveRecord("ci", 0)), liveID: 29, want: []v2.ScaleSetRecord{liveRecord("ci", 29)},
		},
		"an unknown id does not clear a recorded one": {
			rs: recordSet("ci", liveRecord("ci", 29)), want: []v2.ScaleSetRecord{liveRecord("ci", 29)},
		},
		"a rename retires the old entry and adds the new": {
			rs:   recordSet("ci-large", liveRecord("ci", 29)),
			want: []v2.ScaleSetRecord{retiringRecord("ci", 29, 24*time.Hour), liveRecord("ci-large", 0)},
		},
		"a rename of a set that is not served records no new name": {
			rs: recordSet("ci-large", liveRecord("ci", 29)), unserved: true,
			want: []v2.ScaleSetRecord{retiringRecord("ci", 29, 24*time.Hour)},
		},
		"a running clock is not restarted": {
			rs:   recordSet("ci-large", retiringRecord("ci", 29, time.Hour), liveRecord("ci-large", 31)),
			want: []v2.ScaleSetRecord{retiringRecord("ci", 29, time.Hour), liveRecord("ci-large", 31)},
		},
		"a deadline brought forward by hand stays": {
			rs: recordSet("ci-large", other(retiringRecord("ci", 29, 24*time.Hour), func(r *v2.ScaleSetRecord) {
				d := metav1.NewTime(recordNow)
				r.Deadline = &d
			}), liveRecord("ci-large", 31)),
			want: []v2.ScaleSetRecord{other(retiringRecord("ci", 29, 24*time.Hour), func(r *v2.ScaleSetRecord) {
				d := metav1.NewTime(recordNow)
				r.Deadline = &d
			}), liveRecord("ci-large", 31)},
		},
		"a delete gives the live name up from when it was made": {
			rs: deletedAnHourAgo(recordSet("ci", liveRecord("ci", 29))), unserved: true,
			want: []v2.ScaleSetRecord{retiringRecord("ci", 29, 23*time.Hour)},
		},
		"a delete does not restart a running clock": {
			rs: deletedAnHourAgo(recordSet("ci-large", retiringRecord("ci", 29, time.Hour))), unserved: true,
			want: []v2.ScaleSetRecord{retiringRecord("ci", 29, time.Hour)},
		},
		"a lapsed entry is dropped": {
			rs:   recordSet("ci-large", retiringRecord("ci", 29, -15*time.Minute), liveRecord("ci-large", 31)),
			want: []v2.ScaleSetRecord{liveRecord("ci-large", 31)},
		},
		"a rename back ends the retirement and keeps the scale set": {
			rs:   recordSet("ci", retiringRecord("ci", 29, time.Hour), liveRecord("ci-large", 31)),
			want: []v2.ScaleSetRecord{liveRecord("ci", 29), retiringRecord("ci-large", 31, 24*time.Hour)},
		},
		"a rename back to a lapsed name starts a new record": {
			rs:   recordSet("ci", retiringRecord("ci", 29, -time.Hour)),
			want: []v2.ScaleSetRecord{liveRecord("ci", 0)},
		},
		"moving to another organization retires the unchanged label": {
			rs: recordSet("ci", liveRecord("ci", 29)), url: "https://github.com/y",
			want: []v2.ScaleSetRecord{retiringRecord("ci", 29, 24*time.Hour),
				other(liveRecord("ci", 0), func(r *v2.ScaleSetRecord) { r.GitHubURL = "https://github.com/y" })},
		},
		"another spelling of the organization retires nothing": {
			rs: recordSet("ci", liveRecord("ci", 29)), url: "https://github.com/X/",
			want: []v2.ScaleSetRecord{liveRecord("ci", 29)},
		},
		"a gateway re-created under a rename leaves the old name alone": {
			rs:   recordSet("ci-large", other(liveRecord("ci", 29), func(r *v2.ScaleSetRecord) { r.GatewayUID = "old-gw" })),
			want: []v2.ScaleSetRecord{liveRecord("ci-large", 0)},
		},
		"a gateway re-created on another organization leaves the old scale set alone": {
			rs:   recordSet("ci", other(liveRecord("ci", 29), func(r *v2.ScaleSetRecord) { r.GatewayUID = "old-gw" })),
			url:  "https://github.com/y",
			want: []v2.ScaleSetRecord{other(liveRecord("ci", 0), func(r *v2.ScaleSetRecord) { r.GitHubURL = "https://github.com/y" })},
		},
		"a retirement survives its gateway being re-created": {
			rs: recordSet("ci-large", other(retiringRecord("ci", 29, time.Hour), func(r *v2.ScaleSetRecord) { r.GatewayUID = "old-gw" })),
			want: []v2.ScaleSetRecord{
				other(retiringRecord("ci", 29, time.Hour), func(r *v2.ScaleSetRecord) { r.GatewayUID = "old-gw" }),
				liveRecord("ci-large", 0)},
		},
		"entries restored into a re-created set are dropped": {
			rs:   recordSet("ci-large", other(retiringRecord("ci", 29, time.Hour), func(r *v2.ScaleSetRecord) { r.RunnerSetUID = "old-rs" })),
			want: []v2.ScaleSetRecord{liveRecord("ci-large", 0)},
		},
		"a name a sibling serves is dropped": {
			rs: recordSet("ci-large", retiringRecord("ci", 29, time.Hour), liveRecord("ci-large", 31)), siblings: []string{"ci"},
			want: []v2.ScaleSetRecord{liveRecord("ci-large", 31)},
		},
	} {
		t.Run(name, func(t *testing.T) {
			gw := recordGateway()
			if tc.url != "" {
				gw.Spec.GitHubURL = tc.url
			}
			got := scaleSetRecords(tc.rs, recordInputs{
				gateway:       gw,
				gatewayStored: func(uid types.UID) bool { return uid == gw.UID },
				servedBySibling: func(name string) bool {
					for _, s := range tc.siblings {
						if s == name {
							return true
						}
					}
					return false
				},
				timeout:   scaleSetDrainTimeout(tc.rs),
				deletedAt: tc.rs.DeletionTimestamp,
				serve:     !tc.unserved,
				liveID:    tc.liveID,
				now:       recordNow,
			})
			require.Len(t, got, len(tc.want))
			for i := range tc.want {
				assert.True(t, tc.want[i].RetiringSince.Equal(got[i].RetiringSince) && tc.want[i].Deadline.Equal(got[i].Deadline),
					"entry %d: want %+v, got %+v", i, tc.want[i], got[i])
				got[i].RetiringSince, got[i].Deadline = tc.want[i].RetiringSince, tc.want[i].Deadline
				assert.Equal(t, tc.want[i], got[i])
			}
		})
	}
}

func recordClient(t *testing.T, funcs interceptor.Funcs, objs ...client.Object) client.Client {
	t.Helper()
	return fake.NewClientBuilder().WithScheme(runnerSetTestScheme(t)).WithObjects(objs...).
		WithStatusSubresource(&v2.RunnerSet{}).WithInterceptorFuncs(funcs).Build()
}

func recordReconciler(c client.Client) *RunnerSetReconciler {
	return &RunnerSetReconciler{Client: c, APIReader: c, Now: func() time.Time { return recordNow }}
}

func storedSet(t *testing.T, c client.Client) *v2.RunnerSet {
	t.Helper()
	var rs v2.RunnerSet
	require.NoError(t, c.Get(context.Background(), types.NamespacedName{Namespace: "ns", Name: "set"}, &rs))
	return &rs
}

// An operator removes the old name's entry after the AGC read the set and before it
// writes. The write must not bring the entry back, nor may the status write that
// follows it.
func TestRecordScaleSets_ConflictKeepsAHandEdit(t *testing.T) {
	ctx := context.Background()
	edited := false
	c := recordClient(t, interceptor.Funcs{
		SubResourceUpdate: func(ctx context.Context, c client.Client, sub string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
			if !edited {
				edited = true
				var rs v2.RunnerSet
				if err := c.Get(ctx, client.ObjectKeyFromObject(obj), &rs); err != nil {
					return err
				}
				rs.Status.ScaleSets = nil
				if err := c.Status().Update(ctx, &rs); err != nil {
					return err
				}
			}
			return c.SubResource(sub).Update(ctx, obj, opts...)
		},
	}, recordGateway(), recordSet("ci-large", liveRecord("ci", 29)))
	r := recordReconciler(c)

	rs := storedSet(t, c)
	require.NoError(t, r.recordScaleSets(ctx, slog.Default(), rs, recordGateway(), true, 0))
	require.True(t, edited)
	assert.Equal(t, []v2.ScaleSetRecord{liveRecord("ci-large", 0)}, storedSet(t, c).Status.ScaleSets,
		"the old name was free in between, so nothing may reserve it again")

	require.NoError(t, r.Status().Update(ctx, rs), "rs carries the version it was given")
	assert.Equal(t, []v2.ScaleSetRecord{liveRecord("ci-large", 0)}, storedSet(t, c).Status.ScaleSets)
}

func TestRecordScaleSets_StopsWhenTheStoredObjectsMoved(t *testing.T) {
	deleting := recordGateway()
	deleting.Finalizers = []string{"x/y"}
	now := metav1.NewTime(recordNow)
	deleting.DeletionTimestamp = &now
	recreated := recordGateway()
	recreated.UID = "new-gw"
	for name, objs := range map[string][]client.Object{
		"the label was edited again": {recordGateway(), recordSet("third")},
		"the set is gone":            {recordGateway()},
		"the gateway is gone":        {recordSet("ci")},
		"the gateway is terminating": {deleting, recordSet("ci")},
		"the gateway was re-created": {recreated, recordSet("ci")},
	} {
		t.Run(name, func(t *testing.T) {
			c := recordClient(t, interceptor.Funcs{}, objs...)
			err := recordReconciler(c).recordScaleSets(context.Background(), slog.Default(), recordSet("ci"), recordGateway(), true, 0)
			require.ErrorIs(t, err, errScaleSetRecordOutdated)
		})
	}
}

// A name that could not be recorded is not registered at GitHub: the client factory is
// the first step of registering.
func TestEnsureScaleSetListener_RegistersNothingItCouldNotRecord(t *testing.T) {
	forbidden := apierrors.NewForbidden(schema.GroupResource{Resource: "runnersets"}, "set", errors.New("denied by policy"))
	c := recordClient(t, interceptor.Funcs{
		SubResourceUpdate: func(context.Context, client.Client, string, client.Object, ...client.SubResourceUpdateOption) error {
			return forbidden
		},
	}, recordGateway(), recordSet("ci"))
	r := recordReconciler(c)
	r.ensureMaps()
	registering := false
	r.ScaleSetClientFactory = func(*v2.RunnerSet, *v2.ActionsGateway) (*scaleset.Client, error) {
		registering = true
		return nil, errors.New("reached the client")
	}

	rs := storedSet(t, c)
	_, err := r.ensureScaleSetListener(context.Background(), slog.Default(), client.ObjectKeyFromObject(rs), rs, &resolvedRefs{gateway: recordGateway()})
	require.ErrorIs(t, err, forbidden)
	assert.False(t, registering)
}

// On a CRD without the field the API server drops it and reports success. The AGC
// carries on as it did before the record existed.
func TestRecordScaleSets_FieldDroppedByAnOlderCRD(t *testing.T) {
	c := recordClient(t, interceptor.Funcs{
		SubResourceUpdate: func(ctx context.Context, c client.Client, sub string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
			pruned := obj.DeepCopyObject().(*v2.RunnerSet)
			pruned.Status.ScaleSets = nil
			return c.SubResource(sub).Update(ctx, pruned, opts...)
		},
	}, recordGateway(), recordSet("ci"))
	rs := storedSet(t, c)
	require.NoError(t, recordReconciler(c).recordScaleSets(context.Background(), slog.Default(), rs, recordGateway(), true, 0))
	assert.Empty(t, rs.Status.ScaleSets, "rs must say what is stored, not what was asked for")
}

func TestScaleSetRetiringCondition(t *testing.T) {
	r := recordReconciler(nil)
	rs := recordSet("ci-large", retiringRecord("ci", 29, time.Hour), retiringRecord("older", 7, time.Minute), liveRecord("ci-large", 31))
	assert.Equal(t, 16*time.Minute, r.applyScaleSetRetiringCondition(rs), "the first entry to lapse wakes the set")
	c := meta.FindStatusCondition(rs.Status.Conditions, v2.ConditionScaleSetRetiring)
	require.NotNil(t, c)
	assert.Equal(t, metav1.ConditionTrue, c.Status)
	assert.Equal(t, v2.ReasonNameReserved, c.Reason)
	assert.Contains(t, c.Message, `"ci" on https://github.com/x, deadline 2026-12-28T13:00:00Z`)
	assert.NotContains(t, c.Message, "ci-large")

	rs.Status.ScaleSets = []v2.ScaleSetRecord{liveRecord("ci-large", 31)}
	assert.Zero(t, r.applyScaleSetRetiringCondition(rs))
	c = meta.FindStatusCondition(rs.Status.Conditions, v2.ConditionScaleSetRetiring)
	assert.Equal(t, metav1.ConditionFalse, c.Status)
}

func TestSiblingsRetiring(t *testing.T) {
	holder := recordSet("ci-large", retiringRecord("ci", 29, time.Hour))
	otherGateway := recordSet("x", retiringRecord("ci", 29, time.Hour))
	otherGateway.Name, otherGateway.Spec.GatewayRef.Name = "elsewhere", "gw2"
	taker := recordSet("ci", liveRecord("ci", 29))
	taker.Name = "taker"
	r := recordReconciler(recordClient(t, interceptor.Funcs{}, holder, otherGateway, taker))
	got := r.siblingsRetiring(context.Background(), taker)
	require.Len(t, got, 1)
	assert.Equal(t, "set", got[0].Name)
}

// Only a sibling's own live entry takes a name over. Its label alone reserves nothing
// once it changes, so the retiring entry has to stay.
func TestRecordScaleSets_SiblingTakesOnlyANameItRecorded(t *testing.T) {
	for name, tc := range map[string]struct {
		sibling []v2.ScaleSetRecord
		mutate  func(*v2.RunnerSet)
		dropped bool
	}{
		"its label alone":                    {},
		"its own live entry":                 {sibling: []v2.ScaleSetRecord{liveRecord("ci", 29)}, dropped: true},
		"its own retiring entry":             {sibling: []v2.ScaleSetRecord{retiringRecord("ci", 29, time.Hour)}},
		"an entry for a re-created set":      {sibling: []v2.ScaleSetRecord{liveRecord("ci", 29)}, mutate: func(rs *v2.RunnerSet) { rs.UID = "new" }},
		"an entry for a re-created gateway":  {sibling: []v2.ScaleSetRecord{liveRecord("ci", 29)}, mutate: func(rs *v2.RunnerSet) { rs.Status.ScaleSets[0].GatewayUID = "old" }},
		"a live entry it has renamed itself": {sibling: []v2.ScaleSetRecord{liveRecord("ci", 29)}, mutate: func(rs *v2.RunnerSet) { rs.Spec.RunnerLabels = []string{"third"} }},
	} {
		t.Run(name, func(t *testing.T) {
			sibling := recordSet("ci", tc.sibling...)
			sibling.Name = "sibling"
			if tc.mutate != nil {
				tc.mutate(sibling)
			}
			c := recordClient(t, interceptor.Funcs{}, recordGateway(), sibling,
				recordSet("ci-large", retiringRecord("ci", 29, time.Hour), liveRecord("ci-large", 31)))
			rs := storedSet(t, c)
			require.NoError(t, recordReconciler(c).recordScaleSets(context.Background(), slog.Default(), rs, recordGateway(), true, 31))
			assert.Equal(t, tc.dropped, len(storedSet(t, c).Status.ScaleSets) == 1)
		})
	}
}

// A set renamed while its template is missing is never served under the new name, and
// the old one is still given up from then on.
func TestRunnerSetReconcile_UnresolvedSetStartsTheRetirement(t *testing.T) {
	rs := recordSet("ci-large", liveRecord("ci", 29))
	rs.Finalizers = []string{runnerSetFinalizer}
	c := recordClient(t, interceptor.Funcs{}, recordGateway(), rs)
	r := recordReconciler(c)
	r.Provisioner = provisioner.NewProvisioner(c, nil, slog.Default())
	r.ScaleSetClientFactory = func(*v2.RunnerSet, *v2.ActionsGateway) (*scaleset.Client, error) {
		return nil, errors.New("no credentials")
	}
	res, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(rs)})
	require.NoError(t, err)

	got := storedSet(t, c)
	require.Len(t, got.Status.ScaleSets, 1, "the new name is not registered, so it is not recorded")
	require.NotNil(t, got.Status.ScaleSets[0].Deadline)
	assert.True(t, got.Status.ScaleSets[0].Deadline.Time.Equal(recordNow.Add(defaultScaleSetDrainTimeout)))
	cond := meta.FindStatusCondition(got.Status.Conditions, v2.ConditionScaleSetRetiring)
	require.NotNil(t, cond)
	assert.Equal(t, v2.ReasonScaleSetDrainFailing, cond.Reason)
	assert.Contains(t, cond.Message, "no credentials")
	assert.Equal(t, scaleSetDrainRetry, res.RequeueAfter, "a drain that could not start is tried again")
}
