package controller

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/actions-gateway/github-actions-gateway/agc/internal/provisioner"
	"github.com/actions-gateway/github-actions-gateway/agc/internal/scalesetlistener"
	"github.com/actions-gateway/github-actions-gateway/api/v2"
	"github.com/actions-gateway/github-actions-gateway/scaleset"
	"github.com/actions-gateway/github-actions-gateway/scaleset/scalesettest"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

// retireRig reconciles the RunnerSet ns/set against a fake GitHub on a clock it can move.
type retireRig struct {
	t      *testing.T
	c      client.Client
	r      *RunnerSetReconciler
	srv    *scalesettest.Server
	offset atomic.Int64
	// refuse is the scale set on which GitHub answers 409 to a new session.
	refuse atomic.Int64
	// onDelete runs before a scale-set delete reaches GitHub.
	onDelete atomic.Pointer[func()]
}

func newRetireRig(t *testing.T, objs ...client.Object) *retireRig {
	t.Helper()
	g := &retireRig{t: t, srv: scalesettest.New()}
	g.srv.SetPollTimeout(10 * time.Millisecond)
	t.Cleanup(g.srv.Close)
	g.c = recordClient(t, interceptor.Funcs{}, objs...)
	g.r = &RunnerSetReconciler{
		Client: g.c, APIReader: g.c,
		Provisioner:             provisioner.NewProvisioner(g.c, nil, slog.Default()),
		ScaleSetMetrics:         scalesetlistener.NewMetrics(prometheus.NewRegistry()),
		ScaleSetDrainReadingGap: 30 * time.Millisecond,
		Now:                     func() time.Time { return recordNow.Add(time.Duration(g.offset.Load())) },
		ScaleSetClientFactory: func(*v2.RunnerSet, *v2.ActionsGateway) (*scaleset.Client, error) {
			hc := g.srv.HTTPClient()
			return scaleset.New(scaleset.Config{
				TokenProvider: reapTokenProvider("install-token"), ConfigURL: recordURL, APIBase: g.srv.URL,
				HTTPClient: &http.Client{Transport: refuseSessions{g, hc.Transport}}, PollClient: hc,
			})
		},
	}
	t.Cleanup(func() { <-g.r.stopListeners() })
	return g
}

type refuseSessions struct {
	g    *retireRig
	next http.RoundTripper
}

func (s refuseSessions) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Method == http.MethodPost && strings.HasSuffix(req.URL.Path, fmt.Sprintf("/%d/sessions", s.g.refuse.Load())) {
		return &http.Response{StatusCode: http.StatusConflict, Body: http.NoBody, Header: http.Header{}, Request: req}, nil
	}
	if hook := s.g.onDelete.Load(); hook != nil && req.Method == http.MethodDelete && !strings.Contains(req.URL.Path, "/sessions") {
		(*hook)()
	}
	return s.next.RoundTrip(req)
}

func (g *retireRig) reconcile(name string) {
	g.t.Helper()
	_, err := g.r.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "ns", Name: name}})
	require.NoError(g.t, err)
}

// until reconciles the set until cond holds.
func (g *retireRig) until(why string, cond func() bool) {
	g.t.Helper()
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		g.reconcile("set")
		if cond() {
			return
		}
	}
	require.Fail(g.t, "never happened: "+why)
}

func (g *retireRig) names() []string {
	var out []string
	for _, rec := range storedSet(g.t, g.c).Status.ScaleSets {
		out = append(out, rec.Name)
	}
	return out
}

func (g *retireRig) setGone() bool {
	err := g.c.Get(context.Background(), types.NamespacedName{Namespace: "ns", Name: "set"}, &v2.RunnerSet{})
	return apierrors.IsNotFound(err)
}

func (g *retireRig) registered(name string) bool {
	_, ok := g.srv.ScaleSetIDByName(name)
	return ok
}

func (g *retireRig) retired(outcome string) float64 {
	return testutil.ToFloat64(g.r.ScaleSetMetrics.ScaleSetsRetiredTotal.WithLabelValues("ns", "set", outcome))
}

func (g *retireRig) edit(mut func(*v2.RunnerSet)) {
	g.t.Helper()
	rs := storedSet(g.t, g.c)
	mut(rs)
	require.NoError(g.t, g.c.Update(context.Background(), rs))
}

