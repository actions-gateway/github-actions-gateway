package provisioner

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

// queued is a job no runner has taken, which a force-cancel ends.
func queued(name string, needs ...string) runJob { return runJob{name: name, needs: needs} }

// abandonBeside abandons the queued job build of the run jobsAPI serves, so GAG
// force-cancels the run, and fires its re-run on a placed worker. The run's cancelled jobs
// and its failures are then left to the pending sweep.
func abandonBeside(t *testing.T, p *Provisioner, target *stubTarget) {
	t.Helper()
	ctx := context.Background()
	p.forceCancelAbandonedRun(ctx, target, "myorg", "myrepo", "4242", evictionTierScaleSet, discardLog,
		rerunDisruption{key: "pod-build", job: "build"})
	fireAbandoned(t, p, 1)
}

// fireAbandoned places a worker of the set and requires the abandoned sweep to fire want
// waits on it.
func fireAbandoned(t *testing.T, p *Provisioner, want int) {
	t.Helper()
	ctx := context.Background()
	at := p.nowFn().Add(time.Second)
	bound := scaleSetWorkerPod(fmt.Sprintf("runner-gpu-%d", at.UnixNano()), identityAnnotations())
	bound.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodScheduled, Status: corev1.ConditionTrue,
		LastTransitionTime: metav1.NewTime(at)}}
	require.NoError(t, p.Client.Create(ctx, bound))
	sweepAndWait(t, p, ctx, want)
}

// drain sweeps the parked re-runs, ending each attempt they start, until every turn is over.
func drain(t *testing.T, p *Provisioner, api *jobsAPI, target *stubTarget, clock *testClock) {
	t.Helper()
	for range 6 {
		clock.advance(10 * time.Minute)
		for _, done := range p.sweepPendingReruns(context.Background()) {
			<-done
		}
		api.conclude()
	}
	assert.Empty(t, readLedger(t, p, target).Pending, "no turn is left")
}

// TestForceCancelled_JobsGAGCancelledAreReRunBesideAFailure: the jobs GAG's own force-cancel
// ended are re-run beside a job that failed on its own, one call each, and that job and any
// somebody else cancelled are not.
func TestForceCancelled_JobsGAGCancelledAreReRunBesideAFailure(t *testing.T) {
	const concurrency = "Canceling since a higher priority waiting request for deploy exists"
	lint := runJob{name: "lint", runner: "r-lint", conclusion: "failure"}
	for _, tc := range []struct {
		name  string
		jobs  []runJob
		setup func(a *jobsAPI)
		// between changes the run after the abandoned job's own re-run.
		between func(a *jobsAPI)
		budget  int
		want    []string
		// exhausted: a turn found the budget spent.
		exhausted bool
	}{
		{name: "one a call", jobs: []runJob{lint, queued("build"), queued("test"), queued("docs")}, budget: 5,
			want: []string{"build", "test", "docs"}},
		{name: "a dependent goes with the job it needs", jobs: []runJob{lint, queued("build"), queued("test"), queued("deploy", "test")}, budget: 5,
			want: []string{"build", "test"}},
		{name: "the default budget", jobs: []runJob{lint, queued("build"), queued("test"), queued("docs")},
			want: []string{"build", "test"}, exhausted: true},
		{name: "a leg its failed matrix had cancelled", jobs: []runJob{lint, {name: "leg", runner: "r-leg", conclusion: "cancelled"}, queued("build"), queued("test")}, budget: 5,
			want: []string{"build", "test"}},
		{name: "a concurrency group's cancel GitHub will not explain", jobs: []runJob{lint, {name: "publish", conclusion: "cancelled", cancel: concurrency}, queued("build"), queued("test")}, budget: 5,
			setup: func(a *jobsAPI) { a.denyAnnotations = true },
			want:  []string{"build", "test"}},
		{name: "a concurrency group's cancel as GAG cancelled", jobs: []runJob{lint, {name: "publish", cancel: concurrency}, queued("build"), queued("test")}, budget: 5,
			want: []string{"build", "test"}},
		{name: "a namesake somebody else cancelled", jobs: []runJob{lint, {name: "test", conclusion: "cancelled"}, queued("build"), queued("test")}, budget: 5,
			want: []string{"build"}},
		{name: "two jobs of one name", jobs: []runJob{lint, queued("build"), queued("test"), queued("test"), queued("docs")}, budget: 5,
			want: []string{"build", "docs"}},
		{name: "a user cancels the re-run", jobs: []runJob{lint, queued("build"), queued("test")}, budget: 5,
			setup: func(a *jobsAPI) { a.next["build"] = "cancelled" },
			want:  []string{"build"}},
		{name: "somebody re-ran a job since", jobs: []runJob{lint, queued("build"), queued("test")}, budget: 5,
			between: func(a *jobsAPI) { a.next["lint"] = "failure"; a.humanReruns(0) },
			want:    []string{"build", "human"}},
		{name: "somebody fixed the failure since", jobs: []runJob{lint, queued("build"), queued("test")}, budget: 5,
			between: func(a *jobsAPI) { a.humanReruns(0) },
			want:    []string{"build", "human"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, api, target, clock, newP := jobsFixture(t, tc.jobs...)
			if tc.budget > 0 {
				target.spec.MaxEvictionRetries = tc.budget
			}
			if tc.setup != nil {
				tc.setup(api)
			}
			abandonBeside(t, p, target)
			clock.advance(10 * time.Minute)
			sweepPendingAndWait(t, p, context.Background(), 1)
			api.conclude()
			require.Equal(t, []string{"build"}, api.accepted())
			if tc.between != nil {
				tc.between(api)
			}
			p = newP()
			require.NoError(t, p.AdoptPendingReruns(context.Background(), target))
			drain(t, p, api, target, clock)

			assert.Equal(t, tc.want, api.accepted())
			messages := strings.Join(target.messages, "")
			assert.Equal(t, tc.exhausted, strings.Contains(messages, "auto-retry budget is exhausted"), messages)
			assert.Equal(t, len(tc.want), readLedger(t, p, target).Reruns["4242"].Count+strings.Count(strings.Join(api.accepted(), " "), "human"),
				"each call takes a slot")
			for _, j := range api.jobs {
				switch {
				case j.name == "lint" && tc.between == nil:
					assert.Equal(t, "failure", j.conclusion, "the job that failed on its own is not re-run")
				case j.name == "leg" || j.name == "publish":
					assert.Zero(t, j.ranIn, "%s was cancelled by somebody else", j.name)
				}
			}
		})
	}
}

