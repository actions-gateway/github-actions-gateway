package controller

import (
	"fmt"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"

	"github.com/actions-gateway/github-actions-gateway/oomreporter/internal/rule"
)

// Domain is that of every condition the controller writes: a container's is of the type
// Domain, a slash, and the container's name.
const Domain = "oom.actions-gateway.com"

// eventPrefix starts the reason of every Event of a container that was killed.
const eventPrefix = "OOM"

// reasonProcess is that of an Event of a kill that ended no container.
const reasonProcess = eventPrefix + "ProcessKilled"

var words = withLog(map[rule.Reason]string{
	rule.ContainerLimit: "The container's own memory limit ran out, or those of the pod's containers together.",
	rule.PodLimit:       "The memory limit in the pod's spec.resources ran out.",
	rule.PodsLimit:      "The memory limit all pods of the node share ran out, or one the kubelet's QOSReserved gate sets on this pod's QoS class.",
	rule.SliceLimit:     "No limit of the pod's or the pods' ran out: the limit of a cgroup above them did.",
	rule.NodeLimit:      "No limit of the pod's or the pods' ran out: the node's memory as a whole did.",
	rule.AbovePodsLimit: "No limit of the pod's or the pods' ran out: memory above them did, a cgroup's, the node's, or some of its memory nodes'.",
	rule.Unknown:        "Which limit ran out is not known.",
	rule.NoAgent:        "Which limit ran out is not known: no oom-reporter agent runs on the pod's node.",
})

// withLog adds the words of the kernel's log's reasons to those of the counters'.
func withLog(words map[rule.Reason]string) map[rule.Reason]string {
	for _, r := range []rule.Reason{rule.ContainerLimit, rule.PodLimit, rule.PodsLimit, rule.SliceLimit, rule.NodeLimit, rule.AbovePodsLimit} {
		words[r.Log()] = wordsLog + words[r]
	}
	return words
}

const (
	wordsLog     = "The kernel's log says, where the counters say nothing: "
	wordsLogSays = " The kernel's log names another: "
	wordsNone    = " No limit of the pod's, or of a container's, ran out with it."
	wordsProcess = "The kernel killed a process in the pod's cgroup for memory, and no container whole. Which limit ran out is not known."
)

func (v verdict) text() string {
	t := words[v.reason]
	if v.none {
		t += wordsNone
	}
	if v.logSays != "" {
		t += wordsLogSays + words[v.logSays]
	}
	return t
}

func (e ended) ref() string { return "container ID " + e.id }

// condition is v's. One that is there, and holds the same status, gives it its transition time.
func (v verdict) condition(pod *corev1.Pod, now time.Time) (c corev1.PodCondition, changed bool) {
	c = corev1.PodCondition{
		Type:   corev1.PodConditionType(Domain + "/" + v.ended.name),
		Status: corev1.ConditionTrue, Reason: string(v.reason),
		Message: fmt.Sprintf("%s It ended at %s, %s.", v.text(), v.ended.at.UTC().Format(time.RFC3339), v.ended.ref()),
	}
	if v.reason == rule.Unknown || v.reason == rule.NoAgent {
		c.Status = corev1.ConditionUnknown
	}
	c.LastTransitionTime.Time = now
	for _, was := range pod.Status.Conditions {
		if was.Type != c.Type {
			continue
		}
		// A log's reason replaces nothing but Unknown, and only the counters' reason replaces it.
		keeps := v.weak || v.reason == rule.Unknown && rule.Reason(was.Reason).Counters() != rule.Reason(was.Reason)
		if keeps && was.Status == corev1.ConditionTrue && strings.Contains(was.Message, v.ended.ref()) {
			return was, false
		}
		if was.Status == c.Status {
			c.LastTransitionTime = was.LastTransitionTime
		}
		return c, was.Status != c.Status || was.Reason != c.Reason || was.Message != c.Message
	}
	return c, true
}
