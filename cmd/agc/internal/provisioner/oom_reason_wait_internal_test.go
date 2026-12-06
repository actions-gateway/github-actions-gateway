package provisioner

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
)

// newReasonFixture is newWaitFixture for a kill whose start is recorded, for job "build",
// on a gateway whose AGC acts on reasons.
func newReasonFixture(t *testing.T, change func(*corev1.Pod)) *waitFixture {
	t.Helper()
	f := newWaitFixture(t, func(pod *corev1.Pod) {
		pod.Annotations[AnnotationStartedJobID] = "job-build"
		pod.Annotations[annotationJobName] = "build"
		if change != nil {
			change(pod)
		}
	})
	f.p.OOMRetryPolicy = OOMRetryPolicyUseReportedLimit
	return f
}

// say writes a reporter's condition for container on the live pod, as the reporter does.
func (f *waitFixture) say(t *testing.T, container, reason string) {
	t.Helper()
	require.NoError(t, f.c.Status().Update(context.Background(), saying(f.live(t), container, reason)))
}

func (f *waitFixture) raised(t *testing.T) bool {
	t.Helper()
	return readLedger(t, f.p, f.target).MemoryFloors[failureKey("4242", "build")] != nil
}

// requireWithheldAbove asserts the kill was withheld as above_container, naming words.
func (f *waitFixture) requireWithheldAbove(t *testing.T, words string) {
	t.Helper()
	assert.False(t, f.raised(t), "no limit is raised")
	assert.Empty(t, readLedger(t, f.p, f.target).Pending, "no re-run is parked")
	require.Equal(t, []string{"EvictionRerunWithheld"}, f.target.events)
	assert.Contains(t, f.target.messages[0], "a pod condition says "+words)
	assert.Nil(t, f.p.classBreakers.byKey[classBreakerKey{set: f.target.Key(), cause: recoveryCauseOOM}],
		"a withheld kill must not count toward the breaker")
}

func TestOOMReasonWait_WaitsForTheRunnersReason(t *testing.T) {
	f := newReasonFixture(t, nil)
	f.scan(t)
	f.watch(t)
	f.clock.advance(oomReasonWait - time.Second)
	f.scan(t)
	f.requireNothing(t)

	f.say(t, runnerContainer, "Unknown")
	assert.False(t, f.p.OOMReasonEndsWait(f.live(t)), "an Unknown a later report can replace ends no wait")
	f.watch(t)
	f.requireNothing(t)

	f.say(t, runnerContainer, "PodsLimit")
	assert.True(t, f.p.OOMReasonEndsWait(f.live(t)))
	f.watch(t)
	f.requireWithheldAbove(t, oomReasonWords["PodsLimit"])
}

// TestOOMReasonWait_NoAgentEndsTheWaitAndActsOnNothing: a node with no reporter's agent will
// never name a limit, so the kill is handled at once as with no reason.
func TestOOMReasonWait_NoAgentEndsTheWaitAndActsOnNothing(t *testing.T) {
	f := newReasonFixture(t, nil)
	f.scan(t)
	f.watch(t)
	f.requireNothing(t)

	f.say(t, runnerContainer, "NoAgent")
	assert.True(t, f.p.OOMReasonEndsWait(f.live(t)))
	assert.Empty(t, runnerOOMReason(f.live(t)), "no limit to act on")
	f.watch(t)
	assert.True(t, f.raised(t), "retried as with no reason, before the wait is over")
	assert.NotContains(t, f.target.events, "EvictionRerunWithheld")
}

// TestOOMReasonWait_EndsOnlyOnANamedLimit: Unknown, a reason the kernel log alone gave, one
// the AGC does not know, or one about another container leaves the wait running, and the
// kill is then handled as with no reason.
func TestOOMReasonWait_EndsOnlyOnANamedLimit(t *testing.T) {
	for _, tc := range []struct{ name, container, reason string }{
		{"unknown", runnerContainer, "Unknown"},
		{"a reason from the kernel log alone", runnerContainer, "LogPodsLimit"},
		{"the node's memory by the kernel log alone", runnerContainer, "LogNodeLimit"},
		{"a reason it does not know", runnerContainer, "SomebodySaysPodsLimit"},
		{"another container's reason", "dind", "PodsLimit"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newReasonFixture(t, nil)
			f.say(t, tc.container, tc.reason)
			assert.False(t, f.p.OOMReasonEndsWait(f.live(t)))
			f.watch(t)
			f.scan(t)
			f.requireNothing(t)

			f.clock.advance(oomReasonWait)
			f.scan(t)
			assert.True(t, f.raised(t), "once the wait is over the kill is retried as with no reason")
			require.Contains(t, f.target.events, "MemoryLimitRaisedForRetry")
			for _, m := range f.target.messages {
				assert.NotContains(t, m, "a pod condition says")
			}
		})
	}
}