func (g *retireRig) rename(label string) {
	g.t.Helper()
	g.edit(func(rs *v2.RunnerSet) { rs.Spec.RunnerLabels = []string{label} })
}

// serve brings a set labelled "ci" up and returns its scale set's id.
func (g *retireRig) serve() int {
	g.t.Helper()
	var id int
	g.until("the set is served", func() bool {
		var ok bool
		id, ok = g.srv.ScaleSetIDByName("ci")
		recs := storedSet(g.t, g.c).Status.ScaleSets
		return ok && len(recs) == 1 && recs[0].ID == int64(id)
	})
	return id
}

// holdJob gives the scale set a job that stays assigned.
func (g *retireRig) holdJob(id int) string {
	g.t.Helper()
	_, job := g.srv.EnqueueJob(id)
	require.Eventually(g.t, func() bool { return g.srv.AssignedJobCount(id) == 1 }, 5*time.Second, time.Millisecond)
	return job
}

func finalized(rs *v2.RunnerSet) *v2.RunnerSet {
	rs.Finalizers = []string{runnerSetFinalizer}
	return rs
}

func TestRetire_RenameDrainsAndDeletesTheOldScaleSet(t *testing.T) {
	g := newRetireRig(t, recordGateway(), tmplObj("tmpl", "ns"), recordSet("ci"))
	id := g.serve()
	job := g.holdJob(id)
	g.rename("ci-large")
	g.until("both names are held", func() bool { return len(g.names()) == 2 && g.registered("ci-large") })
	for range 20 {
		g.reconcile("set")
		time.Sleep(5 * time.Millisecond)
	}
	require.True(t, g.registered("ci"), "a job is still assigned to it")
	cond := meta.FindStatusCondition(storedSet(t, g.c).Status.Conditions, v2.ConditionScaleSetRetiring)
	require.NotNil(t, cond)
	assert.Equal(t, v2.ReasonScaleSetDraining, cond.Reason)
	assert.Contains(t, cond.Message, "1 job(s) assigned")

	require.True(t, g.srv.CompleteAssignedJob(id, job, "succeeded"))
	g.until("the old name is released", func() bool { return len(g.names()) == 1 })
	assert.Equal(t, []string{"ci-large"}, g.names())
	assert.False(t, g.registered("ci"))
	assert.True(t, g.registered("ci-large"))
	assert.Equal(t, 1.0, g.retired(retiredDrained))
}

func TestRetire_DeletedSetGoesOnceItsQueueIsEmpty(t *testing.T) {
	g := newRetireRig(t, recordGateway(), tmplObj("tmpl", "ns"), finalized(recordSet("ci")))
	id := g.serve()
	job := g.holdJob(id)
	require.NoError(t, g.c.Delete(context.Background(), storedSet(t, g.c)))
	for range 20 {
		g.reconcile("set")
		time.Sleep(5 * time.Millisecond)
	}
	require.False(t, g.setGone(), "a job is still assigned to its scale set")
	require.NotNil(t, storedSet(t, g.c).Status.ScaleSets[0].RetiringSince)

	require.True(t, g.srv.CompleteAssignedJob(id, job, "succeeded"))
	g.until("the finalizer is removed", g.setGone)
	assert.False(t, g.registered("ci"))
	assert.Equal(t, 1.0, g.retired(retiredDrained))
}

// The template is what most often goes first when a namespace's objects are deleted
// together. The set must not wait for one.
func TestRetire_DeletedSetNeedsNoTemplate(t *testing.T) {
	tmpl := tmplObj("tmpl", "ns")
	g := newRetireRig(t, recordGateway(), tmpl, finalized(recordSet("ci")))
	g.serve()
	require.NoError(t, g.c.Delete(context.Background(), tmpl))
	require.NoError(t, g.c.Delete(context.Background(), storedSet(t, g.c)))
	g.until("the finalizer is removed", g.setGone)
	assert.False(t, g.registered("ci"))
}

func TestRetire_DeadlineDeletesUnderAJob(t *testing.T) {
	g := newRetireRig(t, recordGateway(), tmplObj("tmpl", "ns"), recordSet("ci"))
	g.holdJob(g.serve())
	g.rename("ci-large")
	g.until("both names are held", func() bool { return len(g.names()) == 2 })
	g.offset.Store(int64(defaultScaleSetDrainTimeout))
	g.until("the old name is released", func() bool { return len(g.names()) == 1 })
	assert.False(t, g.registered("ci"))
	assert.Equal(t, 1.0, g.retired(retiredDeadline))
}

