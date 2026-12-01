package provisioner

import (
	"fmt"
	"log/slog"
	"strings"

	corev1 "k8s.io/api/core/v1"
)

// Own-limit evictions: the kubelet writes the PodFailed/Evicted shape the eviction arm
// keys on for node pressure, which a fresh pod on a fresh node clears, and for a pod
// that outgrows its OWN local-storage limit, which a re-run repeats. The second is
// withheld as own_limit before a budget slot is spent, and only where two kubelet
// signals agree: one of the three fixed limit messages, and no
// DisruptionTarget=True/TerminationByKubelet condition. An Evicted pod that matches
// neither keeps the eviction arm's re-run. Measured on kind v1.35.5; the capture is in
// docs/design/04-operational-flows.md, "An eviction for the pod's own limit is not a
// disruption". An OOMKilled runner shares the label but not the evidence
// (oom_class.go).

// ownLimitMessageFragments are the fixed parts of the kubelet's three limit-eviction
// messages (pkg/kubelet/eviction/helpers.go at v1.35.5: podEphemeralStorageMessageFmt,
// containerEphemeralStorageMessageFmt, emptyDirMessageFmt).
var ownLimitMessageFragments = []string{
	"Pod ephemeral local storage usage exceeds the total limit of containers ",
	" exceeded its local ephemeral storage limit ",
	" exceeds the limit ",
}

// ownLimitEviction returns the kubelet's eviction message when pod was evicted for
// exceeding its own local-storage limit, and "" for any other pod — including a
// node-pressure eviction, which the eviction arm still recovers.
func ownLimitEviction(pod *corev1.Pod) string {
	if pod.Status.Phase != corev1.PodFailed || pod.Status.Reason != podReasonEvicted {
		return ""
	}
	if terminatedByKubeletPressure(pod) {
		return ""
	}
	msg := pod.Status.Message
	for _, f := range ownLimitMessageFragments {
		if strings.Contains(msg, f) {
			return msg
		}
	}
	return ""
}

// terminatedByKubeletPressure reports the condition the kubelet's node-pressure path
// stamps and its limit paths do not.
func terminatedByKubeletPressure(pod *corev1.Pod) bool {
	for i := range pod.Status.Conditions {
		c := &pod.Status.Conditions[i]
		if c.Type == corev1.DisruptionTarget &&
			c.Status == corev1.ConditionTrue &&
			c.Reason == corev1.PodReasonTerminationByKubelet {
			return true
		}
	}
	return false
}

// rerunWithheldReasonOwnLimit is the reason label for an eviction the job caused by
// outgrowing its own limit.
const rerunWithheldReasonOwnLimit = "own_limit"

// withholdOwnLimitRerun surfaces an own-limit eviction in place of its re-run. No
// budget slot is reserved, so the run keeps both for a disruption that a re-run can
// actually fix.
func (p *Provisioner) withholdOwnLimitRerun(target Target, runID, tier string, log *slog.Logger, kubeletMessage string) {
	log.Info("worker pod evicted for exceeding its own limit; no automatic re-run",
		"runID", runID, "tier", tier, "kubeletMessage", kubeletMessage)
	p.recordRerunWithheld(target, runID, recoveryCauseEviction, rerunWithheldReasonOwnLimit,
		fmt.Sprintf("worker pod for run %s was evicted for exceeding its own limit (%s), so no automatic re-run was requested: a re-run gets the same limit. Raise the runner's ephemeral-storage limit or emptyDir sizeLimit, or reduce what the job writes, then re-run it by hand", runID, strings.TrimSpace(kubeletMessage)))
}
