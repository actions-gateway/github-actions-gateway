package provisioner

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"time"

	"github.com/actions-gateway/github-actions-gateway/api/apinames"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// The per-set failure ledger and the scale-set re-run budget it holds: a ConfigMap per
// scale-set RunnerSet, holding a count of GAG's own re-runs per run plus a record of
// what each re-run covered, so an AGC restart does not refill the budget and a second
// disruption of an attempt GAG already re-ran merges into that re-run instead of
// spending a slot. The classic tier keeps evictionCounts.
//
// Two AGC versions share this object during every rollout and rollback, so it is built
// to be rewritten by a version that does not understand all of it: unknown fields and
// maps survive a rewrite, every map entry ages itself by its own expiresAt, and a
// writer below minWriterVersion reads but never writes. Design:
// docs/design/04-operational-flows.md, "Worker Pod Eviction and Auto-Retry", "On the
// scale-set tier". The ledger also holds the failures map (flaky_jobs.go), the
// memoryFloors map (oom_class.go), the pending map (pending_rerun.go), the abandoned
// map (abandoned_rerun.go), and the unstarted map (unstarted_worker.go).

// rerunLedgerDataKey is the one data key in a failure-ledger ConfigMap.
const rerunLedgerDataKey = "failures.json"

// rerunLedgerVersion is the schema this AGC writes. rerunLedgerMinWriterVersion is the
// oldest AGC allowed to write what this one writes; it rises only for a change an older
// writer cannot make safely, and never falls.
const (
	rerunLedgerVersion          = 1
	rerunLedgerMinWriterVersion = 1
)

// rerunRecordTTL keeps a run's budget for GitHub's 30-day re-run window, measured from
// the run's latest reservation, so a budget cannot refill while the run can still be
// re-run.
const rerunRecordTTL = 30 * 24 * time.Hour

// failureRecordTTL keeps a failed job's record long enough for a re-run a day or a
// weekend later to pair with it.
const failureRecordTTL = 7 * 24 * time.Hour

// rerunLedgerMaxBytes caps the encoded ledger under the 1 MiB ConfigMap ceiling. A
// budget entry is never evicted to make room, because evicting one refills its run's
// budget: a write the budgets alone would push past the cap fails, and its re-run is
// withheld.
const rerunLedgerMaxBytes = 512 << 10

// failureRecordsCeiling is the encoded size past which failure records are evicted,
// oldest first, and then memory floors. It is half the cap, not the cap: v1.10.0
// writes this ledger too, keeps failure records it does not know, cannot evict them,
// and refuses a write past the cap, so records filling the ledger would withhold every
// re-run it reserves during a rollout or after a rollback.
const failureRecordsCeiling = rerunLedgerMaxBytes / 2

// maxMergedPerAttempt bounds the disruptions and jobs one re-run attempt lists. A
// budget record is never evicted, so an unbounded list let one run's matrix of killed
// jobs fill the ledger and refuse every other repository's re-run. A merged
// disruption past the bound is not recorded, and replayed it merges again, which spends
// no slot either.
const maxMergedPerAttempt = 16

// Re-run scopes: what one re-run covered. rerun-failed-jobs covers every failed job of
// the attempt; a single-job re-run covers only the jobs its attempt lists. A parked
// re-run is recorded as the first until its release decides (planJobRerun).
const (
	rerunScopeFailedJobs = "FailedJobs"
	rerunScopeJob        = "Job"
)

var (
	// errRerunLedgerReadOnly reports a ledger whose minWriterVersion is above this AGC's
	// schema: it may read it but must not write it.
	errRerunLedgerReadOnly = errors.New("the failure ledger was written by a newer AGC that this version may not write")
	// errRerunLedgerFull reports a write that would pass rerunLedgerMaxBytes.
	errRerunLedgerFull = errors.New("the failure ledger is at its size cap")
)