func TestOOMReasonWait_ByReason(t *testing.T) {
	for _, tc := range []struct {
		name, reason string
		change       func(*corev1.Pod)
		withheld     bool
		says         string
	}{
		{"its own limit is retried, and says so", "ContainerLimit", nil, false, oomReasonWords["ContainerLimit"]},
		{"the pod's limit", "PodLimit", nil, true, oomReasonWords["PodLimit"]},
		{"the pods' limit", "PodsLimit", nil, true, oomReasonWords["PodsLimit"]},
		{"above the pods", "AbovePodsLimit", nil, true, oomReasonWords["AbovePodsLimit"]},
		{"above the pods, on a set whose profile derives no limit", "AbovePodsLimit",
			func(p *corev1.Pod) { delete(p.Annotations, AnnotationSizingProfile) }, true, oomReasonWords["AbovePodsLimit"]},
		{"a slice's limit", "SliceLimit", nil, true, oomReasonWords["SliceLimit"]},
		{"the node's memory", "NodeLimit", nil, true, oomReasonWords["NodeLimit"]},
		{"above the pods, on a runner with no limit", "PodsLimit",
			func(p *corev1.Pod) { p.Spec.Containers[0].Resources.Limits = nil }, true, oomReasonWords["PodsLimit"]},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newReasonFixture(t, func(p *corev1.Pod) {
				if tc.change != nil {
					tc.change(p)
				}
				*p = *saying(p, runnerContainer, tc.reason)
			})
			f.watch(t)
			if tc.withheld {
				f.requireWithheldAbove(t, tc.says)
				assert.Contains(t, f.target.messages[0], "No limit was raised and no automatic re-run was requested")
				return
			}
			assert.True(t, f.raised(t))
			require.Contains(t, f.target.events, "MemoryLimitRaisedForRetry")
			said := strings.Join(f.target.messages, "\n")
			if tc.says == "" {
				assert.NotContains(t, said, "a pod condition says")
				assert.Contains(t, said, "does not say whether it reached that limit")
			} else {
				assert.Contains(t, said, "a pod condition says "+tc.says)
			}
		})
	}
}

// TestOOMReasonWait_RecordChangesNothing: the default waits for nothing and acts on no
// reason.
func TestOOMReasonWait_RecordChangesNothing(t *testing.T) {
	for _, mode := range []OOMRetryPolicyMode{"", OOMRetryPolicyAssumeContainerLimit} {
		f := newReasonFixture(t, func(p *corev1.Pod) { *p = *saying(p, runnerContainer, "PodsLimit") })
		f.p.OOMRetryPolicy = mode
		assert.False(t, f.p.OOMReasonEndsWait(f.live(t)))
		_, waiting := f.p.awaitingOOMReason(f.live(t), f.clock.now())
		assert.False(t, waiting)
		f.watch(t)
		assert.True(t, f.raised(t), "mode %q", mode)
		for _, m := range f.target.messages {
			assert.NotContains(t, m, "a pod condition says")
		}
	}
}

// TestOOMReasonWait_HoldsAKillItMayNotRetry: a kill the class would not retry is still
// kept for its reason, and looked at again when the wait ends.
func TestOOMReasonWait_HoldsAKillItMayNotRetry(t *testing.T) {
	f := newReasonFixture(t, func(p *corev1.Pod) { p.Spec.Containers[0].Resources.Limits = nil })
	end := f.clock.now()
	until, look, hold := f.p.HoldUnclaimedOOM(f.target, f.live(t), end)
	require.True(t, hold)
	assert.True(t, end.Add(oomReasonWait).Equal(look), "looked at %s", look)
	assert.True(t, until.After(look))

	_, _, hold = f.p.HoldUnclaimedOOM(f.target, f.live(t), end.Add(oomReasonWait))
	assert.False(t, hold, "the wait is over")
	f.p.OOMRetryPolicy = OOMRetryPolicyAssumeContainerLimit
	_, _, hold = f.p.HoldUnclaimedOOM(f.target, f.live(t), end)
	assert.False(t, hold, "the default holds no such kill")
}

// TestOOMReasonWait_ARetryableKillIsLookedAtWhenItEnds: one held for its start already is
// looked at again when the reason's wait ends, not only on the start's retry.
func TestOOMReasonWait_ARetryableKillIsLookedAtWhenItEnds(t *testing.T) {
	f := newReasonFixture(t, nil)
	now := f.clock.now().Add(oomReasonWait - time.Second)
	_, look, hold := f.p.HoldUnclaimedOOM(f.target, f.live(t), now)
	require.True(t, hold)
	assert.True(t, f.clock.now().Add(oomReasonWait).Equal(look), "looked at %s", look)
}

// TestOOMReasonWait_AGoneKillWaitsForNothing: no reason can be written on a deleted pod,
// so its kill is handled at once.
func TestOOMReasonWait_AGoneKillWaitsForNothing(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*corev1.Pod)
		event  string
	}{
		{"a kill it retries", nil, "MemoryLimitRaisedForRetry"},
		{"a kill it does not", func(p *corev1.Pod) { delete(p.Annotations, AnnotationSizingProfile) }, "EvictionRerunWithheld"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newReasonFixture(t, tc.change)
			gone := f.live(t)
			require.NoError(t, f.c.Delete(context.Background(), gone))
			done, err := f.p.SettleDeletedKill(context.Background(), f.target, gone)
			require.NoError(t, err)
			<-done
			assert.Equal(t, []string{tc.event}, f.target.events)
		})
	}
}

func TestParseOOMRetryPolicyMode(t *testing.T) {
	for in, want := range map[string]OOMRetryPolicyMode{
		"": OOMRetryPolicyAssumeContainerLimit, "AssumeContainerLimit": OOMRetryPolicyAssumeContainerLimit, "UseReportedLimit": OOMRetryPolicyUseReportedLimit,
		" usereportedlimit ": OOMRetryPolicyUseReportedLimit, "UseReportedLimits": OOMRetryPolicyAssumeContainerLimit,
	} {
		assert.Equal(t, want, ParseOOMRetryPolicyMode(in), "%q", in)
	}
}
