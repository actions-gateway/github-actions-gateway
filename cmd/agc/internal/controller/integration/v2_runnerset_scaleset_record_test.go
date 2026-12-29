//go:build integration

package integration_test

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/actions-gateway/github-actions-gateway/agc/internal/controller"
	"github.com/actions-gateway/github-actions-gateway/api/v2"
	"github.com/actions-gateway/github-actions-gateway/scaleset"
	"github.com/actions-gateway/github-actions-gateway/scaleset/scalesettest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// recordFixture is one gateway and one served set in ns, with the reconciler running.
type recordFixture struct {
	t    *testing.T
	key  types.NamespacedName
	srv  *scalesettest.Server
	gw   *v2.ActionsGateway
	stop func()
}

// before runs against the GitHub stub ahead of the reconciler.
func newRecordFixture(t *testing.T, ns, label string, before ...func(*scalesettest.Server)) *recordFixture {
	t.Helper()
	createNSForAGC(t, ns)
	srv := scalesettest.New()
	t.Cleanup(srv.Close)
	for _, fn := range before {
		fn(srv)
	}
	gw := newGatewayForSet("gw", ns, "")
	tmpl := newRunnerTemplate("tmpl", ns)
	rs := newScaleSetRunnerSet("set", ns, "gw", label, 3)
	for _, obj := range []client.Object{gw, tmpl, rs} {
		require.NoError(t, k8sClient.Create(ctx, obj))
		t.Cleanup(func() { _ = client.IgnoreNotFound(k8sClient.Delete(context.Background(), obj)) })
	}
	f := &recordFixture{t: t, key: client.ObjectKeyFromObject(rs), srv: srv, gw: gw}
	f.stop = startRecordReconciler(t, srv)
	return f
}

// startRecordReconciler starts an AGC whose drains never find a queue empty, so an entry
// stays for the test to look at.
func startRecordReconciler(t *testing.T, srv *scalesettest.Server) func() {
	t.Helper()
	_, stop := startRunnerSetReconcilerWithScaleSetClients(t, scaleSetClientsFor(srv), func(r *controller.RunnerSetReconciler) {
		r.ScaleSetDrainReadingGap = time.Hour
	})
	return stop
}

func (f *recordFixture) get() *v2.RunnerSet {
	f.t.Helper()
	var rs v2.RunnerSet
	require.NoError(f.t, k8sClient.Get(ctx, f.key, &rs))
	return &rs
}

func (f *recordFixture) entry(name string) *v2.ScaleSetRecord {
	rs := f.get()
	for i := range rs.Status.ScaleSets {
		if rs.Status.ScaleSets[i].Name == name {
			return &rs.Status.ScaleSets[i]
		}
	}
	return nil
}

func (f *recordFixture) rename(label string) {
	f.t.Helper()
	body, err := json.Marshal(map[string]any{"spec": map[string]any{"runnerLabels": []string{label}}})
	require.NoError(f.t, err)
	require.NoError(f.t, k8sClient.Patch(ctx, f.get(), client.RawPatch(types.MergePatchType, body)))
}

// setEntries replaces the stored entries, as an operator editing the status would.
func (f *recordFixture) setEntries(records ...v2.ScaleSetRecord) {
	f.t.Helper()
	if records == nil {
		records = []v2.ScaleSetRecord{}
	}
	body, err := json.Marshal(map[string]any{"status": map[string]any{"scaleSets": records}})
	require.NoError(f.t, err)
	require.NoError(f.t, k8sClient.Status().Patch(ctx, f.get(), client.RawPatch(types.MergePatchType, body)))
}

// waitServed waits until name is the live entry, with the id GitHub gave its scale set.
func (f *recordFixture) waitServed(name string) *v2.ScaleSetRecord {
	f.t.Helper()
	var rec *v2.ScaleSetRecord
	require.Eventually(f.t, func() bool {
		id, ok := f.srv.ScaleSetIDByName(name)
		rec = f.entry(name)
		return ok && f.srv.HasActiveSession(id) && rec != nil && rec.ID == int64(id) && rec.RetiringSince == nil
	}, 20*time.Second, 50*time.Millisecond, "%q must be served and recorded with its id", name)
	return rec
}