// rerunLedger is the persisted document. extra holds every top-level key this version
// does not know, written back unchanged.
type rerunLedger struct {
	Version          int                     `json:"version"`
	MinWriterVersion int                     `json:"minWriterVersion"`
	Reruns           map[string]*rerunRecord `json:"reruns,omitempty"`
	// Failures holds each failed scale-set job until a later attempt of it completes,
	// keyed by failureKey.
	Failures map[string]*failureRecord `json:"failures,omitempty"`
	// MemoryFloors holds each job an out-of-memory retry raised the limit of, keyed by
	// failureKey.
	MemoryFloors map[string]*memoryFloor `json:"memoryFloors,omitempty"`
	// Pending holds each retry-class re-run waiting for its run to conclude, keyed by
	// failureKey.
	Pending map[string]*pendingRerun `json:"pending,omitempty"`
	// Abandoned holds each force-cancelled abandoned run waiting for capacity to return,
	// keyed by run ID.
	Abandoned map[string]*abandonedWait `json:"abandoned,omitempty"`
	// Unstarted holds each disruption waiting for its runner's job start, keyed by runner
	// name.
	Unstarted map[string]*unstartedWorker `json:"unstarted,omitempty"`
	extra     map[string]json.RawMessage
}

// rerunRecord is one run's budget, keyed by run ID: Count is how many times GAG has
// re-run the run, Attempts what each re-run covered, keyed by the run attempt it
// re-ran from.
type rerunRecord struct {
	ExpiresAt time.Time `json:"expiresAt"`
	Count     int       `json:"count"`
	// SelfCancelledAttempt is the run attempt GAG last force-cancelled itself, so a
	// cancelled conclusion on that attempt is read as GAG's own and not as a user's.
	SelfCancelledAttempt int `json:"selfCancelledAttempt,omitempty"`
	// CancelledBefore names the jobs of attempt CancelledBeforeAttempt that were listed
	// cancelled before GAG's force-cancel of it, so somebody else cancelled them. It is
	// written once GitHub accepts that call: a CancelledBeforeAttempt other than
	// SelfCancelledAttempt means GAG may not have cancelled the attempt, or not know them.
	CancelledBefore        []string                 `json:"cancelledBefore,omitempty"`
	CancelledBeforeAttempt int                      `json:"cancelledBeforeAttempt,omitempty"`
	Attempts               map[string]*rerunAttempt `json:"attempts,omitempty"`
	extra                  map[string]json.RawMessage
}

// rerunAttempt is one re-run GAG reserved.
type rerunAttempt struct {
	Scope string `json:"scope"`
	Cause string `json:"cause"`
	// Jobs and Disruptions are what the re-run covered: the jobs, by display name, and
	// the disruptions, by worker pod name, that reserved or merged into it.
	Jobs        []string `json:"jobs,omitempty"`
	Disruptions []string `json:"disruptions,omitempty"`
	extra       map[string]json.RawMessage
}

// The alias types carry the known fields without the custom marshalers, so the
// preserving helpers below can encode and decode them with encoding/json.
type (
	rerunLedgerFields   rerunLedger
	rerunRecordFields   rerunRecord
	rerunAttemptFields  rerunAttempt
	failureRecordFields failureRecord
	memoryFloorFields   memoryFloor
	pendingRerunFields  pendingRerun
	killedWorkerFields  killedWorker
	abandonedWaitFields abandonedWait
	unstartedFields     unstartedWorker
)

// The JSON names each type declares, which the preserving helpers keep out of extra.
var (
	rerunLedgerNames = []string{"version", "minWriterVersion", "reruns", "failures", "memoryFloors", "pending",
		"abandoned", "unstarted"}
	rerunRecordNames = []string{"expiresAt", "count", "selfCancelledAttempt", "cancelledBefore",
		"cancelledBeforeAttempt", "attempts"}
	rerunAttemptNames  = []string{"scope", "cause", "jobs", "disruptions"}
	failureRecordNames = []string{"expiresAt", "failedAt", "jobID", "runner", "cause", "event", "workflowRef",
		"context"}
	memoryFloorNames  = []string{"expiresAt", "pod", "container", "killedLimit", "limit", "requestsFollow"}
	pendingRerunNames = []string{"expiresAt", "firedAt", "cause", "repository", "runID", "job", "disruption",
		"failedAttempt", "workers", "startedAttempt", "startedJob", "ownCancels", "dependents", "forceCancelled"}
	killedWorkerNames  = []string{"job", "runner", "disruption"}
	abandonedWaitNames = []string{"expiresAt", "abandonedAt", "repository", "disruption", "job", "failedAttempt",
		"requests"}
	unstartedNames = []string{"expiresAt", "disruptedAt", "cause", "disruption", "repository", "runID", "job",
		"assignedAt", "ownLimit"}
)

