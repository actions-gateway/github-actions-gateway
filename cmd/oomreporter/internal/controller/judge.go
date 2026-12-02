// Package controller says on each pod which limit ran out when a container of it was killed for
// memory, from its node's report.
package controller

import (
	"fmt"
	"slices"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"

	"github.com/actions-gateway/github-actions-gateway/oomreporter/internal/report"
	"github.com/actions-gateway/github-actions-gateway/oomreporter/internal/rule"
)

const (
	// endedWithin bounds how far apart a kill and the end of a container it may be of are, the
	// clock of both being the node's. A status has whole seconds.
	endedWithin = 5 * time.Second
	// hold is how long after its container's end a verdict that is joined is said. The kill it is
	// joined to may be another's, and that of this one in the node's next report, which is written
	// at most 8 seconds after the one before. One longer than holdMost, by a clock that is behind
	// the node's, is none.
	hold     = 10 * time.Second
	holdMost = 2 * hold

	reasonOOMKilled = "OOMKilled"
	exitSIGKILL     = 137
)

// verdict is which limit ran out when a container was killed.
type verdict struct {
	ended  ended
	reason rule.Reason
	at     time.Time
	// none: no limit of the pod or inside it ran out with the kill.
	none bool
	// joined: the container is told by the time of its end, and not by its counts.
	joined bool
	// weak: it takes back nothing that another kill says of the container.
	weak bool
	// logSays is the other limit the kernel's line names, where the counters name one.
	logSays rule.Reason
}

// ended is an end of a container.
type ended struct {
	name, id string
	field    string
	code     int32
	at       time.Time
	// oom: it is the container's last, as OOMKilled.
	oom bool
}

// life is when a container's cgroup was there, zero where it is not known or has no end.
type life struct{ start, end time.Time }

// at reports whether it may have been there at t. A status has whole seconds.
func (l life) at(t time.Time) bool {
	return l.start.Before(t.Truncate(time.Second)) && (l.end.IsZero() || t.Sub(l.end) <= endedWithin+time.Second)
}

// judge returns pod's verdicts by container, and when kills ended no container. The kernel's
// lines add words, and an answer only where the counters give none.
func judge(pod *corev1.Pod, kills []report.Kill, lines []report.Line) (verdicts []verdict, processes []time.Time) {
	all, lives := containers(pod)
	// A container whose own counts show a kill is not looked for behind another.
	shown := map[string]bool{}
	for _, k := range kills {
		if k.Rise != nil {
			for _, id := range k.Rise.Containers {
				shown[id] = true
			}
		}
	}
	by, weak := map[string]verdict{}, map[string]verdict{}
	add := func(v verdict, e ended, late bool) {
		if !e.oom {
			return
		}
		v.ended = e
		if late || !near(v.at, e.at) {
			v.reason, v.weak = rule.Unknown, true
			weak[e.name] = v
			return
		}
		if was, ok := by[e.name]; ok && was.reason != v.reason {
			v.reason = rule.Unknown
		}
		by[e.name] = v
	}
	for _, k := range kills {
		if k.Rise == nil {
			processes = append(processes, k.Time())
			continue
		}
		v := verdict{
			reason: rule.Decide(*k.Rise, podLimit(pod)), at: k.Time(),
			none: k.Rise.Late && !k.Rise.Torn && !k.Rise.RecentOwn && k.Rise.Inside+k.Rise.Pod == 0,
		}
		// More cgroups than containers and the one sandbox: one is another's, as a job with the
		// host's view of the tree can make it, and may be what has gone.
		there := 1
		for _, l := range lives {
			if l.at(v.at) {
				there++
			}
		}
		if k.Rise.Inferred > there {
			v.reason = rule.Unknown
		}
		var of, maybe []ended
		for _, e := range all {
			switch {
			case slices.Contains(k.Rise.Containers, e.id):
				of = append(of, e)
			case !shown[e.id] && e.code == exitSIGKILL && near(v.at, e.at):
				maybe = append(maybe, e)
			}
		}
		for _, e := range of {
			add(v, e, k.Rise.Late)
		}
		// Those of single processes are among Containers too.
		whole := uint64(len(k.Rise.Containers))
		if k.Rise.Singles > 0 {
			whole = 0
		}
		if k.Rise.GroupKills <= whole {
			maybe = nil
		}
		if k.Rise.GroupKills != whole+1 || len(maybe) != 1 {
			v.reason = rule.Unknown
		}
		v.joined = true
		for _, e := range maybe {
			add(v, e, k.Rise.Late)
		}
		// One seen as the agent started may be of any time.
		if k.Rise.GroupKills == 0 && len(of) == 0 && !k.Rise.Late {
			processes = append(processes, v.at)
		}
	}
	says := logSays(pod, all, lines)
	for _, e := range all {
		if !e.oom {
			continue
		}
		v, ok := by[e.name]
		if !ok {
			v, ok = weak[e.name]
		}
		log, seen := says[e.id]
		switch {
		case seen && (!ok || v.reason == rule.Unknown):
			v = verdict{ended: e, reason: log.Log(), at: e.at, weak: true}
		case seen && v.reason == rule.AbovePodsLimit && (log == rule.SliceLimit || log == rule.NodeLimit):
			// The counters see only that it was above the pods; the line says where.
			v.reason = log
		case seen && log != v.reason:
			v.logSays = log
		case !ok:
			continue
		}
		verdicts = append(verdicts, v)
	}
	return verdicts, processes
}

