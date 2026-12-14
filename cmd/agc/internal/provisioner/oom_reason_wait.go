package provisioner

import (
	"log/slog"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
)

// The out-of-memory class acting on a reporter's reason, where the gateway opts in. The
// operator-facing account is docs/design/04-operational-flows.md, "Acting on the limit
// a pod condition names".

// OOMRetryPolicyMode is what the out-of-memory class does with the reason a reporter
// writes on a killed worker's pod.
type OOMRetryPolicyMode string

const (
	// OOMRetryPolicyAssumeContainerLimit repeats the reason in the failed job's record and changes no
	// action. The default, and what an unset, empty or unrecognised AGC_OOM_RETRY_POLICY
	// resolves to.
	OOMRetryPolicyAssumeContainerLimit OOMRetryPolicyMode = "AssumeContainerLimit"
	// OOMRetryPolicyUseReportedLimit also waits for the runner's reason, and withholds the raise and
	// the re-run where the limit that ran out was above the runner's own.
	OOMRetryPolicyUseReportedLimit OOMRetryPolicyMode = "UseReportedLimit"
)

// ParseOOMRetryPolicyMode maps the AGC_OOM_RETRY_POLICY value onto a mode. Anything it
// does not recognise resolves to OOMRetryPolicyAssumeContainerLimit, so a GMC newer than the AGC image
// can only leave the actions as they were.
func ParseOOMRetryPolicyMode(s string) OOMRetryPolicyMode {
	if strings.EqualFold(strings.TrimSpace(s), string(OOMRetryPolicyUseReportedLimit)) {
		return OOMRetryPolicyUseReportedLimit
	}
	return OOMRetryPolicyAssumeContainerLimit
}

// oomReasonWait is how long after its pod ends a kill waits for its runner's reason: a
// guess at several times the reporter's delay, 10 s of which is its hold of an answer
// that rests on a container's end time.
const oomReasonWait = 30 * time.Second

// oomLimitReasons are the reasons a reporter reads off the cgroup counters that name a
// limit, the only ones that end the wait or change an action. A reason from the kernel log
// alone can be a line a job wrote before the counters answered, and a reporter can replace
// an Unknown with one of these.
var oomLimitReasons = map[string]bool{
	"ContainerLimit": true, "PodLimit": true, "PodsLimit": true, "SliceLimit": true, "NodeLimit": true, "AbovePodsLimit": true,
}

// runnerOOMReason returns the limit a reporter named for pod's runner, "" where it named
// none.
func runnerOOMReason(pod *corev1.Pod) string {
	if reason := runnerOOMAnswer(pod); oomLimitReasons[reason] {
		return reason
	}
	return ""
}

// runnerOOMAnswer returns what ends the wait for pod's runner: a limit, or NoAgent, which says
// no limit will be named.
func runnerOOMAnswer(pod *corev1.Pod) string {
	for _, c := range pod.Status.Conditions {
		if container, reason, ok := oomReason(c); ok && container == runnerContainer && (oomLimitReasons[reason] || reason == oomReasonNoAgent) {
			return reason
		}
	}
	return ""
}

// runnerOOMSaid reports whether a reporter's condition on pod speaks for its runner at all.
func runnerOOMSaid(pod *corev1.Pod) bool {
	for _, c := range pod.Status.Conditions {
		if container, _, ok := oomReason(c); ok && container == runnerContainer {
			return true
		}
	}
	return false
}

// oomReasonToActOn is the reason the class acts on for pod's kill, "" where it acts as it
// does with none.
func (p *Provisioner) oomReasonToActOn(pod *corev1.Pod) string {
	if p.OOMRetryPolicy != OOMRetryPolicyUseReportedLimit {
		return ""
	}
	return runnerOOMReason(pod)
}

// awaitingOOMReason returns when pod's wait for its runner's reason ends, and whether it
// is still waiting at now.
func (p *Provisioner) awaitingOOMReason(pod *corev1.Pod, now time.Time) (deadline time.Time, waiting bool) {
	// The pod's own test first: the reaper calls this on every terminal pod.
	if !oomKilledAwaitingRecovery(pod) || p.OOMRetryPolicy != OOMRetryPolicyUseReportedLimit || runnerOOMAnswer(pod) != "" {
		return time.Time{}, false
	}
	if _, disrupted := disruptionAwaitingRecovery(pod); disrupted {
		return time.Time{}, false
	}
	deadline = PodTerminalTime(pod).Add(oomReasonWait)
	return deadline, now.Before(deadline)
}

// How a kill's wait for its runner's reason ended.
const (
	oomReasonWaitLimit   = "limit"
	oomReasonWaitNoAgent = "no_agent"
	oomReasonWaitNoLimit = "no_limit"
	oomReasonWaitExpired = "expired"
	oomReasonWaitGone    = "pod_gone"
)

// countOOMReasonWait counts how pod's wait for its runner's reason ended, where the class
// waited for one, and logs a wait that ended with no limit named.
func (p *Provisioner) countOOMReasonWait(target Target, pod *corev1.Pod, log *slog.Logger) {
	if p.OOMRetryPolicy != OOMRetryPolicyUseReportedLimit {
		return
	}
	outcome := oomReasonWaitLimit
	switch answer := runnerOOMAnswer(pod); {
	case answer == oomReasonNoAgent:
		outcome = oomReasonWaitNoAgent
	case answer != "":
	case PodTerminalTime(pod).Add(oomReasonWait).After(p.nowFn()):
		outcome = oomReasonWaitGone
		log.Info("runner killed for memory was deleted before a reporter's condition named a limit; handling it as with no reporter")
	case runnerOOMSaid(pod):
		outcome = oomReasonWaitNoLimit
		log.Info("the reporter's condition named no limit for the runner killed for memory; handling it as with no reporter")
	default:
		outcome = oomReasonWaitExpired
		log.Info("no reporter's condition came for the runner killed for memory in time; handling it as with no reporter",
			"wait", oomReasonWait.String())
	}
	if p.Metrics != nil {
		key := target.Key()
		p.Metrics.OOMReasonWaits.WithLabelValues(key.Namespace, key.Name, outcome).Inc()
	}
}

// OOMReasonEndsWait reports whether pod, an unclaimed kill, has the reason its wait is
// for, the edge that starts its recovery.
func (p *Provisioner) OOMReasonEndsWait(pod *corev1.Pod) bool {
	return p.OOMRetryPolicy == OOMRetryPolicyUseReportedLimit && oomKilledAwaitingRecovery(pod) && runnerOOMAnswer(pod) != ""
}

// aboveContainerAdvice is what a withheld re-run's Event tells the operator to do where
// reason names a limit above the runner's own, ok only for such a reason.
func aboveContainerAdvice(reason string) (advice string, ok bool) {
	switch reason {
	case "PodLimit":
		return "No limit was raised and no automatic re-run was requested, because the pod's own limit ran out, which a higher runner limit does not change. Raise the pod-level memory limit in the RunnerTemplate or reduce what the job uses; then re-run it by hand", true
	case "PodsLimit", "SliceLimit", "NodeLimit", "AbovePodsLimit":
		return "No limit was raised and no automatic re-run was requested, because memory ran out above the pod, which a higher limit does not change and which may be another pod's doing or the job's own. Look at the node's other pods and their use beside their requests; a re-run by hand may pass on another node", true
	}
	return "", false
}
