// Package rule names the limit that ran out when a pod's container was killed for memory.
package rule

import (
	"strings"

	"github.com/actions-gateway/github-actions-gateway/oomreporter/internal/cgroup"
)

// Reason is the limit that ran out.
type Reason string

const (
	// ContainerLimit is a limit inside the pod, or the containers' limits together.
	ContainerLimit Reason = "ContainerLimit"
	// PodLimit is the pod's spec.resources memory limit.
	PodLimit Reason = "PodLimit"
	// PodsLimit is the limit all pods on the node share, or one QoS class's, which the kubelet sets
	// only under its QOSReserved feature gate.
	PodsLimit Reason = "PodsLimit"
	// SliceLimit is the limit of a cgroup above the pods' root.
	SliceLimit Reason = "SliceLimit"
	// NodeLimit is the node's whole memory.
	NodeLimit Reason = "NodeLimit"
	// AbovePodsLimit is memory above the pods that is not placed: a slice's or the node's, which only
	// the kernel's log tells apart, or a set of the node's memory nodes.
	AbovePodsLimit Reason = "AbovePodsLimit"
	// Unknown claims nothing.
	Unknown Reason = "Unknown"
	// NoAgent claims nothing either: no agent ran on the pod's node to say.
	NoAgent Reason = "NoAgent"
)

// The kernel's log's reasons, where its line names the limit and the counters name none.
const (
	LogContainerLimit Reason = "LogContainerLimit"
	LogPodLimit       Reason = "LogPodLimit"
	LogPodsLimit      Reason = "LogPodsLimit"
	LogSliceLimit     Reason = "LogSliceLimit"
	LogNodeLimit      Reason = "LogNodeLimit"
	LogAbovePodsLimit Reason = "LogAbovePodsLimit"
)

// Log is the kernel's log's reason for r, Unknown for one that names no limit.
func (r Reason) Log() Reason {
	switch r {
	case ContainerLimit, PodLimit, PodsLimit, SliceLimit, NodeLimit, AbovePodsLimit:
		return "Log" + r
	}
	return Unknown
}

// Counters is the limit a kernel's log's reason names, and r itself for any other.
func (r Reason) Counters() Reason {
	if base, ok := strings.CutPrefix(string(r), "Log"); ok && Reason(base).Log() == r {
		return Reason(base)
	}
	return r
}

// OfLevel names the limit at the level of the cgroup the kernel's line says ran out. The
// kubelet caps a pod's cgroup without a pod-level limit too, as Decide says.
func OfLevel(l cgroup.Level, podLimit bool) Reason {
	switch l {
	case cgroup.InPod:
		return ContainerLimit
	case cgroup.PodLevel:
		if podLimit {
			return PodLimit
		}
		return ContainerLimit
	case cgroup.QoSLevel, cgroup.RootLevel:
		return PodsLimit
	case cgroup.Slice:
		return SliceLimit
	case cgroup.Node:
		return NodeLimit
	case cgroup.Unplaced:
		return AbovePodsLimit
	}
	return Unknown
}

// Decide names the limit behind r. podLimit is whether the pod's spec.resources sets a
// memory limit: the kubelet caps a pod's cgroup without one too, at the sum of its
// containers' limits.
//
// A kill of one process ends a container or does not, so nothing is claimed for it. Every
// whole kill at a limit follows at least one allocation counted there, so a count
// smaller than the kills leaves one that met some other limit. A larger one proves nothing:
// several allocations can wait for one kill, and each is counted. A limit below a container
// kills no container whole, so what was counted there says nothing once the containers'
// own files have. A limit of the pod's or a container's met within the last minute may be
// what this kill waited for.
func Decide(r cgroup.Rise, podLimit bool) Reason {
	inside := r.Inside
	if r.Confirmed && r.Read {
		inside = r.Own
	}
	switch {
	case r.Late || r.Torn || r.Singles > 0:
		return Unknown
	case r.Pod+r.Pods == 0 && r.Own > 0 && r.Own == r.GroupKills:
		return ContainerLimit
	case inside+r.Pods == 0 && r.Pod > 0 && r.GroupKills == 1 && !r.RecentOwn:
		if podLimit {
			return PodLimit
		}
		return ContainerLimit
	case !r.Confirmed:
		return Unknown
	case inside+r.Pod == 0 && r.Pods > 0 && r.Pods >= r.GroupKills+r.Peers && !r.RecentOwn:
		return PodsLimit
	case inside+r.Pod+r.Pods == 0 && !r.Recent:
		return AbovePodsLimit
	}
	return Unknown
}