func (l *rerunLedger) UnmarshalJSON(b []byte) error {
	return unmarshalPreserving(b, (*rerunLedgerFields)(l), rerunLedgerNames, &l.extra)
}

func (l rerunLedger) MarshalJSON() ([]byte, error) {
	return marshalPreserving(rerunLedgerFields(l), l.extra)
}

func (r *rerunRecord) UnmarshalJSON(b []byte) error {
	return unmarshalPreserving(b, (*rerunRecordFields)(r), rerunRecordNames, &r.extra)
}

func (r rerunRecord) MarshalJSON() ([]byte, error) {
	return marshalPreserving(rerunRecordFields(r), r.extra)
}

func (a *rerunAttempt) UnmarshalJSON(b []byte) error {
	return unmarshalPreserving(b, (*rerunAttemptFields)(a), rerunAttemptNames, &a.extra)
}

func (a rerunAttempt) MarshalJSON() ([]byte, error) {
	return marshalPreserving(rerunAttemptFields(a), a.extra)
}

func (f *failureRecord) UnmarshalJSON(b []byte) error {
	return unmarshalPreserving(b, (*failureRecordFields)(f), failureRecordNames, &f.extra)
}

func (f failureRecord) MarshalJSON() ([]byte, error) {
	return marshalPreserving(failureRecordFields(f), f.extra)
}

func (m *memoryFloor) UnmarshalJSON(b []byte) error {
	return unmarshalPreserving(b, (*memoryFloorFields)(m), memoryFloorNames, &m.extra)
}

func (m memoryFloor) MarshalJSON() ([]byte, error) {
	return marshalPreserving(memoryFloorFields(m), m.extra)
}

func (r *pendingRerun) UnmarshalJSON(b []byte) error {
	return unmarshalPreserving(b, (*pendingRerunFields)(r), pendingRerunNames, &r.extra)
}

func (r pendingRerun) MarshalJSON() ([]byte, error) {
	return marshalPreserving(pendingRerunFields(r), r.extra)
}

func (w *killedWorker) UnmarshalJSON(b []byte) error {
	return unmarshalPreserving(b, (*killedWorkerFields)(w), killedWorkerNames, &w.extra)
}

func (w killedWorker) MarshalJSON() ([]byte, error) {
	return marshalPreserving(killedWorkerFields(w), w.extra)
}

func (a *abandonedWait) UnmarshalJSON(b []byte) error {
	return unmarshalPreserving(b, (*abandonedWaitFields)(a), abandonedWaitNames, &a.extra)
}

func (a abandonedWait) MarshalJSON() ([]byte, error) {
	return marshalPreserving(abandonedWaitFields(a), a.extra)
}

func (u *unstartedWorker) UnmarshalJSON(b []byte) error {
	return unmarshalPreserving(b, (*unstartedFields)(u), unstartedNames, &u.extra)
}

func (u unstartedWorker) MarshalJSON() ([]byte, error) {
	return marshalPreserving(unstartedFields(u), u.extra)
}

// unmarshalPreserving decodes b into known and stores every key not in names in extra.
// Go's decoder drops unknown fields, so without this an older AGC's compare-and-swap
// would erase whatever a newer one added.
func unmarshalPreserving(b []byte, known any, names []string, extra *map[string]json.RawMessage) error {
	if err := json.Unmarshal(b, known); err != nil {
		return err
	}
	var all map[string]json.RawMessage
	if err := json.Unmarshal(b, &all); err != nil {
		return err
	}
	for _, name := range names {
		delete(all, name)
	}
	if len(all) > 0 {
		*extra = all
	}
	return nil
}

