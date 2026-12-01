package controller

import (
	"context"
	"time"

	"github.com/actions-gateway/github-actions-gateway/api/v2"
	"github.com/prometheus/client_golang/prometheus"
	"k8s.io/apimachinery/pkg/api/meta"
	"sigs.k8s.io/controller-runtime/pkg/client"
	crmetrics "sigs.k8s.io/controller-runtime/pkg/metrics"
)

// runnerSetCapacityCollector exports the v2 RunnerSet worker-capacity conditions as
// gauges (1 when True, 0 otherwise), each family carrying a runner_set label. It
// reads the cached reader at scrape time, so a deleted RunnerSet's series disappears
// with no reconcile-path cost and no stale-series cleanup.
//
// The WorkerCapacityDeclined family differs in two ways. It carries a reason label,
// so the latched AwaitingProbe state (intake throttled to one probe job per deadline
// window, outliving the stuck pod WorkersUnschedulable reports) can be told from a
// live decline; the reason set is closed, and a reason change replaces the series.
// And it is emitted only when the condition is present: the reconciler removes the
// condition on an ungated set, where a 0 would read as "evaluated, capacity
// available".
type runnerSetCapacityCollector struct {
	reader        client.Reader
	pressure      *prometheus.Desc
	exceeded      *prometheus.Desc
	unschedulable *prometheus.Desc
	notStarting   *prometheus.Desc
	declined      *prometheus.Desc
}

// NewRunnerSetCapacityCollector returns the collector that exports every RunnerSet's
// worker-capacity conditions as gauges, listing through reader at scrape time.
func NewRunnerSetCapacityCollector(reader client.Reader) prometheus.Collector {
	return &runnerSetCapacityCollector{
		reader: reader,
		pressure: prometheus.NewDesc(
			"actions_gateway_runnerset_worker_quota_pressure",
			"1 when the RunnerSet WorkerQuotaPressure condition is True (workers cannot scale to the configured ceiling within the namespace ResourceQuota headroom), else 0.",
			[]string{"namespace", "runner_set"}, nil,
		),
		exceeded: prometheus.NewDesc(
			"actions_gateway_runnerset_worker_quota_exceeded",
			"1 when the RunnerSet WorkerQuotaExceeded condition is True (the namespace ResourceQuota cannot admit another worker pod), else 0.",
			[]string{"namespace", "runner_set"}, nil,
		),
		unschedulable: prometheus.NewDesc(
			"actions_gateway_runnerset_workers_unschedulable",
			"1 when the RunnerSet WorkersUnschedulable condition is True (worker pods are Pending and cannot be scheduled for a non-quota reason), else 0.",
			[]string{"namespace", "runner_set"}, nil,
		),
		notStarting: prometheus.NewDesc(
			"actions_gateway_runnerset_workers_not_starting",
			"1 when the RunnerSet WorkersNotStarting condition is True (worker pods were placed on a node and the kubelet could not start them, typically an image that will not pull), else 0.",
			[]string{"namespace", "runner_set"}, nil,
		),
		declined: prometheus.NewDesc(
			"actions_gateway_runnerset_worker_capacity_declined",
			"1 when the RunnerSet WorkerCapacityDeclined condition is True (the opt-in capacity gate is refusing job intake), else 0. The reason label carries the condition's current reason, which is what distinguishes the latched AwaitingProbe state from a live decline. Emitted only for a set whose capacity gate is enabled.",
			[]string{"namespace", "runner_set", "reason"}, nil,
		),
	}
}

func (c *runnerSetCapacityCollector) Describe(ch chan<- *prometheus.Desc) {
	ch <- c.pressure
	ch <- c.exceeded
	ch <- c.unschedulable
	ch <- c.notStarting
	ch <- c.declined
}

func (c *runnerSetCapacityCollector) Collect(ch chan<- prometheus.Metric) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	var list v2.RunnerSetList
	if err := c.reader.List(ctx, &list); err != nil {
		return
	}
	for i := range list.Items {
		rs := &list.Items[i]
		if !rs.DeletionTimestamp.IsZero() {
			continue
		}
		ch <- prometheus.MustNewConstMetric(c.pressure, prometheus.GaugeValue,
			conditionGaugeValue(rs.Status.Conditions, v2.ConditionWorkerQuotaPressure), rs.Namespace, rs.Name)
		ch <- prometheus.MustNewConstMetric(c.exceeded, prometheus.GaugeValue,
			conditionGaugeValue(rs.Status.Conditions, v2.ConditionWorkerQuotaExceeded), rs.Namespace, rs.Name)
		ch <- prometheus.MustNewConstMetric(c.unschedulable, prometheus.GaugeValue,
			conditionGaugeValue(rs.Status.Conditions, v2.ConditionWorkersUnschedulable), rs.Namespace, rs.Name)
		ch <- prometheus.MustNewConstMetric(c.notStarting, prometheus.GaugeValue,
			conditionGaugeValue(rs.Status.Conditions, v2.ConditionWorkersNotStarting), rs.Namespace, rs.Name)
		if gate := meta.FindStatusCondition(rs.Status.Conditions, v2.ConditionWorkerCapacityDeclined); gate != nil {
			ch <- prometheus.MustNewConstMetric(c.declined, prometheus.GaugeValue,
				conditionGaugeValue(rs.Status.Conditions, v2.ConditionWorkerCapacityDeclined),
				rs.Namespace, rs.Name, gate.Reason)
		}
	}
}

// registerRunnerSetCapacityMetrics registers the RunnerSet worker-capacity collector
// with the controller-runtime registry. Like registerWorkerQuotaMetrics it tolerates
// double registration across test managers.
func registerRunnerSetCapacityMetrics(reader client.Reader) {
	if err := crmetrics.Registry.Register(NewRunnerSetCapacityCollector(reader)); err != nil {
		if _, ok := err.(prometheus.AlreadyRegisteredError); !ok {
			panic(err)
		}
	}
}