// TestForceCancelled_AnOlderAGCsCancelIsLeftAlone: a cancel recorded without the jobs that
// were cancelled before it does not say which ones GAG ended.
func TestForceCancelled_AnOlderAGCsCancelIsLeftAlone(t *testing.T) {
	p, api, target, clock, _ := jobsFixture(t, runJob{name: "lint", runner: "r-lint", conclusion: "failure"}, queued("build"), queued("test"))
	p.forceCancelAbandonedRun(context.Background(), target, "myorg", "myrepo", "4242", evictionTierScaleSet, discardLog,
		rerunDisruption{key: "pod-build", job: "build"})
	require.NoError(t, p.updateRerunLedger(context.Background(), target, func(l *rerunLedger, _ time.Time) bool {
		l.Reruns["4242"].CancelledBefore, l.Reruns["4242"].CancelledBeforeAttempt = nil, 0
		return true
	}))
	fireAbandoned(t, p, 1)
	drain(t, p, api, target, clock)
	assert.Equal(t, []string{"build"}, api.accepted())
}

// TestForceCancelled_AJobAbandonedAgainKeepsItsWait: where the abandoned job's re-run is
// abandoned too, the jobs still cancelled are not re-run into the pool it waits on.
func TestForceCancelled_AJobAbandonedAgainKeepsItsWait(t *testing.T) {
	ctx := context.Background()
	p, api, target, clock, _ := jobsFixture(t, runJob{name: "lint", runner: "r-lint", conclusion: "failure"}, queued("build"), queued("test"))
	target.spec.MaxEvictionRetries = 5
	abandonBeside(t, p, target)
	api.next["build"] = stillQueued
	clock.advance(10 * time.Minute)
	sweepPendingAndWait(t, p, ctx, 1)
	require.Equal(t, []string{"build"}, api.accepted())

	p.forceCancelAbandonedRun(ctx, target, "myorg", "myrepo", "4242", evictionTierScaleSet, discardLog,
		rerunDisruption{key: "pod-build-2", job: "build"})
	delete(api.next, "build")
	clock.advance(10 * time.Minute)
	sweepPendingAndWait(t, p, ctx, 0)
	assert.Equal(t, []string{"build"}, api.accepted(), "nothing is re-run before capacity returns")

	fireAbandoned(t, p, 1)
	drain(t, p, api, target, clock)
	require.Len(t, api.accepted(), 2)
	assert.Contains(t, api.accepted()[1], "build")
}

