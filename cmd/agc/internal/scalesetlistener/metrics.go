package scalesetlistener

import (
	"github.com/prometheus/client_golang/prometheus"
)

// Metrics holds the Prometheus collectors the scale-set acquisition tier emits. The
// tier runs one Listener session per RunnerSet, so every series is labelled by
// (namespace, runner_set); job-completion additionally carries the server-reported
// result.
//
// The Listener's MetricsRecorder interface is label-free (one Listener owns one set):
// RecorderFor binds a per-RunnerSet adapter over these vectors and is what the
// reconciler passes into scalesetlistener.Config.Metrics.
type Metrics struct {
	// JobsAssignedTotal counts each JobAssigned the scale set's queue delivers.
	JobsAssignedTotal *prometheus.CounterVec
	// JobsProvisionedTotal counts each worker pod successfully provisioned for an
	// assigned job.
	JobsProvisionedTotal *prometheus.CounterVec
	// ProvisionErrorsTotal counts failed provision attempts (JIT-config mint or pod
	// create); the job is left un-provisioned so a later poll retries it.
	ProvisionErrorsTotal *prometheus.CounterVec
	// JobsCompletedTotal counts terminal JobCompleted messages by result — the
	// completion signal the classic many-acquirers protocol never delivered (§2b-6).
	JobsCompletedTotal *prometheus.CounterVec
	// AdvertisedCapacity is the X-ScaleSetMaxCapacity most recently advertised for the
	// set — the total jobs GitHub may keep assigned to it. It is this tier's answer to
	// "why did assignments stop": the classic tier's per-job
	// actions_gateway_jobs_admission_rejected_total is structurally unreachable here,
	// because a job the ladder declines is never assigned rather than being claimed and
	// rejected.
	AdvertisedCapacity *prometheus.GaugeVec
	// CapacityWithheld is how many slots each admission rung removed from the declared
	// ceiling on that same poll, labelled by the rung's AdmitReason*. Every evaluated
	// rung publishes a value each poll — zero when it did not bind — so a series never
	// goes stale at its last non-zero reading.
	CapacityWithheld *prometheus.GaugeVec
	// JobsDeferred is how many assigned jobs the listener is holding for a re-offer,
	// labelled by the DeferReason* it is held under — the alertable mirror of the
	// RunnerSet's JobProvisionStalled condition. Each one is a workflow run queued at
	// GitHub with nothing running it, but the reasons want different alerts: a runner
	// name that will not register needs an operator, a run the fork check cannot
	// read is the GitHub API failing, while a full worker ceiling is the set doing
	// what its spec says and clears as workers finish.
	// Every reason is published on every update, zero included, so a series never
	// freezes at its last non-zero reading.
	JobsDeferred *prometheus.GaugeVec
	// AvailableJobs is the server-authoritative totalAvailableJobs from the most recent
	// statistics reading: jobs GitHub holds queued for this scale set and has assigned to
	// nobody. It is a last-reading gauge, not refreshed on every poll, because a 202
	// carries no statistics. See docs/design/02-architecture.md § 2.2 ("The same
	// statistics carry the tier's only demand signal").
	AvailableJobs *prometheus.GaugeVec
	// JobsAbandonedTotal counts assignments the listener gave up on because the scale
	// set stopped counting them as assigned — GitHub no longer holds the job, and no
	// JobCompleted was ever delivered for it. It is the counterpart of
	// JobsDeferred: the gauge is work still waiting, this is work that will never run.
	// A non-zero rate means workflow runs are being dropped, so it is alertable on its
	// own, and it is what distinguishes a deferred set that cleared because the jobs ran
	// from one that cleared because they evaporated.
	JobsAbandonedTotal *prometheus.CounterVec
	// SessionOpen is 1 while the Listener holds an open message session and 0 once
	// opening one has failed: Start failing at any step, or the re-create after a 404
	// failing inside the poll loop. It is this tier's analogue of the classic
	// actions_gateway_active_sessions, the one signal for a listener that never reaches
	// the queue, which counts no poll error and is assigned nothing.
	SessionOpen *prometheus.GaugeVec
	// ScaleSetsRetiring is how many scale sets the RunnerSet has given up and still holds.
	ScaleSetsRetiring *prometheus.GaugeVec
	// ScaleSetsRetiredTotal counts the retirements that ended, by outcome.
	ScaleSetsRetiredTotal *prometheus.CounterVec
}