func TestRetire_ZeroTimeoutDeletesAtOnce(t *testing.T) {
	g := newRetireRig(t, recordGateway(), tmplObj("tmpl", "ns"), recordSet("ci"))
	g.holdJob(g.serve())
	g.edit(func(rs *v2.RunnerSet) {
		rs.Spec.RunnerLabels = []string{"ci-large"}
		rs.Spec.ScaleSetDrainTimeout = &metav1.Duration{}
	})
	g.until("the old name is released", func() bool { return len(g.names()) == 1 })
	assert.False(t, g.registered("ci"))
	assert.Equal(t, 1.0, g.retired(retiredDeadline))
}

// A 409 means another client serves the scale set, so it is never deleted.
func TestRetire_RefusedSessionNeverDeletes(t *testing.T) {
	g := newRetireRig(t, recordGateway(), tmplObj("tmpl", "ns"), recordSet("ci-large", retiringRecord("ci", 0, time.Hour)))
	id := g.srv.AddScaleSet("ci", 1)
	g.refuse.Store(int64(id))
	rs := storedSet(t, g.c)
	rs.Status.ScaleSets[0].ID = int64(id)
	require.NoError(t, g.c.Status().Update(context.Background(), rs))

	g.until("the refusal is reported", func() bool {
		cond := meta.FindStatusCondition(storedSet(t, g.c).Status.Conditions, v2.ConditionScaleSetRetiring)
		return cond != nil && cond.Reason == v2.ReasonScaleSetSessionHeld
	})

	g.offset.Store(int64(time.Hour + scaleSetDrainSessionGrace))
	g.until("the name is released", func() bool { return !contains(g.names(), "ci") })
	assert.True(t, g.registered("ci"))
	assert.Equal(t, 1.0, g.retired(retiredServedElsewhere))
}

func contains(names []string, name string) bool {
	for _, n := range names {
		if n == name {
			return true
		}
	}
	return false
}

func TestRetire_NothingToDeleteReleasesTheName(t *testing.T) {
	for name, tc := range map[string]struct {
		rec     v2.ScaleSetRecord
		mutate  func(*retireRig) int64
		outcome string
		kept    bool
	}{
		"deleted by hand":     {rec: retiringRecord("ci", 999, time.Hour), outcome: retiredAlreadyGone},
		"its id was not kept": {rec: retiringRecord("ci", 0, time.Hour), outcome: retiredDeleteFailed},
		"the id has another name": {
			rec: retiringRecord("ci", 1, time.Hour), outcome: retiredDeleteFailed, kept: true,
			mutate: func(g *retireRig) int64 { return int64(g.srv.AddScaleSet("theirs", 1)) },
		},
	} {
		t.Run(name, func(t *testing.T) {
			g := newRetireRig(t, recordGateway(), tmplObj("tmpl", "ns"), recordSet("ci-large", tc.rec))
			if tc.mutate != nil {
				rs := storedSet(t, g.c)
				rs.Status.ScaleSets[0].ID = tc.mutate(g)
				require.NoError(t, g.c.Status().Update(context.Background(), rs))
			}
			g.until("the name is released", func() bool { return !contains(g.names(), "ci") })
			assert.Equal(t, 1.0, g.retired(tc.outcome))
			assert.Equal(t, tc.kept, g.registered("theirs"))
		})
	}
}

// The gateway's credentials cannot reach a scale set of another organization, so the name
// is held for its whole reservation and nothing is deleted.
func TestRetire_AnotherOrganizationIsHeldUntilTheDeadline(t *testing.T) {
	rec := retiringRecord("ci", 7, time.Hour)
	rec.GitHubURL = "https://github.com/y"
	g := newRetireRig(t, recordGateway(), tmplObj("tmpl", "ns"), recordSet("ci-large", rec))
	g.reconcile("set")
	assert.Contains(t, g.names(), "ci")
	g.offset.Store(int64(time.Hour))
	g.until("the name is released", func() bool { return !contains(g.names(), "ci") })
	assert.Equal(t, 1.0, g.retired(retiredDeleteFailed))
}