// marshalPreserving encodes known and writes extra's keys back beside it. A known
// field wins a name clash, so a value this version writes is never shadowed by a stale
// copy it carried.
func marshalPreserving(known any, extra map[string]json.RawMessage) ([]byte, error) {
	b, err := json.Marshal(known)
	if err != nil || len(extra) == 0 {
		return b, err
	}
	var all map[string]json.RawMessage
	if err := json.Unmarshal(b, &all); err != nil {
		return nil, err
	}
	for k, v := range extra {
		if _, ok := all[k]; !ok {
			all[k] = v
		}
	}
	return json.Marshal(all)
}

// scaleSetRerunLedgerConfigMapName derives the name of an owner's failure-ledger
// ConfigMap, budgeted against the object-name ceiling like its siblings.
func scaleSetRerunLedgerConfigMapName(ownerName string) string {
	return apinames.Join(apinames.MaxObjectName, "scaleset-failures", ownerName)
}

// decodeRerunLedger parses the persisted ledger, returning an initialised empty one for
// an absent or empty value. Unparseable data is an error: a ledger nobody can read
// bounds nothing, and reading it as empty would refill every budget.
func decodeRerunLedger(raw string) (*rerunLedger, error) {
	l := &rerunLedger{}
	if raw != "" {
		if err := json.Unmarshal([]byte(raw), l); err != nil {
			return nil, err
		}
	}
	if l.Reruns == nil {
		l.Reruns = map[string]*rerunRecord{}
	}
	if l.Failures == nil {
		l.Failures = map[string]*failureRecord{}
	}
	if l.MemoryFloors == nil {
		l.MemoryFloors = map[string]*memoryFloor{}
	}
	if l.Pending == nil {
		l.Pending = map[string]*pendingRerun{}
	}
	if l.Abandoned == nil {
		l.Abandoned = map[string]*abandonedWait{}
	}
	if l.Unstarted == nil {
		l.Unstarted = map[string]*unstartedWorker{}
	}
	return l, nil
}

// pruneRerunLedger drops every entry whose expiresAt has passed, in the maps this
// version knows and in any it does not: every entry of every map carries its own
// expiresAt so that any version can age any map.
func pruneRerunLedger(l *rerunLedger, now time.Time) {
	for runID, r := range l.Reruns {
		if r == nil || r.ExpiresAt.Before(now) {
			delete(l.Reruns, runID)
		}
	}
	for key, f := range l.Failures {
		if f == nil || f.ExpiresAt.Before(now) {
			delete(l.Failures, key)
		}
	}
	for key, m := range l.MemoryFloors {
		if m == nil || m.ExpiresAt.Before(now) {
			delete(l.MemoryFloors, key)
		}
	}
	for key, r := range l.Pending {
		if r == nil || r.ExpiresAt.Before(now) {
			delete(l.Pending, key)
		}
	}
	for runID, a := range l.Abandoned {
		if a == nil || a.ExpiresAt.Before(now) {
			delete(l.Abandoned, runID)
		}
	}
	for runner, u := range l.Unstarted {
		if u == nil || u.ExpiresAt.Before(now) {
			delete(l.Unstarted, runner)
		}
	}
	for name, raw := range l.extra {
		l.extra[name] = pruneUnknownMap(raw, now)
	}
}

// pruneUnknownMap ages a map this version does not understand. A value that is not an
// object of objects is returned unchanged, and so is an entry with no readable
// expiresAt: dropping what cannot be dated could erase a newer version's state.
func pruneUnknownMap(raw json.RawMessage, now time.Time) json.RawMessage {
	var entries map[string]json.RawMessage
	if err := json.Unmarshal(raw, &entries); err != nil {
		return raw
	}
	pruned := false
	for k, v := range entries {
		var dated struct {
			ExpiresAt *time.Time `json:"expiresAt"`
		}
		if json.Unmarshal(v, &dated) != nil || dated.ExpiresAt == nil {
			continue
		}
		if dated.ExpiresAt.Before(now) {
			delete(entries, k)
			pruned = true
		}
	}
	if !pruned {
		return raw
	}
	b, err := json.Marshal(entries)
	if err != nil {
		return raw
	}
	return b
}