// logSays returns the limit the kernel's lines name for each of pod's containers killed whole
// for memory, by its ID, and none for one whose lines disagree.
func logSays(pod *corev1.Pod, all []ended, lines []report.Line) map[string]rule.Reason {
	says, torn := map[string]rule.Reason{}, map[string]bool{}
	for _, l := range lines {
		for _, e := range all {
			if !e.oom || e.code != exitSIGKILL || l.Container != e.id || !near(time.UnixMilli(l.At), e.at) {
				continue
			}
			r := rule.OfLevel(l.Level, podLimit(pod))
			if was, ok := says[e.id]; ok && was != r {
				torn[e.id] = true
			}
			says[e.id] = r
		}
	}
	for id := range torn {
		delete(says, id)
	}
	return says
}

func near(kill, end time.Time) bool {
	d := kill.Sub(end)
	return d >= -endedWithin && d <= endedWithin+time.Second
}

// containers returns the ends of pod's containers, and their lives, that its status still names.
func containers(pod *corev1.Pod) (all []ended, lives []life) {
	for _, g := range []struct {
		field    string
		statuses []corev1.ContainerStatus
	}{
		{"spec.initContainers", pod.Status.InitContainerStatuses},
		{"spec.containers", pod.Status.ContainerStatuses},
		{"spec.ephemeralContainers", pod.Status.EphemeralContainerStatuses},
	} {
		for _, s := range g.statuses {
			if s.State.Running != nil {
				lives = append(lives, life{start: s.State.Running.StartedAt.Time})
			}
			ends := slices.DeleteFunc([]*corev1.ContainerStateTerminated{s.LastTerminationState.Terminated, s.State.Terminated},
				func(end *corev1.ContainerStateTerminated) bool { return end == nil })
			for i, end := range ends {
				lives = append(lives, life{end.StartedAt.Time, end.FinishedAt.Time})
				_, id, _ := strings.Cut(end.ContainerID, "://")
				all = append(all, ended{
					name: s.Name, id: id, field: fmt.Sprintf("%s{%s}", g.field, s.Name), code: end.ExitCode, at: end.FinishedAt.Time,
					oom: i == len(ends)-1 && end.Reason == reasonOOMKilled,
				})
			}
		}
	}
	return all, lives
}

// podLimit reports whether pod's spec.resources sets a memory limit.
func podLimit(pod *corev1.Pod) bool {
	if pod.Spec.Resources == nil {
		return false
	}
	limit, ok := pod.Spec.Resources.Limits[corev1.ResourceMemory]
	return ok && !limit.IsZero()
}