// NewMetrics creates the scale-set tier's metrics and registers them with reg, which
// must be non-nil. Production passes the controller-runtime registry
// (sigs.k8s.io/controller-runtime/pkg/metrics.Registry); a test passes a throwaway
// prometheus.NewRegistry() so each call is isolated.
//
// Registration uses MustRegister, so calling NewMetrics twice against the same
// registry panics: a second registration against the process registry would mean two
// metric sets with half the increments invisible.
func NewMetrics(reg prometheus.Registerer) *Metrics {
	m := &Metrics{
		JobsAssignedTotal: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "actions_gateway_scaleset_jobs_assigned_total",
			Help: "Total jobs the scale set's queue delivered as JobAssigned to the acquisition-tier listener (Q264 Option E).",
		}, []string{"namespace", "runner_set"}),

		JobsProvisionedTotal: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "actions_gateway_scaleset_jobs_provisioned_total",
			Help: "Total worker pods successfully provisioned by the scale-set acquisition tier, one per assigned job.",
		}, []string{"namespace", "runner_set"}),

		ProvisionErrorsTotal: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "actions_gateway_scaleset_provision_errors_total",
			Help: "Total failed provision attempts (JIT-config mint or worker pod create) by the scale-set acquisition tier; the job is retried on a later poll.",
		}, []string{"namespace", "runner_set"}),

		JobsCompletedTotal: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "actions_gateway_scaleset_jobs_completed_total",
			Help: "Total terminal JobCompleted messages the scale set's queue delivered, by result.",
		}, []string{"namespace", "runner_set", "result"}),

		AdvertisedCapacity: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "actions_gateway_scaleset_advertised_capacity",
			Help: "X-ScaleSetMaxCapacity most recently advertised for the scale set: the total jobs GitHub may keep assigned to it at once.",
		}, []string{"namespace", "runner_set"}),

		CapacityWithheld: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "actions_gateway_scaleset_capacity_withheld",
			Help: "Slots each admission rung removed from the declared worker ceiling on the most recent poll, by rung (reason).",
		}, []string{"namespace", "runner_set", "reason"}),

		JobsDeferred: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "actions_gateway_scaleset_jobs_deferred",
			Help: "Assigned jobs held for a later re-offer, by reason (name_conflict: the runner name will not register; ceiling: the set is at its worker ceiling; worker_terminating: the previous worker pod is still terminating; source_unverified: the run could not be read to check for a fork pull request); each is a queued workflow run with no worker (sets the JobProvisionStalled condition).",
		}, []string{"namespace", "runner_set", "reason"}),

		AvailableJobs: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "actions_gateway_scaleset_jobs_available",
			Help: "Jobs GitHub holds queued for the scale set and has not assigned to anyone, from the most recent statistics reading; an empty poll carries no statistics, so this holds its last reading rather than refreshing every poll, and a set advertising no capacity refreshes it every 5m.",
		}, []string{"namespace", "runner_set"}),

		JobsAbandonedTotal: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "actions_gateway_scaleset_jobs_abandoned_total",
			Help: "Total assigned jobs the listener gave up on because the scale set no longer counts them as assigned (GitHub dropped the assignment without reporting the job complete); each is a workflow run that will never run.",
		}, []string{"namespace", "runner_set"}),

		SessionOpen: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "actions_gateway_scaleset_session_open",
			Help: "1 while the scale set's listener holds an open message session, 0 once opening one has failed (listener start, or the re-create after the session expired); a set at 0 receives no jobs.",
		}, []string{"namespace", "runner_set"}),

		ScaleSetsRetiring: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "actions_gateway_scaleset_retiring",
			Help: "Scale sets the RunnerSet has given up, by a rename or its own deletion, and has not released yet.",
		}, []string{"namespace", "runner_set"}),

		ScaleSetsRetiredTotal: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "actions_gateway_scaleset_retired_total",
			Help: "Total scale-set retirements that ended, by outcome (drained, already_gone and handed_over need no action; deadline, served_elsewhere, not_held and delete_failed can leave jobs or a scale set behind at GitHub).",
		}, []string{"namespace", "runner_set", "outcome"}),
	}
	reg.MustRegister(
		m.JobsAssignedTotal,
		m.JobsProvisionedTotal,
		m.ProvisionErrorsTotal,
		m.JobsCompletedTotal,
		m.AdvertisedCapacity,
		m.CapacityWithheld,
		m.JobsDeferred,
		m.AvailableJobs,
		m.JobsAbandonedTotal,
		m.SessionOpen,
		m.ScaleSetsRetiring,
		m.ScaleSetsRetiredTotal,
	)
	return m
}

// SetAdvertisedCapacity publishes the capacity advertised for one RunnerSet on its most
// recent poll. Nil-receiver-safe, so a caller that never wired NewMetrics needs no
// guard — matching RecorderFor's nil handling.
//
// It is set by the reconciler that computes the number rather than by the Listener that
// sends it, because the accompanying CapacityWithheld breakdown only exists where the
// admission ladder is walked (provisioner.AdvertiseCapacity).
func (m *Metrics) SetAdvertisedCapacity(namespace, runnerSet string, capacity int32) {
	if m == nil {
		return
	}
	m.AdvertisedCapacity.WithLabelValues(namespace, runnerSet).Set(float64(capacity))
}