// rerunDisruption names one disruption to the scale-set budget.
type rerunDisruption struct {
	// key is stable across a restart and across replicas: the worker pod's name.
	key string
	// job is the disrupted job's display name, "" where the pod did not record one.
	job string
	// failedAttempt is the run attempt the job failed in. Zero means unknown, and the
	// recovery reads the run to learn it before reserving.
	failedAttempt int
	// assignedAt is when the job's worker was provisioned, zero where that is not known.
	// An attempt that started after it is not the one the job failed in.
	assignedAt time.Time
	// placed reports a worker that was bound to a node when it was lost, so an idle one of
	// its set could take its job. Only the abandoned arm reads it.
	placed bool
	// runner is the GitHub runner that took the job, "" where no start was recorded.
	runner string
	// workerRunner is the runner registered for the worker, whether or not it started the
	// job, "" where the pod names none. Only a parked re-run reads it.
	workerRunner string
	// scope is what the re-run covers, rerunScopeFailedJobs where it is "". The reservation
	// widens a rerunScopeJob that another disruption's re-run of the attempt rules out.
	scope string
	// with is the other workers a parked release found standing, whose jobs a re-run of
	// rerunScopeFailedJobs takes too.
	with []killedWorker
	// onReserved, where set, runs once the disruption holds a slot: a fresh
	// reservation, or a merge into one this attempt already holds.
	onReserved func()
	// onRerun, where set, is told the re-run's scope as its calls start.
	onRerun func(scope string)
	// onJobStarted, where set, is told the attempt GitHub started for an accepted
	// single-job re-run, and the job's display name.
	onJobStarted func(attempt int, job string)
	// exhausted, where set, is the Event a spent budget ends d with.
	exhausted string
	// onRefused, where set, ends the recovery on the first call GitHub refuses as already
	// running, instead of the loop waiting the run out.
	onRefused func()
	// park defers the re-run until the run concludes: the reservation records it in
	// the ledger's pending map in the same write, and the recovery returns once the slot
	// is held instead of re-running (pending_rerun.go).
	park bool
	// needs is an abandoned worker's placementRequests, nil where unknown: its run's
	// wait is released only by a worker placed with at least as much.
	needs corev1.ResourceList
}

// Reservation outcomes, in the order reserveScaleSetRerun tests them.
type rerunReservation int

const (
	// rerunResumed: the disruption already holds a reservation, from before a restart
	// or on another replica, and re-uses it.
	rerunResumed rerunReservation = iota
	// rerunMerged: a re-run already reserved for the attempt the job failed in covers
	// it, so no slot is spent and no second re-run is made.
	rerunMerged
	// rerunRefused: the budget is spent.
	rerunRefused
	// rerunReserved: a slot was taken.
	rerunReserved
)