// A gateway that shares its names with another one may be draining that one's scale set.
func TestRetire_NameCollisionKeepsTheScaleSet(t *testing.T) {
	gw := recordGateway()
	gw.Status.Conditions = []metav1.Condition{{Type: v2.ConditionScaleSetNameCollision, Status: metav1.ConditionTrue}}
	g := newRetireRig(t, gw, tmplObj("tmpl", "ns"), recordSet("ci"))
	g.serve()
	g.rename("ci-large")
	g.until("the name is released", func() bool { n := g.names(); return len(n) == 1 && n[0] == "ci-large" })
	assert.True(t, g.registered("ci"))
	assert.Equal(t, 1.0, g.retired(retiredServedElsewhere))
}

func TestRetire_RenameBackKeepsTheScaleSet(t *testing.T) {
	g := newRetireRig(t, recordGateway(), tmplObj("tmpl", "ns"), recordSet("ci"))
	id := g.serve()
	job := g.holdJob(id)
	g.rename("ci-large")
	g.until("the old name drains", func() bool {
		return g.r.drainAssigned(types.NamespacedName{Namespace: "ns", Name: "set"}, drainKey{}) == 1
	})
	g.rename("ci")
	g.until("ci-large is released", func() bool { n := g.names(); return len(n) == 1 && n[0] == "ci" })
	got, ok := g.srv.ScaleSetIDByName("ci")
	require.True(t, ok)
	assert.Equal(t, id, got)
	assert.True(t, g.srv.HasActiveSession(id))
	assert.False(t, g.registered("ci-large"))

	inFlight, err := g.r.scaleSetGuardStore(storedSet(t, g.c)).Load(context.Background())
	require.NoError(t, err)
	require.Len(t, inFlight.InFlight, 1, "the job's saved state must follow the scale set there and back")
	assert.Equal(t, job, inFlight.InFlight[0].JobID)
}

// The rename back finds the delete already on its way. The set must end up served.
func TestRetire_RenameBackDuringTheDelete(t *testing.T) {
	g := newRetireRig(t, recordGateway(), tmplObj("tmpl", "ns"), recordSet("ci"))
	g.serve()
	deleting, proceed := make(chan struct{}), make(chan struct{})
	var once sync.Once
	hook := func() { once.Do(func() { close(deleting); <-proceed }) }
	g.onDelete.Store(&hook)
	g.rename("ci-large")
	g.until("the delete is on its way", func() bool {
		select {
		case <-deleting:
			return true
		default:
			return false
		}
	})
	g.rename("ci")
	time.AfterFunc(20*time.Millisecond, func() { close(proceed) })
	g.until("the set is served under the old name", func() bool {
		now, ok := g.srv.ScaleSetIDByName("ci")
		recs := storedSet(t, g.c).Status.ScaleSets
		return ok && g.srv.HasActiveSession(now) && len(recs) == 1 && recs[0].Name == "ci" && recs[0].ID == int64(now)
	})
}

// An AGC that replaces another mid-drain picks the drain up where the record says it is.
func TestRetire_RestartKeepsTheDeadline(t *testing.T) {
	g := newRetireRig(t, recordGateway(), tmplObj("tmpl", "ns"), recordSet("ci"))
	id := g.serve()
	job := g.holdJob(id)
	g.rename("ci-large")
	g.until("both names are held", func() bool { return len(g.names()) == 2 })
	before := storedSet(t, g.c).Status.ScaleSets[0]
	<-g.r.stopListeners()

	old := g.r
	g.r = &RunnerSetReconciler{Client: g.c, APIReader: g.c, Provisioner: provisioner.NewProvisioner(g.c, nil, slog.Default()),
		ScaleSetMetrics: old.ScaleSetMetrics, ScaleSetDrainReadingGap: old.ScaleSetDrainReadingGap,
		Now: old.Now, ScaleSetClientFactory: old.ScaleSetClientFactory}
	g.offset.Store(int64(time.Hour))
	g.until("the drain is running again", func() bool { return g.srv.HasActiveSession(id) })
	assert.Equal(t, before, storedSet(t, g.c).Status.ScaleSets[0])
	require.True(t, g.srv.CompleteAssignedJob(id, job, "succeeded"))
	g.until("the old name is released", func() bool { return len(g.names()) == 1 })
	assert.False(t, g.registered("ci"))
}