// SetCapacityWithheld publishes how many slots one admission rung withheld from a
// RunnerSet's declared ceiling on its most recent poll. Nil-receiver-safe.
func (m *Metrics) SetCapacityWithheld(namespace, runnerSet, reason string, slots int32) {
	if m == nil {
		return
	}
	m.CapacityWithheld.WithLabelValues(namespace, runnerSet, reason).Set(float64(slots))
}

// DeleteRunnerSet drops every series carrying a deleted RunnerSet's labels, so a set
// that is gone stops reporting a stale advertised capacity forever. Counters are left
// alone: their series are cumulative totals a scrape may still be catching up on, while
// a gauge that stops being written is indistinguishable from one frozen at its last
// value. Nil-receiver-safe.
func (m *Metrics) DeleteRunnerSet(namespace, runnerSet string) {
	if m == nil {
		return
	}
	labels := prometheus.Labels{"namespace": namespace, "runner_set": runnerSet}
	m.AdvertisedCapacity.Delete(labels)
	m.CapacityWithheld.DeletePartialMatch(labels)
	m.JobsDeferred.DeletePartialMatch(labels)
	m.AvailableJobs.Delete(labels)
	m.SessionOpen.Delete(labels)
	m.ScaleSetsRetiring.Delete(labels)
}

// SetScaleSetsRetiring publishes how many given-up scale sets a RunnerSet still holds.
// Nil-receiver-safe.
func (m *Metrics) SetScaleSetsRetiring(namespace, runnerSet string, n int) {
	if m == nil {
		return
	}
	m.ScaleSetsRetiring.WithLabelValues(namespace, runnerSet).Set(float64(n))
}

// IncScaleSetsRetired counts one ended retirement. Nil-receiver-safe.
func (m *Metrics) IncScaleSetsRetired(namespace, runnerSet, outcome string) {
	if m == nil {
		return
	}
	m.ScaleSetsRetiredTotal.WithLabelValues(namespace, runnerSet, outcome).Inc()
}

// DrainRecorderFor is RecorderFor for a draining Listener. It counts jobs and leaves the
// gauges alone, which describe the RunnerSet's live scale set.
func (m *Metrics) DrainRecorderFor(namespace, runnerSet string) MetricsRecorder {
	if m == nil {
		return nil
	}
	return drainRecorder{m.RecorderFor(namespace, runnerSet)}
}

type drainRecorder struct{ MetricsRecorder }

func (drainRecorder) SetDeferredJobs(map[string]int) {}
func (drainRecorder) SetAvailableJobs(int)           {}
func (drainRecorder) SetSessionOpen(bool)            {}

// RecorderFor returns a MetricsRecorder that records into m's vectors under the given
// RunnerSet's (namespace, runner_set) labels. A nil *Metrics returns a nil recorder,
// which scalesetlistener.Config accepts (metrics disabled) — so an operator who never
// wires NewMetrics keeps default-Classic behavior with no observability side effects.
func (m *Metrics) RecorderFor(namespace, runnerSet string) MetricsRecorder {
	if m == nil {
		return nil
	}
	return &recorder{m: m, namespace: namespace, runnerSet: runnerSet}
}

// recorder binds a Metrics to one RunnerSet's labels, implementing MetricsRecorder.
type recorder struct {
	m         *Metrics
	namespace string
	runnerSet string
}

func (r *recorder) IncJobAssigned() {
	r.m.JobsAssignedTotal.WithLabelValues(r.namespace, r.runnerSet).Inc()
}

func (r *recorder) IncJobProvisioned() {
	r.m.JobsProvisionedTotal.WithLabelValues(r.namespace, r.runnerSet).Inc()
}

func (r *recorder) IncProvisionError() {
	r.m.ProvisionErrorsTotal.WithLabelValues(r.namespace, r.runnerSet).Inc()
}

func (r *recorder) IncJobCompleted(result string) {
	r.m.JobsCompletedTotal.WithLabelValues(r.namespace, r.runnerSet, result).Inc()
}

func (r *recorder) SetDeferredJobs(byReason map[string]int) {
	for reason, n := range byReason {
		r.m.JobsDeferred.WithLabelValues(r.namespace, r.runnerSet, reason).Set(float64(n))
	}
}

func (r *recorder) SetAvailableJobs(n int) {
	r.m.AvailableJobs.WithLabelValues(r.namespace, r.runnerSet).Set(float64(n))
}

func (r *recorder) IncJobsAbandoned(n int) {
	r.m.JobsAbandonedTotal.WithLabelValues(r.namespace, r.runnerSet).Add(float64(n))
}

func (r *recorder) SetSessionOpen(open bool) {
	v := 0.0
	if open {
		v = 1
	}
	r.m.SessionOpen.WithLabelValues(r.namespace, r.runnerSet).Set(v)
}
