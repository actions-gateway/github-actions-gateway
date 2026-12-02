package controller

import (
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/actions-gateway/github-actions-gateway/oomreporter/internal/cgroup"
	"github.com/actions-gateway/github-actions-gateway/oomreporter/internal/report"
	"github.com/actions-gateway/github-actions-gateway/oomreporter/internal/rule"
)

func line(n int, level cgroup.Level, at time.Time) report.Line {
	return report.Line{Pod: podUID, Container: id(n), Level: level, At: at.UnixMilli()}
}

func withPodLimit(p *corev1.Pod) *corev1.Pod {
	p.Spec.Resources = &corev1.ResourceRequirements{Limits: corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("1Gi")}}
	return p
}

func TestJudge_TheLogAnswersWhereTheCountersDoNot(t *testing.T) {
	late := kill(killedAt, cgroup.Rise{Late: true, GroupKills: 1, Containers: []string{id(1)}})
	for name, tc := range map[string]struct {
		pod   *corev1.Pod
		kills []report.Kill
		lines []report.Line
		want  rule.Reason
	}{
		"no kill in the report":        {pod(dead("runner", 1, killedAt)), nil, []report.Line{line(1, cgroup.InPod, killedAt)}, rule.LogContainerLimit},
		"one the agent was late for":   {pod(dead("runner", 1, killedAt)), []report.Kill{late}, []report.Line{line(1, cgroup.InPod, killedAt)}, rule.LogContainerLimit},
		"the pod's cgroup, no limit":   {pod(dead("runner", 1, killedAt)), nil, []report.Line{line(1, cgroup.PodLevel, killedAt)}, rule.LogContainerLimit},
		"the pod's cgroup, its limit":  {withPodLimit(pod(dead("runner", 1, killedAt))), nil, []report.Line{line(1, cgroup.PodLevel, killedAt)}, rule.LogPodLimit},
		"the QoS class's":              {pod(dead("runner", 1, killedAt)), nil, []report.Line{line(1, cgroup.QoSLevel, killedAt)}, rule.LogPodsLimit},
		"above the pods":               {pod(dead("runner", 1, killedAt)), nil, []report.Line{line(1, cgroup.Slice, killedAt.Add(time.Second))}, rule.LogSliceLimit},
		"a set of memory nodes":        {pod(dead("runner", 1, killedAt)), nil, []report.Line{line(1, cgroup.Unplaced, killedAt)}, rule.LogAbovePodsLimit},
		"the node's memory":            {pod(dead("runner", 1, killedAt)), nil, []report.Line{line(1, cgroup.Node, killedAt)}, rule.LogNodeLimit},
		"the node's, beside a slice's": {pod(dead("runner", 1, killedAt)), []report.Kill{late}, []report.Line{line(1, cgroup.Node, killedAt), line(1, cgroup.Slice, killedAt)}, rule.Unknown},
		"two lines that agree":         {pod(dead("runner", 1, killedAt)), nil, []report.Line{line(1, cgroup.Slice, killedAt), line(1, cgroup.Slice, killedAt)}, rule.LogSliceLimit},
		"no line: as with it off":      {pod(dead("runner", 1, killedAt)), []report.Kill{late}, nil, rule.Unknown},
		"lines that disagree say none": {pod(dead("runner", 1, killedAt)), []report.Kill{late}, []report.Line{line(1, cgroup.InPod, killedAt), line(1, cgroup.Slice, killedAt)}, rule.Unknown},
		"another container's line":     {pod(dead("runner", 1, killedAt)), []report.Kill{late}, []report.Line{line(2, cgroup.InPod, killedAt)}, rule.Unknown},
		"a line far from the end":      {pod(dead("runner", 1, killedAt)), []report.Kill{late}, []report.Line{line(1, cgroup.InPod, killedAt.Add(time.Minute))}, rule.Unknown},
	} {
		t.Run(name, func(t *testing.T) {
			verdicts, _ := judge(tc.pod, tc.kills, tc.lines)
			if tc.want == rule.Unknown && tc.kills == nil {
				assert.Empty(t, verdicts)
				return
			}
			require.Len(t, verdicts, 1)
			assert.Equal(t, tc.want, verdicts[0].reason)
			assert.Equal(t, id(1), verdicts[0].ended.id)
			assert.False(t, verdicts[0].joined, "told by its ID, not its time")
		})
	}
}

func TestJudge_TheLogTakesNoContainerItsStatusDoesNotShowKilledWhole(t *testing.T) {
	signalled := dead("runner", 1, killedAt)
	signalled.State.Terminated.ExitCode = 1
	running := alive("runner", 1)
	for name, p := range map[string]*corev1.Pod{"not by SIGKILL": pod(signalled), "still running": pod(running)} {
		verdicts, _ := judge(p, nil, []report.Line{line(1, cgroup.InPod, killedAt)})
		assert.Empty(t, verdicts, name)
	}
}

