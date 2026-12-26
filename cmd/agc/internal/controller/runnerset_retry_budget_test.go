package controller

import (
	"context"
	"log/slog"
	"testing"
	"time"

	"github.com/actions-gateway/github-actions-gateway/agc/internal/provisioner"
	"github.com/actions-gateway/github-actions-gateway/api/v2"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/events"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

// TestRunnerSetReaper_RetriesOffHoldsWhileTheTemplateIsMissing: maxEvictionRetries 0
// spares an abandoned run whether or not the set's template resolves.
func TestRunnerSetReaper_RetriesOffHoldsWhileTheTemplateIsMissing(t *testing.T) {
	const ns = "team-a"
	for _, tc := range []struct {
		name         string
		retries      *int32
		template     bool
		wantCancels  []string
		wantWithheld float64
	}{
		{"0, template missing", ptr.To[int32](0), false, nil, 1},
		{"0, template present", ptr.To[int32](0), true, nil, 1},
		{"1, template missing", ptr.To[int32](1), false, []string{"4242"}, 0},
		{"unset, template missing", nil, false, []string{"4242"}, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			now := time.Now()
			rs := rsObj("set", ns, func(rs *v2.RunnerSet) { rs.Spec.MaxEvictionRetries = tc.retries })
			objs := []client.Object{rs, gwObj("gw", ns, ""),
				scaleSetPendingPod(ns, "set", "worker-stuck", "4242", 20*time.Minute, now)}
			if tc.template {
				objs = append(objs, tmplObj("tmpl", ns))
			}
			spy := &forceCancelSpy{}
			srv := spy.server(t)
			c := fake.NewClientBuilder().WithScheme(runnerSetTestScheme(t)).WithObjects(objs...).Build()
			m := reapTestMetrics()
			m.EvictionRerunWithheld = prometheus.NewCounterVec(prometheus.CounterOpts{Name: "t_withheld"},
				[]string{"namespace", "runner_group", "cause", "reason"})
			m.AbandonedRunForceCancels = prometheus.NewCounterVec(prometheus.CounterOpts{Name: "t_force_cancels"},
				[]string{"namespace", "runner_group", "outcome"})
			p := provisioner.NewProvisioner(c, m, nil)
			p.TokenFunc = func(context.Context) (string, error) { return "tok", nil }
			p.GitHubAPIURL, p.HTTPClient = srv.URL, srv.Client()
			r := &RunnerSetReconciler{
				Client: c, Log: slog.Default(), Now: func() time.Time { return now },
				Metrics: m, Recorder: events.NewFakeRecorder(8), Provisioner: p,
			}
			_, err := r.provisionerTarget(rs).Resolve(context.Background())
			require.Equal(t, tc.template, err == nil, "the case's premise: %v", err)

			_, _, err = r.reapWorkerPods(context.Background(), slog.Default(), rs, &observedRunner{})
			require.NoError(t, err)

			withheld := func() float64 {
				return testutil.ToFloat64(m.EvictionRerunWithheld.WithLabelValues(ns, "set", "abandoned", "retries_disabled"))
			}
			require.Eventually(t, func() bool { return withheld() > 0 || len(spy.seen()) > 0 },
				30*time.Second, 10*time.Millisecond, "the reap must decide on the run either way")
			assert.Equal(t, tc.wantCancels, spy.seen(), "force-cancelled runs")
			assert.Equal(t, tc.wantWithheld, withheld(), "withheld as retries_disabled")
		})
	}
}

// TestRunnerSetTarget_EvictionRetries: the budget and delay come off the RunnerSet with
// no gateway or template to resolve, and ok is false only without the set.
func TestRunnerSetTarget_EvictionRetries(t *testing.T) {
	const ns = "team-a"
	overridden := rsObj("overridden", ns, func(rs *v2.RunnerSet) {
		rs.Spec.MaxEvictionRetries = ptr.To[int32](0)
		rs.Spec.EvictionRetryDelay = &metav1.Duration{Duration: time.Minute}
	})
	c := fake.NewClientBuilder().WithScheme(runnerSetTestScheme(t)).
		WithObjects(overridden, rsObj("unset", ns, nil)).Build()
	prov := provisioner.NewProvisioner(c, nil, nil)
	for _, tc := range []struct {
		set         string
		wantRetries int
		wantDelay   time.Duration
		wantOK      bool
	}{
		{"overridden", 0, time.Minute, true},
		{"unset", prov.MaxEvictionRetries, prov.EvictionRetryDelay, true},
		{"gone", 0, 0, false},
	} {
		t.Run(tc.set, func(t *testing.T) {
			target := &runnerSetTarget{client: c, prov: prov, key: client.ObjectKey{Namespace: ns, Name: tc.set}}
			retries, delay, ok := target.EvictionRetries(context.Background())
			assert.Equal(t, tc.wantRetries, retries)
			assert.Equal(t, tc.wantDelay, delay)
			assert.Equal(t, tc.wantOK, ok)
		})
	}
}