// A job queued on a set that is being deleted still runs, after a foreground delete too.
func TestRetire_DeletedSetStillStartsWorkers(t *testing.T) {
	rs := finalized(recordSet("ci"))
	rs.Finalizers = append(rs.Finalizers, metav1.FinalizerDeleteDependents)
	g := newRetireRig(t, recordGateway(), tmplObj("tmpl", "ns"), rs)
	id := g.serve()
	require.NoError(t, g.c.Delete(context.Background(), storedSet(t, g.c)))
	g.srv.EnqueueJob(id)
	g.until("a worker is created", func() bool {
		var pods corev1.PodList
		require.NoError(t, g.c.List(context.Background(), &pods, client.InNamespace("ns")))
		return len(pods.Items) == 1
	})
	assert.True(t, g.registered("ci"))
}

// Clearing a deleting set's record by hand gives the scale set up, so nothing is deleted.
func TestRetire_RecordClearedByHandReleasesADeletedSet(t *testing.T) {
	g := newRetireRig(t, recordGateway(), tmplObj("tmpl", "ns"), finalized(recordSet("ci")))
	g.holdJob(g.serve())
	require.NoError(t, g.c.Delete(context.Background(), storedSet(t, g.c)))
	g.until("the drain is running", func() bool {
		return g.r.drainAssigned(types.NamespacedName{Namespace: "ns", Name: "set"}, drainKey{}) == 1
	})
	rs := storedSet(t, g.c)
	rs.Status.ScaleSets = nil
	require.NoError(t, g.c.Status().Update(context.Background(), rs))
	g.until("the finalizer is removed", g.setGone)
	assert.True(t, g.registered("ci"))
}

func TestRetire_SiblingTakesTheNameOver(t *testing.T) {
	sibling := recordSet("ci")
	sibling.Name, sibling.UID = "sibling", "sibling-uid"
	g := newRetireRig(t, recordGateway(), tmplObj("tmpl", "ns"), recordSet("ci"), sibling)
	sibling = &v2.RunnerSet{}
	id := g.serve()
	g.holdJob(id)
	g.rename("ci-large")
	g.until("the old name drains", func() bool { return g.srv.HasActiveSession(id) && len(g.names()) == 2 })
	g.reconcile("sibling") // adds the finalizer
	g.reconcile("sibling")
	require.NoError(t, g.c.Get(context.Background(), types.NamespacedName{Namespace: "ns", Name: "sibling"}, sibling))
	require.Len(t, sibling.Status.ScaleSets, 1)
	assert.Equal(t, int64(id), sibling.Status.ScaleSets[0].ID)
	g.until("the first set lets go", func() bool { return len(g.names()) == 1 })
	assert.True(t, g.registered("ci"))
	assert.True(t, g.srv.HasActiveSession(id))
	assert.Equal(t, 1.0, g.retired(retiredHandedOver))
}

func recordedTerminatingGateway() *v2.ActionsGateway {
	gw := recordGateway()
	now := metav1.NewTime(recordNow)
	gw.Finalizers, gw.DeletionTimestamp = []string{"x/y"}, &now
	return gw
}

func TestRetire_GatewayTeardownDeletesWithoutWaiting(t *testing.T) {
	g := newRetireRig(t, recordedTerminatingGateway(), tmplObj("tmpl", "ns"), finalized(recordSet("ci", liveRecord("ci", 1))))
	id := g.srv.AddScaleSet("ci", 1)
	g.srv.EnqueueJob(id)
	rs := storedSet(t, g.c)
	rs.Status.ScaleSets[0].ID = int64(id)
	require.NoError(t, g.c.Status().Update(context.Background(), rs))
	require.NoError(t, g.c.Delete(context.Background(), storedSet(t, g.c)))
	g.until("the finalizer is removed", g.setGone)
	assert.False(t, g.registered("ci"))
	assert.Equal(t, 1.0, g.retired(retiredDeadline))
}

func TestRetire_GatewayTeardownStopsTryingAfterOneFailure(t *testing.T) {
	g := newRetireRig(t, recordedTerminatingGateway(), tmplObj("tmpl", "ns"),
		finalized(recordSet("ci-large", retiringRecord("a", 1, time.Hour), retiringRecord("b", 2, time.Hour))))
	rs := storedSet(t, g.c)
	for i := range rs.Status.ScaleSets {
		rs.Status.ScaleSets[i].ID = int64(g.srv.AddScaleSet(rs.Status.ScaleSets[i].Name, 1))
	}
	g.refuse.Store(rs.Status.ScaleSets[0].ID)
	require.NoError(t, g.c.Status().Update(context.Background(), rs))
	require.NoError(t, g.c.Delete(context.Background(), storedSet(t, g.c)))
	g.until("the finalizer is removed", g.setGone)
	assert.True(t, g.registered("a"))
	assert.True(t, g.registered("b"))
	assert.Equal(t, 1.0, g.retired(retiredDeleteFailed))
}