// TestForceCancelled_APersonsRerunEndsTheTurn: where a person re-ran a job between GAG's
// re-runs of a killed job and an abandoned one, the jobs still cancelled are left as they are.
func TestForceCancelled_APersonsRerunEndsTheTurn(t *testing.T) {
	for _, tc := range []struct {
		person bool
		want   []string
	}{
		{want: []string{"r-gpu", "build", "test"}},
		{person: true, want: []string{"r-gpu", "human", "build"}},
	} {
		t.Run(fmt.Sprintf("person=%t", tc.person), func(t *testing.T) {
			ctx := context.Background()
			p, api, target, clock, _ := jobsFixture(t, runJob{name: "lint", runner: "r-lint", conclusion: "failure"},
				runJob{name: "gpu", runner: "r-gpu", conclusion: "failure"}, queued("build"), queued("test"))
			target.spec.MaxEvictionRetries = 5
			api.next["lint"] = "failure"
			parkKill(p, target, "pod-gpu", "gpu", "r-gpu")
			abandonBeside(t, p, target)
			clock.advance(10 * time.Minute)
			sweepPendingAndWait(t, p, ctx, 1)
			api.conclude()
			if tc.person {
				api.humanReruns(0)
			}
			drain(t, p, api, target, clock)
			assert.Equal(t, tc.want, api.accepted())
		})
	}
}

// TestForceCancelled_AnUnreadLedgerKeepsTheTurn: a failed read of the ledger puts the
// release off, rather than re-running the abandoned job and forgetting the ones beside it.
func TestForceCancelled_AnUnreadLedgerKeepsTheTurn(t *testing.T) {
	ctx := context.Background()
	// The first read is the sweep's own.
	for failed, name := range map[int]string{2: "the claim's read", 3: "the read of the jobs GAG cancelled"} {
		t.Run(name, func(t *testing.T) {
			p, api, target, clock, _ := jobsFixture(t, runJob{name: "lint", runner: "r-lint", conclusion: "failure"}, queued("build"), queued("test"))
			abandonBeside(t, p, target)
			reads := 0
			p.APIReader = interceptor.NewClient(p.Client.(client.WithWatch), interceptor.Funcs{
				Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					if reads++; reads == failed {
						return errors.New("the API server is away")
					}
					return c.Get(ctx, key, obj, opts...)
				},
			})
			clock.advance(10 * time.Minute)
			sweepPendingAndWait(t, p, ctx, 0)
			require.Equal(t, failed, reads, "nothing is read after the failure")
			assert.Empty(t, api.accepted())
			drain(t, p, api, target, clock)
			assert.Equal(t, []string{"build", "test"}, api.accepted())
		})
	}
}

// TestForceCancelled_RootsComeBeforeTheirDependents, whatever order GitHub lists them in.
func TestForceCancelled_RootsComeBeforeTheirDependents(t *testing.T) {
	run := runState{attempt: 2}
	r := &rerunRecord{CancelledBeforeAttempt: 2}
	job := func(id int64, name string) workflowJobSummary {
		return workflowJobSummary{ID: id, Name: name, Conclusion: runConclusionCancelled}
	}
	assert.Equal(t, []string{"test", "deploy"}, forceCancelled(r, run, []workflowJobSummary{job(9, "deploy"), job(3, "test")}, nil))

	var many []workflowJobSummary
	for i := range maxMergedPerAttempt + 1 {
		many = append(many, job(int64(i), fmt.Sprintf("leg-%d", i)))
	}
	assert.Len(t, forceCancelled(r, run, many, nil), maxMergedPerAttempt, "the ledger entry stays bounded")
}

// TestForceCancelled_ARefusedCancelIsNotGAGs: where GitHub refuses GAG's force-cancel, what
// somebody else cancels after it is not re-run as GAG's.
func TestForceCancelled_ARefusedCancelIsNotGAGs(t *testing.T) {
	ctx := context.Background()
	lint := runJob{name: "lint", runner: "r-lint", conclusion: "failure"}
	abandon := func(p *Provisioner, target *stubTarget, job string) {
		p.forceCancelAbandonedRun(ctx, target, "myorg", "myrepo", "4242", evictionTierScaleSet, discardLog,
			rerunDisruption{key: "pod-" + job, job: job})
	}

	t.Run("a person then cancels the run", func(t *testing.T) {
		p, api, target, clock, _ := jobsFixture(t, lint, runJob{name: "gpu", runner: "r-gpu", conclusion: "failure"}, queued("build"), queued("test"))
		target.spec.MaxEvictionRetries = 5
		parkKill(p, target, "pod-gpu", "gpu", "r-gpu")
		api.refuseForceCancels = 1
		abandon(p, target, "build")
		api.personCancels()
		drain(t, p, api, target, clock)
		assert.Empty(t, api.accepted())
	})

	t.Run("a concurrency group cancels a job before GAG's next force-cancel", func(t *testing.T) {
		p, api, target, clock, _ := jobsFixture(t, lint, queued("publish"), queued("build"), queued("test"))
		target.spec.MaxEvictionRetries = 5
		api.denyAnnotations = true
		api.refuseForceCancels = 1
		abandon(p, target, "test")
		api.mu.Lock()
		api.jobs[1].conclusion = "cancelled"
		api.mu.Unlock()
		abandonBeside(t, p, target)
		drain(t, p, api, target, clock)
		assert.Equal(t, []string{"build", "test"}, api.accepted())
	})
}