// reserveScaleSetRerun takes the run's budget decision for one disruption, under the
// ledger's compare-and-swap. It returns the outcome and, for a resumed or reserved one,
// the 1-based number of GAG's re-run of the run it belongs to. A non-nil error means no
// decision was recorded, and the caller withholds the re-run. A non-nil park is recorded
// in the same write where the disruption holds a slot.
//
// Where d re-runs one job, the attempt it resumes or merges into is narrowed to that job,
// so a job it no longer covers reserves its own slot when its turn comes. d.scope is set
// to rerunScopeFailedJobs instead where a disruption that is not a parked re-run holds the
// attempt too: that one re-runs every failed job of it anyway.
func (p *Provisioner) reserveScaleSetRerun(ctx context.Context, target Target, runID string, d *rerunDisruption, cause string, maxRetries int, park *pendingRerun) (rerunReservation, int, error) {
	var (
		outcome rerunReservation
		number  int
	)
	want := cmp.Or(d.scope, rerunScopeFailedJobs)
	decide := func(l *rerunLedger, now time.Time) bool {
		d.scope = want
		r := l.Reruns[runID]
		if r == nil {
			r = &rerunRecord{}
			l.Reruns[runID] = r
		}
		if r.Attempts == nil {
			r.Attempts = map[string]*rerunAttempt{}
		}
		attemptKey := strconv.Itoa(d.failedAttempt)

		for from, a := range r.Attempts {
			if a != nil && slices.Contains(a.Disruptions, d.key) {
				outcome, number = rerunResumed, r.Count
				changed := a.narrow(l, runID, d)
				changed = r.advance(from, d) || changed
				if r.Attempts[attemptKey] == a {
					changed = a.cover(d) || changed
				}
				return changed
			}
		}
		a := r.Attempts[attemptKey]
		if a != nil && (a.Scope == rerunScopeFailedJobs || (d.job != "" && slices.Contains(a.Jobs, d.job))) {
			outcome = rerunMerged
			if !a.narrow(l, runID, d) {
				a.add(d)
				a.cover(d)
			}
			r.ExpiresAt = now.Add(rerunRecordTTL)
			return true
		}
		if r.Count >= maxRetries {
			outcome = rerunRefused
			return false
		}
		r.Count++
		if a == nil {
			a = &rerunAttempt{Scope: d.scope, Cause: cause}
			r.Attempts[attemptKey] = a
		}
		// An attempt that already holds a single-job re-run keeps it, so that one still
		// resumes. A re-run of every failed job covers both; a parked one decides later.
		if d.scope == rerunScopeFailedJobs && park == nil {
			a.Scope = rerunScopeFailedJobs
		}
		a.add(d)
		a.cover(d)
		r.ExpiresAt = now.Add(rerunRecordTTL)
		outcome, number = rerunReserved, r.Count
		return true
	}
	err := p.updateRerunLedger(ctx, target, func(l *rerunLedger, now time.Time) bool {
		changed := decide(l, now)
		if park != nil && outcome != rerunRefused {
			changed = parkRerun(l, now, *park) || changed
		}
		return changed
	})
	return outcome, number, err
}

// add records d in a, up to maxMergedPerAttempt.
func (a *rerunAttempt) add(d *rerunDisruption) {
	if len(a.Disruptions) < maxMergedPerAttempt && !slices.Contains(a.Disruptions, d.key) {
		a.Disruptions = append(a.Disruptions, d.key)
	}
	if d.job != "" && len(a.Jobs) < maxMergedPerAttempt && !slices.Contains(a.Jobs, d.job) {
		a.Jobs = append(a.Jobs, d.job)
	}
}

// narrow records that a's re-run covers d's job alone, where d re-runs one job and every
// disruption a holds is a parked re-run of runID. Otherwise it sets d to a's scope where
// that is the wider one. It reports whether it changed a.
func (a *rerunAttempt) narrow(l *rerunLedger, runID string, d *rerunDisruption) bool {
	if d.scope != rerunScopeJob || a.Scope != rerunScopeFailedJobs {
		return false
	}
	parked := map[string]bool{d.key: true}
	for _, e := range l.Pending {
		if e != nil && e.RunID == runID {
			for _, w := range e.Workers {
				parked[w.Disruption] = true
			}
			if e.StartedAttempt > 0 {
				parked[e.siblingsKey()] = true
			}
		}
	}
	full := len(a.Disruptions) >= maxMergedPerAttempt
	if full || slices.ContainsFunc(a.Disruptions, func(key string) bool { return !parked[key] }) {
		d.scope = rerunScopeFailedJobs
		return false
	}
	a.Scope, a.Disruptions, a.Jobs = rerunScopeJob, []string{d.key}, nil
	if d.job != "" {
		a.Jobs = []string{d.job}
	}
	return true
}

// cover records the jobs d's release re-runs beside its own, which a is missing where a
// single-job release GitHub refused narrowed it, or the run's records moved on without
// them. It reports whether it changed a.
func (a *rerunAttempt) cover(d *rerunDisruption) bool {
	if d.scope != rerunScopeFailedJobs || len(d.with) == 0 {
		return false
	}
	scope, size := a.Scope, len(a.Disruptions)+len(a.Jobs)
	a.Scope = rerunScopeFailedJobs
	for _, w := range d.with {
		a.add(&rerunDisruption{key: w.Disruption, job: w.Job})
	}
	return a.Scope != scope || len(a.Disruptions)+len(a.Jobs) != size
}