func TestMoveDrainDeadline(t *testing.T) {
	const h = time.Hour
	for name, tc := range map[string]struct {
		since, recorded, deadline, timeout, want time.Duration
	}{
		"unchanged timeout keeps a deadline moved by hand": {-2 * h, 24 * h, h, 24 * h, h},
		"longer moves it later":                            {-2 * h, 24 * h, 22 * h, 48 * h, 46 * h},
		"longer never moves it earlier":                    {-2 * h, 24 * h, 60 * h, 48 * h, 60 * h},
		"shorter moves it earlier":                         {-2 * h, 24 * h, 22 * h, 4 * h, 2 * h},
		"shorter than the time already spent is now":       {-2 * h, 24 * h, 22 * h, h, 0},
		"shorter never moves it later":                     {-2 * h, 24 * h, h, 12 * h, h},
		"shorter leaves a deadline already past":           {-25 * h, 24 * h, -time.Minute, h, -time.Minute},
		"longer revives one just past":                     {-25 * h, 24 * h, -time.Minute, 48 * h, 23 * h},
		"longer leaves one the AGC gave up on":             {-25 * h, 24 * h, -scaleSetDrainGiveUp, 48 * h, -scaleSetDrainGiveUp},
	} {
		t.Run(name, func(t *testing.T) {
			at := func(d time.Duration) *metav1.Time { v := metav1.NewTime(recordNow.Add(d)); return &v }
			rec := v2.ScaleSetRecord{RetiringSince: at(tc.since), Deadline: at(tc.deadline), DrainTimeout: &metav1.Duration{Duration: tc.recorded}}
			moveDrainDeadline(&rec, recordInputs{now: recordNow, timeout: tc.timeout})
			assert.Equal(t, tc.want, rec.Deadline.Sub(recordNow))
		})
	}
}

func TestHoldsScaleSetOf(t *testing.T) {
	const runner = "ci-0f8fad5b-d9cb-469f-a165-70867728950e"
	now := metav1.NewTime(recordNow)
	for name, tc := range map[string]struct {
		rs     *v2.RunnerSet
		mutate func(*v2.RunnerSet)
		runner string
		want   bool
	}{
		"live":                  {rs: recordSet("ci", liveRecord("ci", 1)), want: true},
		"retiring":              {rs: recordSet("ci-large", retiringRecord("ci", 1, time.Hour), liveRecord("ci-large", 2)), want: true},
		"released":              {rs: recordSet("ci-large", liveRecord("ci-large", 2))},
		"nothing recorded":      {rs: recordSet("ci"), want: true},
		"unknown runner":        {rs: recordSet("ci-large", liveRecord("ci-large", 2)), runner: "elsewhere", want: true},
		"deleted, nothing held": {rs: finalized(recordSet("ci")), mutate: func(rs *v2.RunnerSet) { rs.DeletionTimestamp = &now }},
		"re-created":            {rs: recordSet("ci", liveRecord("ci", 1)), mutate: func(rs *v2.RunnerSet) { rs.UID = "new" }},
	} {
		t.Run(name, func(t *testing.T) {
			if tc.mutate != nil {
				tc.mutate(tc.rs)
			}
			c := recordClient(t, interceptor.Funcs{}, tc.rs)
			target := &runnerSetTarget{client: c, reader: c, key: types.NamespacedName{Namespace: "ns", Name: "set"}, uid: "rs-uid"}
			if tc.runner == "" {
				tc.runner = runner
			}
			held, err := target.HoldsScaleSetOf(context.Background(), tc.runner)
			require.NoError(t, err)
			assert.Equal(t, tc.want, held)
		})
	}
}

func TestWithholdForDrains(t *testing.T) {
	for _, tc := range []struct{ total, draining, left, withheld int32 }{{5, 2, 3, 2}, {1, 4, 0, 1}, {5, 0, 5, 0}} {
		w := map[string]int32{}
		assert.Equal(t, tc.left, withholdForDrains(tc.total, w, tc.draining))
		assert.Equal(t, tc.withheld, w[withheldForRetiring], "the entries must still sum to the ceiling")
	}
}