func (f *recordFixture) waitRetiring(name string) *v2.ScaleSetRecord {
	f.t.Helper()
	var rec *v2.ScaleSetRecord
	require.Eventually(f.t, func() bool {
		rec = f.entry(name)
		return rec != nil && rec.RetiringSince != nil
	}, 20*time.Second, 50*time.Millisecond, "%q must be retiring", name)
	return rec
}

func TestV2_ScaleSetRecord_RenameRestartAndHandEdits(t *testing.T) {
	f := newRecordFixture(t, "v2-record-rename", "rec-old")
	live := f.waitServed("rec-old")
	assert.Equal(t, f.gw.UID, live.GatewayUID)
	assert.Equal(t, f.get().UID, live.RunnerSetUID)
	assert.Equal(t, f.gw.Spec.GitHubURL, live.GitHubURL)

	f.setEntries()
	restored := f.waitServed("rec-old")
	assert.Equal(t, live.ID, restored.ID, "a live entry removed by hand comes back with its id")

	f.rename("rec-new")
	f.waitServed("rec-new")
	old := f.waitRetiring("rec-old")
	assert.Equal(t, live.ID, old.ID)
	assert.WithinDuration(t, time.Now().Add(24*time.Hour), old.Deadline.Time, time.Minute)
	require.Eventually(t, func() bool {
		c := meta.FindStatusCondition(f.get().Status.Conditions, v2.ConditionScaleSetRetiring)
		return c != nil && c.Status == metav1.ConditionTrue && c.Reason == v2.ReasonScaleSetDraining
	}, 10*time.Second, 50*time.Millisecond)

	// Written with the AGC stopped, so the restarted one meets a deadline it did not set.
	f.stop()
	newLive := f.entry("rec-new")
	forward := *old
	d := metav1.NewTime(time.Now().Add(2 * time.Hour).Truncate(time.Second))
	forward.Deadline = &d
	f.setEntries(*newLive, forward)
	f.stop = startRecordReconciler(t, f.srv)
	f.waitServed("rec-new")
	kept := f.waitRetiring("rec-old")
	assert.True(t, kept.RetiringSince.Equal(old.RetiringSince), "a restart must not restart the clock")
	assert.True(t, kept.Deadline.Equal(&d), "a deadline brought forward by hand must stay")

	f.setEntries(*newLive)
	require.Eventually(t, func() bool {
		c := meta.FindStatusCondition(f.get().Status.Conditions, v2.ConditionScaleSetRetiring)
		return c != nil && c.Status == metav1.ConditionFalse
	}, 10*time.Second, 50*time.Millisecond, "the reconcile that follows the edit must see it")
	assert.Nil(t, f.entry("rec-old"), "an entry removed by hand must stay gone")
}

func TestV2_ScaleSetRecord_LapsesAndRenamesBack(t *testing.T) {
	f := newRecordFixture(t, "v2-record-lapse", "lapse-old")
	first := f.waitServed("lapse-old")
	f.rename("lapse-new")
	f.waitServed("lapse-new")
	f.waitRetiring("lapse-old")

	f.rename("lapse-old")
	back := f.waitServed("lapse-old")
	assert.Equal(t, first.ID, back.ID)
	old := f.waitRetiring("lapse-new")

	past := *old
	d := metav1.NewTime(time.Now().Add(-15*time.Minute + 3*time.Second).Truncate(time.Second))
	past.Deadline = &d
	f.setEntries(*back, past)
	require.Eventually(t, func() bool { return f.entry("lapse-new") == nil },
		20*time.Second, 100*time.Millisecond, "the AGC must wake for the lapse and drop the entry")
}