// advance moves the single-job re-run at from, d's alone, to the later attempt d's job
// stands failed in, so the attempt that re-runs it is paired with the re-run. It reports
// whether it moved.
func (r *rerunRecord) advance(from string, d *rerunDisruption) bool {
	a, to := r.Attempts[from], strconv.Itoa(d.failedAttempt)
	n, err := strconv.Atoi(from)
	if err != nil || n >= d.failedAttempt || r.Attempts[to] != nil ||
		a.Scope != rerunScopeJob || len(a.Disruptions) != 1 {
		return false
	}
	delete(r.Attempts, from)
	r.Attempts[to] = a
	return true
}

// recordSelfCancel records that GAG is about to force-cancel attempt of runID, so the
// cancelled conclusion it produces is not read as a user's cancel (replacing an
// exemption for the abandoned arm).
func (p *Provisioner) recordSelfCancel(ctx context.Context, target Target, runID string, attempt int) error {
	return p.updateRerunLedger(ctx, target, func(l *rerunLedger, now time.Time) bool {
		r := l.Reruns[runID]
		if r == nil {
			r = &rerunRecord{}
			l.Reruns[runID] = r
		}
		r.SelfCancelledAttempt = attempt
		r.ExpiresAt = now.Add(rerunRecordTTL)
		return true
	})
}

// settleSelfCancel records what GitHub answered the force-cancel of a's attempt of runID.
// Accepted, it stores the jobs that were cancelled before it, which are then known not to be
// GAG's; a second force-cancel of the attempt keeps the first's, since its own list may hold
// what the first ended. Refused, it puts back the attempt the ledger held before, so a
// later cancel of this one is not read as GAG's.
func (p *Provisioner) settleSelfCancel(ctx context.Context, target Target, runID string, a abandonedAttempt, accepted bool) error {
	return p.updateRerunLedger(ctx, target, func(l *rerunLedger, now time.Time) bool {
		r := l.Reruns[runID]
		if !accepted {
			if r == nil || r.SelfCancelledAttempt != a.run.attempt || r.CancelledBeforeAttempt == a.run.attempt {
				return false
			}
			r.SelfCancelledAttempt = a.earlier
			return a.earlier != a.run.attempt
		}
		if r == nil {
			r = &rerunRecord{}
			l.Reruns[runID] = r
		}
		r.SelfCancelledAttempt = a.run.attempt
		r.ExpiresAt = now.Add(rerunRecordTTL)
		if names := cancelledNames(a.jobs); r.CancelledBeforeAttempt != a.run.attempt && len(a.jobs) > 0 && len(names) <= maxMergedPerAttempt {
			r.CancelledBefore, r.CancelledBeforeAttempt = names, a.run.attempt
		}
		return true
	})
}

// selfCancelledAttempt returns the run attempt GAG last force-cancelled for runID, or 0
// where it recorded none or the ledger cannot be read. Zero reads every cancel as a
// user's, which withholds the re-run: the safe direction.
func (p *Provisioner) selfCancelledAttempt(ctx context.Context, target Target, runID string) int {
	l, _, err := p.readRerunLedger(ctx, target)
	if err != nil {
		return 0
	}
	if r := l.Reruns[runID]; r != nil && !r.ExpiresAt.Before(p.nowFn()) {
		return r.SelfCancelledAttempt
	}
	return 0
}