func TestJudge_TheCountersStandAndTheLogAddsWords(t *testing.T) {
	p := pod(dead("runner", 1, killedAt))
	verdicts, _ := judge(p, []report.Kill{own(killedAt, 1)}, []report.Line{line(1, cgroup.Slice, killedAt)})
	require.Len(t, verdicts, 1)
	assert.Equal(t, rule.ContainerLimit, verdicts[0].reason)
	assert.Equal(t, rule.SliceLimit, verdicts[0].logSays)
	assert.Equal(t, words[rule.ContainerLimit]+wordsLogSays+words[rule.SliceLimit], verdicts[0].text())

	verdicts, _ = judge(p, []report.Kill{own(killedAt, 1)}, []report.Line{line(1, cgroup.InPod, killedAt)})
	require.Len(t, verdicts, 1)
	assert.Equal(t, rule.ContainerLimit, verdicts[0].reason)
	assert.Empty(t, verdicts[0].logSays, "the same limit adds nothing")
}

// The counters cannot tell the node's memory from a slice's limit above the pods, and the
// line can, so it narrows AbovePodsLimit and nothing else.
func TestJudge_TheLogPlacesAKillAboveThePods(t *testing.T) {
	p := pod(dead("runner", 1, killedAt))
	for level, want := range map[cgroup.Level]rule.Reason{
		cgroup.Slice: rule.SliceLimit, cgroup.Node: rule.NodeLimit, cgroup.Unplaced: rule.AbovePodsLimit,
	} {
		verdicts, _ := judge(p, []report.Kill{above(killedAt, 1)}, []report.Line{line(1, level, killedAt)})
		require.Len(t, verdicts, 1)
		assert.Equal(t, want, verdicts[0].reason, "level %d", level)
		assert.Empty(t, verdicts[0].logSays, "level %d", level)
		assert.False(t, verdicts[0].weak, "the counters' reason, narrowed")
	}

	verdicts, _ := judge(p, []report.Kill{own(killedAt, 1)}, []report.Line{line(1, cgroup.Node, killedAt)})
	require.Len(t, verdicts, 1)
	assert.Equal(t, rule.ContainerLimit, verdicts[0].reason)
	assert.Equal(t, rule.NodeLimit, verdicts[0].logSays)
}

func TestCondition_ALogsReasonReplacesNothingButUnknown(t *testing.T) {
	e := ended{name: "runner", id: id(1), at: killedAt}
	was := func(reason string, status corev1.ConditionStatus) *corev1.Pod {
		p := pod()
		p.Status.Conditions = []corev1.PodCondition{{
			Type: corev1.PodConditionType(Domain + "/runner"), Status: status, Reason: reason,
			Message: "It ended, " + e.ref() + ".", LastTransitionTime: metav1.NewTime(killedAt),
		}}
		return p
	}
	for name, tc := range map[string]struct {
		pod     *corev1.Pod
		v       verdict
		changed bool
	}{
		"a log's over Unknown":             {was("Unknown", corev1.ConditionUnknown), verdict{ended: e, reason: rule.LogContainerLimit, weak: true}, true},
		"a log's over NoAgent":             {was("NoAgent", corev1.ConditionUnknown), verdict{ended: e, reason: rule.LogContainerLimit, weak: true}, true},
		"the counters' over NoAgent":       {was("NoAgent", corev1.ConditionUnknown), verdict{ended: e, reason: rule.ContainerLimit}, true},
		"not a log's over the counters'":   {was("PodLimit", corev1.ConditionTrue), verdict{ended: e, reason: rule.LogContainerLimit, weak: true}, false},
		"the counters' over a log's":       {was("LogPodLimit", corev1.ConditionTrue), verdict{ended: e, reason: rule.ContainerLimit}, true},
		"not Unknown over a log's":         {was("LogPodLimit", corev1.ConditionTrue), verdict{ended: e, reason: rule.Unknown}, false},
		"Unknown over the counters' still": {was("PodLimit", corev1.ConditionTrue), verdict{ended: e, reason: rule.Unknown}, true},
	} {
		t.Run(name, func(t *testing.T) {
			c, changed := tc.v.condition(tc.pod, killedAt.Add(time.Minute))
			assert.Equal(t, tc.changed, changed)
			if !changed {
				assert.Equal(t, tc.pod.Status.Conditions[0].Reason, c.Reason)
				return
			}
			assert.Equal(t, string(tc.v.reason), c.Reason)
		})
	}
}

func TestCondition_ALogsReasonIsTrueAndSaysItIsTheLogs(t *testing.T) {
	c, _ := verdict{ended: ended{name: "runner", id: id(1), at: killedAt}, reason: rule.LogPodsLimit, weak: true}.condition(pod(), killedAt)
	assert.Equal(t, corev1.ConditionTrue, c.Status)
	assert.Equal(t, "LogPodsLimit", c.Reason)
	assert.True(t, strings.HasPrefix(c.Message, wordsLog+words[rule.PodsLimit]), c.Message)
}