// The gateway is deleted, the set renamed, and the gateway re-created: the old name was
// free in between, so the AGC must not hold it again.
func TestV2_ScaleSetRecord_GatewayRecreatedUnderARename(t *testing.T) {
	f := newRecordFixture(t, "v2-record-regw", "regw-old")
	f.waitServed("regw-old")
	f.stop()
	require.NoError(t, k8sClient.Delete(ctx, f.gw))
	f.rename("regw-new")
	gw := newGatewayForSet("gw", f.key.Namespace, "")
	require.NoError(t, k8sClient.Create(ctx, gw))
	t.Cleanup(func() { _ = client.IgnoreNotFound(k8sClient.Delete(context.Background(), gw)) })

	f.stop = startRecordReconciler(t, f.srv)
	rec := f.waitServed("regw-new")
	assert.Equal(t, gw.UID, rec.GatewayUID)
	assert.Nil(t, f.entry("regw-old"))
}

func TestV2_ScaleSetRecord_SiblingTakesTheName(t *testing.T) {
	f := newRecordFixture(t, "v2-record-sibling", "sib-old")
	f.waitServed("sib-old")
	f.rename("sib-new")
	f.waitServed("sib-new")
	f.waitRetiring("sib-old")

	sibling := newScaleSetRunnerSet("sibling", f.key.Namespace, "gw", "sib-old", 3)
	require.NoError(t, k8sClient.Create(ctx, sibling))
	t.Cleanup(func() { _ = client.IgnoreNotFound(k8sClient.Delete(context.Background(), sibling)) })
	require.Eventually(t, func() bool { return f.entry("sib-old") == nil },
		20*time.Second, 50*time.Millisecond, "the first set must drop a name its sibling serves")
}

// A sibling whose template is missing names the retiring name without ever registering
// it. The first set has to keep its entry, because the sibling has none.
func TestV2_ScaleSetRecord_SiblingThatIsNotServedTakesNothing(t *testing.T) {
	f := newRecordFixture(t, "v2-record-unserved", "uns-old")
	f.waitServed("uns-old")
	f.rename("uns-new")
	f.waitServed("uns-new")
	kept := f.waitRetiring("uns-old")

	sibling := newScaleSetRunnerSet("sibling", f.key.Namespace, "gw", "uns-old", 3)
	sibling.Spec.TemplateRef.Name = "missing"
	require.NoError(t, k8sClient.Create(ctx, sibling))
	t.Cleanup(func() { _ = client.IgnoreNotFound(k8sClient.Delete(context.Background(), sibling)) })
	waitForSetReadyReason(t, f.key.Namespace, "sibling", metav1.ConditionFalse, v2.ReasonTemplateNotFound)
	// The first set reads the sibling when it next reconciles.
	f.setEntries(*f.entry("uns-new"), *kept)
	require.NoError(t, k8sClient.Patch(ctx, f.get(), client.RawPatch(types.MergePatchType, []byte(`{"spec":{"maxWorkers":4}}`))))

	require.Never(t, func() bool { return f.entry("uns-old") == nil },
		3*time.Second, 50*time.Millisecond, "nothing else holds the name")
}

// Another client holds the scale set's one session, so the listener cannot start. The
// scale set is registered all the same, and its entry has to say which one it is.
func TestV2_ScaleSetRecord_RefusedSessionStillRecordsTheID(t *testing.T) {
	var id int
	f := newRecordFixture(t, "v2-record-refused", "refused", func(srv *scalesettest.Server) {
		c, err := scaleSetClientsFor(srv)(nil, nil)
		require.NoError(t, err)
		ss, err := c.CreateRunnerScaleSet(ctx, scaleset.RunnerScaleSet{Name: "refused", RunnerGroupID: 1})
		require.NoError(t, err)
		_, err = c.CreateSession(ctx, ss.ID, "somebody-else")
		require.NoError(t, err)
		id = ss.ID
	})
	require.Eventually(t, func() bool {
		rec := f.entry("refused")
		return rec != nil && rec.ID == int64(id)
	}, 20*time.Second, 50*time.Millisecond)
	require.NotZero(t, id)
	assert.Zero(t, f.get().Status.ActiveSessions, "the session must still be refused")
}