// readRerunLedger reads target's ledger through the uncached reader: the AGC runs no
// ConfigMap informer, and a cached copy would predate a rival replica's write. A
// missing ConfigMap reads as an empty ledger and an empty object to create.
func (p *Provisioner) readRerunLedger(ctx context.Context, target Target) (*rerunLedger, *corev1.ConfigMap, error) {
	key := target.Key()
	cmKey := types.NamespacedName{Namespace: key.Namespace, Name: scaleSetRerunLedgerConfigMapName(key.Name)}
	reader := client.Reader(p.Client)
	if p.APIReader != nil {
		reader = p.APIReader
	}
	var cm corev1.ConfigMap
	err := reader.Get(ctx, cmKey, &cm)
	switch {
	case apierrors.IsNotFound(err):
		cm = corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{
			Namespace:       cmKey.Namespace,
			Name:            cmKey.Name,
			Labels:          target.PodOwnerLabels(),
			OwnerReferences: []metav1.OwnerReference{target.OwnerRef()},
		}}
	case err != nil:
		return nil, nil, fmt.Errorf("provisioner: get failure-ledger ConfigMap %s: %w", cmKey.Name, err)
	}
	l, err := decodeRerunLedger(cm.Data[rerunLedgerDataKey])
	if err != nil {
		return nil, nil, fmt.Errorf("provisioner: failure-ledger ConfigMap %s holds unparseable state "+
			"(deleting it resets every run's re-run budget): %w", cmKey.Name, err)
	}
	p.failureIndex.note(key, l)
	return l, &cm, nil
}

// updateRerunLedger applies mutate to target's ledger under a compare-and-swap,
// re-reading and re-applying on a conflict. mutate reports whether it changed anything;
// one that did not costs no write. The ledger is pruned on every write, the only
// cadence available, and a write is refused rather than made when this AGC may not
// write the ledger or the result would pass the size cap. An update cut off by ctx or by
// its own timeout returns errLedgerTimedOut.
func (p *Provisioner) updateRerunLedger(ctx context.Context, target Target, mutate func(l *rerunLedger, now time.Time) bool) (err error) {
	if p.Client == nil {
		return errors.New("provisioner: no Kubernetes client to write the failure ledger with")
	}
	p.ledgerMu.Lock()
	defer p.ledgerMu.Unlock()
	ctx, cancel := p.boundLedgerWrite(ctx)
	defer cancel()
	defer func() { markLedgerTimeout(ctx, &err) }()

	// Retries are not counted: a replica writing a drain's worth of reservations back to
	// back wins a round per write, which outlasts any fixed count. The loop ends when those
	// writes stop, or when ctx does.
	for {
		if err := ctx.Err(); err != nil {
			return fmt.Errorf("provisioner: write failure ledger: %w", err)
		}
		l, cm, err := p.readRerunLedger(ctx, target)
		if err != nil {
			return err
		}
		now := p.nowFn().UTC()
		pruneRerunLedger(l, now)
		if !mutate(l, now) {
			return nil
		}
		if l.MinWriterVersion > rerunLedgerVersion {
			return fmt.Errorf("provisioner: failure-ledger ConfigMap %s requires writer version %d, this AGC writes %d: %w",
				cm.Name, l.MinWriterVersion, rerunLedgerVersion, errRerunLedgerReadOnly)
		}
		l.Version = max(l.Version, rerunLedgerVersion)
		l.MinWriterVersion = max(l.MinWriterVersion, rerunLedgerMinWriterVersion)

		data, err := json.Marshal(l)
		for err == nil && len(data) > failureRecordsCeiling && (evictOldestFailure(l) || evictOldestMemoryFloors(l, len(data)-failureRecordsCeiling)) {
			data, err = json.Marshal(l)
		}
		if err != nil {
			return fmt.Errorf("provisioner: encode failure ledger %s: %w", cm.Name, err)
		}
		if len(data) > rerunLedgerMaxBytes {
			return fmt.Errorf("provisioner: failure-ledger ConfigMap %s would hold %d bytes, past its %d-byte cap: %w",
				cm.Name, len(data), rerunLedgerMaxBytes, errRerunLedgerFull)
		}
		if cm.Data == nil {
			cm.Data = map[string]string{}
		}
		cm.Data[rerunLedgerDataKey] = string(data)

		if cm.ResourceVersion == "" {
			err = p.Client.Create(ctx, cm)
		} else {
			// Update carries the read's resourceVersion, so a rival write in between
			// fails this one and is re-read below.
			err = p.Client.Update(ctx, cm)
		}
		switch {
		case err == nil:
			p.failureIndex.note(target.Key(), l)
			return nil
		case apierrors.IsConflict(err) || apierrors.IsAlreadyExists(err):
		default:
			return fmt.Errorf("provisioner: write failure ledger %s: %w", cm.Name, err)
		}
	}
}