// TestForceCancelled_AnUnansweredCancelNamesNoJobs: an AGC that stops between recording its
// force-cancel and hearing GitHub accept it leaves no job to re-run as one GAG ended.
func TestForceCancelled_AnUnansweredCancelNamesNoJobs(t *testing.T) {
	ctx := context.Background()
	p, api, target, clock, _ := jobsFixture(t, runJob{name: "lint", runner: "r-lint", conclusion: "failure"},
		runJob{name: "gpu", runner: "r-gpu", conclusion: "failure"}, queued("build"), queued("test"))
	target.spec.MaxEvictionRetries = 5
	parkKill(p, target, "pod-gpu", "gpu", "r-gpu")
	a, err := p.recordAbandonedAttempt(ctx, target, "myorg", "myrepo", "4242", discardLog)
	require.NoError(t, err)
	require.Equal(t, 1, a.attempt)
	api.personCancels()
	drain(t, p, api, target, clock)
	assert.NotContains(t, api.accepted(), "build")
	assert.NotContains(t, api.accepted(), "test")
}

// TestSettleSelfCancel: only the list read before the attempt's first accepted force-cancel
// says what somebody else had cancelled, and a refused one leaves the record as it was.
func TestSettleSelfCancel(t *testing.T) {
	ctx := context.Background()
	p, _, target, _, _ := jobsFixture(t)
	cancelled := func(n int) (jobs []workflowJobSummary) {
		for i := range n {
			jobs = append(jobs, workflowJobSummary{ID: int64(i), Name: fmt.Sprintf("leg-%d", i), Conclusion: runConclusionCancelled})
		}
		return append(jobs, workflowJobSummary{ID: 99, Name: "build", Status: "queued"})
	}
	settle := func(attempt int, jobs []workflowJobSummary, accepted bool) *rerunRecord {
		a := abandonedAttempt{attempt: attempt, jobs: jobs, earlier: p.selfCancelledAttempt(ctx, target, "4242")}
		require.NoError(t, p.recordSelfCancel(ctx, target, "4242", attempt))
		require.NoError(t, p.settleSelfCancel(ctx, target, "4242", a, accepted))
		return readLedger(t, p, target).Reruns["4242"]
	}

	r := settle(1, cancelled(1), false)
	assert.Zero(t, r.SelfCancelledAttempt, "a refused force-cancel is not GAG's cancel")
	assert.Zero(t, r.CancelledBeforeAttempt)

	r = settle(1, cancelled(1), true)
	assert.Equal(t, 1, r.SelfCancelledAttempt)
	assert.Equal(t, []string{"leg-0"}, r.CancelledBefore)
	assert.Equal(t, 1, r.CancelledBeforeAttempt)

	r = settle(1, cancelled(3), true)
	assert.Equal(t, []string{"leg-0"}, r.CancelledBefore, "a second cancel of the attempt keeps the first's list")
	r = settle(1, cancelled(3), false)
	assert.Equal(t, 1, r.SelfCancelledAttempt, "refusing the second does not undo the first")
	assert.Equal(t, 1, r.CancelledBeforeAttempt)

	require.NoError(t, p.settleSelfCancel(ctx, target, "4242", abandonedAttempt{attempt: 1}, false))
	assert.Equal(t, 1, readLedger(t, p, target).Reruns["4242"].SelfCancelledAttempt,
		"nor does refusing one that began before the first was recorded")

	r = settle(2, cancelled(0), false)
	assert.Equal(t, 1, r.SelfCancelledAttempt, "a refusal puts back the attempt before it")
	assert.Equal(t, []string{"leg-0"}, r.CancelledBefore)

	r = settle(2, cancelled(0), true)
	assert.Empty(t, r.CancelledBefore)
	assert.Equal(t, 2, r.CancelledBeforeAttempt, "a list with no cancelled job is known")

	r = settle(3, nil, true)
	assert.Equal(t, 3, r.SelfCancelledAttempt)
	assert.NotEqual(t, 3, r.CancelledBeforeAttempt, "an attempt whose jobs were not read is not")
	r = settle(4, cancelled(maxMergedPerAttempt+1), true)
	assert.NotEqual(t, 4, r.CancelledBeforeAttempt, "nor is one with more than the record holds")
}
