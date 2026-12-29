package controller

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/url"
	"sort"
	"sync"
	"time"

	"github.com/actions-gateway/github-actions-gateway/agc/internal/provisioner"
	"github.com/actions-gateway/github-actions-gateway/agc/internal/scalesetlistener"
	"github.com/actions-gateway/github-actions-gateway/api/v2"
	"github.com/actions-gateway/github-actions-gateway/githubapp"
	"github.com/actions-gateway/github-actions-gateway/scaleset"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// The ScaleSet acquisition tier. A RunnerSet with
// spec.acquisitionProtocol == ScaleSet is driven by one scalesetlistener.Listener —
// a single message-queue session per scale set that provisions one worker pod per
// assigned job (scalesetlistener.Listener docs) — instead of the classic
// pool/multiplexer many-acquirers path. This file holds the reconciler branch, the
// per-set listener lifecycle, and the scaleset.Client factory; the classic path is
// separate and not the default — the field defaults to ScaleSet, and Classic is a
// deprecated explicit opt-in.

// defaultScaleSetMaxCapacity is the X-ScaleSetMaxCapacity a ScaleSet set advertises
// when it declares neither maxWorkers nor priorityTiers — the total number of jobs
// GitHub may keep assigned-but-unfinished for the set at once. It matches the
// maxListeners default (10) so an operator who sets nothing gets the same concurrency
// ceiling the classic path would have given them. Declaring maxWorkers/priorityTiers
// overrides it (the plan's "concurrency governed by maxWorkers/priorityTiers"): the
// advertised capacity is then the tier ceiling, so GitHub caps totalAssignedJobs there
// and the provisioner backstops per pod (§3 Reworked).
const defaultScaleSetMaxCapacity = 10

// scaleSetSessionRetry is how long the reconciler waits before re-attempting a listener
// start that found the scale set's single session still held by a predecessor. Sized
// against what it is waiting for — the outgoing listener's bounded exit teardown — and
// deliberately flat: the wait ends at a moment nothing here can observe, so a ladder
// would keep growing past it and leave the set idle with the session already free.
const scaleSetSessionRetry = 2 * time.Second

// scaleSetSessionHeld reports whether err is the 409 CreateSession answers while another
// session exists for the scale set. One session per scale set is a protocol invariant,
// so an overlapping AGC — every rolling update — meets this on the way up.
// errReconcilerStopped is returned by a listener start path asked to run after the
// shutdown drain. It is not a fault: the reconcile simply has nothing left to do, so
// callers exit quietly rather than surfacing a condition or taking backoff on a
// process that is going away.
var errReconcilerStopped = errors.New("reconciler has drained its listeners")

func scaleSetSessionHeld(err error) bool {
	var conflict *scaleset.SessionConflictError
	return errors.As(err, &conflict)
}

// scaleSetStatusSink adapts the reconciler's condition/event channels to the
// scalesetlistener's owner-bound sinks: the RunnerSet identity is closed over
// here, mirroring how ScaleSetMetrics.RecorderFor binds the metrics recorder. The
// underlying channel sends are non-blocking (channelConditionUpdater /
// channelEventRecorder drop on a full channel), as the listener requires.
type scaleSetStatusSink struct {
	key  types.NamespacedName
	cond *channelConditionUpdater
	ev   *channelEventRecorder
}

func (s *scaleSetStatusSink) SetCondition(cond metav1.Condition) {
	s.cond.SetCondition(s.key.Namespace, s.key.Name, cond)
}

func (s *scaleSetStatusSink) Event(eventtype, reason, action, note string) {
	s.ev.Event(s.key.Namespace, s.key.Name, eventtype, reason, action, note)
}

// scaleSetListenerHandle owns a running scale-set listener and the means to stop it:
// cancel tears down the poll loop (which deletes the session on the way out), and done
// closes when the loop has fully exited so teardown can wait for it (no goroutine leak).
type scaleSetListenerHandle struct {
	listener *scalesetlistener.Listener
	// client is the set's scale-set protocol client, kept so the reaper can deregister
	// a reaped worker's runner record through it — the reaper runs outside the
	// listener and has no other route to GitHub.
	client *scaleset.Client
	// scaleSetName is the name this listener registered and sessions on, the first
	// runnerLabel when it started. A later reconcile compares it with the spec, and the
	// reaper deregisters only runner names minted under it.
	scaleSetName string
	cancel       context.CancelFunc
	done         <-chan struct{}
	// runnerGroup is the GitHub runner group this listener registered its scale set
	// into, kept so a later reconcile can tell that the declared group changed. The
	// group is read once, at registration, so without this a live listener holds the
	// old boundary until the AGC restarts.
	runnerGroup string
	// capacity carries the most recent advertisement from the listener's poll loop to
	// the reconcile that publishes it on status. It hangs off the handle so it
	// is freed with the listener it belongs to, by the delete this map already does on
	// stop; a map of its own would need its own teardown and could outlive the set.
	capacity *capacityRecord
}

// capacityRecord is the one-value handoff from a listener's poll loop, which computes
// the capacity advertisement, to the reconcile goroutine, which writes it to status.
// The two run concurrently and at different cadences, so the value is guarded and only
// ever the latest one is kept: status reports the set's current intake, not a history.
//
// The zero value is ready to use and reports ok=false until the first poll, which is
// what keeps status.advertisedCapacity nil rather than a fabricated zero on a listener
// that has started but not yet polled.
type capacityRecord struct {
	mu   sync.Mutex
	adv  provisioner.CapacityAdvertisement
	seen bool
}

// record stores the advertisement this poll produced, replacing any earlier one, and
// reports whether it changed what status would publish — the first advertisement of
// all, or a different Total or Withheld set. Ceiling is deliberately not compared: it
// is not on status, so a poll that moved only the ceiling has nothing to republish.
//
// The caller uses the verdict to wake the reconciler, so status follows a capacity
// change instead of waiting for the next natural reconcile.
func (c *capacityRecord) record(adv provisioner.CapacityAdvertisement) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	changed := !c.seen || c.adv.Total != adv.Total || !maps.Equal(c.adv.Withheld, adv.Withheld)
	c.adv, c.seen = adv, true
	return changed
}

// last returns the most recent advertisement and whether one has been made at all. A
// nil receiver reports ok=false, so a caller holding a handle from before this field
// existed (or a test building one by hand) reads "not yet advertised" rather than
// panicking.
func (c *capacityRecord) last() (provisioner.CapacityAdvertisement, bool) {
	if c == nil {
		return provisioner.CapacityAdvertisement{}, false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.adv, c.seen
}

// mintingClient is a running listener's client and the scale set it mints runners on.
type mintingClient struct {
	client       *scaleset.Client
	scaleSetName string
}

// mintingClientFor returns the client whose scale set minted runnerName, or nil.
func mintingClientFor(clients []mintingClient, runnerName string) *scaleset.Client {
	for _, c := range clients {
		if scalesetlistener.MintedBy(c.scaleSetName, runnerName) {
			return c.client
		}
	}
	return nil
}

// scaleSetClientsFor returns the client of every listener running for key, the draining
// ones included. The reaper runs before the listener is ensured on any given reconcile, so
// none is ordinary on the first pass for a set: the records a reap could not deregister
// then are collected by the next listener start's sweep.
func (r *RunnerSetReconciler) scaleSetClientsFor(key types.NamespacedName) []mintingClient {
	var out []mintingClient
	r.scaleSetListenersMu.Lock()
	if h, ok := r.scaleSetListeners[key]; ok {
		out = append(out, mintingClient{h.client, h.scaleSetName})
	}
	r.scaleSetListenersMu.Unlock()
	r.drainsMu.Lock()
	defer r.drainsMu.Unlock()
	for id, d := range r.drains {
		if id.set == key && d.handle != nil {
			out = append(out, mintingClient{d.handle.client, d.handle.scaleSetName})
		}
	}
	return out
}

// scaleSetListenerRegistration returns the scale-set name and runner group the
// listener running for key registered, and whether a listener is running at all. The
// empty group is a meaningful value (GitHub's default group), hence the third result.
func (r *RunnerSetReconciler) scaleSetListenerRegistration(key types.NamespacedName) (name, group string, ok bool) {
	r.scaleSetListenersMu.Lock()
	defer r.scaleSetListenersMu.Unlock()
	if h, ok := r.scaleSetListeners[key]; ok {
		return h.scaleSetName, h.runnerGroup, true
	}
	return "", "", false
}

// reconcileScaleSetListener drives a ScaleSet-protocol RunnerSet: it ensures exactly
// one listener session is running for the set (idempotent across reconciles — one
// session per scale set, §2.2) and publishes its accounting on status. It is entered
// only after references have resolved and worker pods have been reaped, so it receives
// the reap result and pod counts to fold into the requeue and status like the classic
// path does. It never touches the classic pool/multiplexer.
func (r *RunnerSetReconciler) reconcileScaleSetListener(ctx context.Context, log *slog.Logger, rs *v2.RunnerSet, refs *resolvedRefs, reapAfter time.Duration, podCounts workerPodCounts, observed observedRunner) (ctrl.Result, error) {
	key := types.NamespacedName{Namespace: rs.Namespace, Name: rs.Name}

	handle, err := r.ensureScaleSetListener(ctx, log, key, rs, refs)
	if errors.Is(err, errReconcilerStopped) || errors.Is(err, errScaleSetRecordOutdated) {
		return ctrl.Result{}, nil
	}
	if scaleSetSessionHeld(err) {
		// A predecessor still holds the scale set's single session, the ordinary shape of a
		// rollout. Requeue, not an error: the work queue's backoff ceiling far outlasts the
		// teardown being waited on. Status is left alone: the set does have an active
		// session, so NoActiveSessions would flap Ready=False through every rollout.
		r.stopScaleSetListener(key)
		if _, derr := r.reconcileDrains(ctx, log, rs, refs.gateway); derr != nil {
			log.Warn("could not release a scale set this RunnerSet gave up; will retry", "error", derr)
		}
		log.Info("scale-set session still held by a predecessor; retrying shortly", "err", err)
		return ctrl.Result{RequeueAfter: scaleSetSessionRetry}, nil
	}
	if err != nil {
		// The session could not be opened (auth/registration error). Stop acquiring,
		// surface it, and requeue — the referent watches or the next resync retry it.
		//
		// A declared runner group that GitHub does not have gets its own reason: it is
		// operator misconfiguration of an isolation boundary, not a credential or
		// registration fault, and the set stays unregistered until it is fixed.
		reason := v2.ReasonNoActiveSessions
		if errors.Is(err, scalesetlistener.ErrRunnerGroupNotFound) {
			reason = v2.ReasonRunnerGroupNotFound
		}
		r.stopScaleSetListener(key)
		r.recordEvent(rs, corev1.EventTypeWarning, "ScaleSetListenerStartFailed", "StartScaleSetListener",
			"failed to start scale-set listener: %v", err)
		r.setReadyCondition(rs, false, reason,
			fmt.Sprintf("scale-set listener failed to start: %v", err))
		rs.Status.ActiveSessions = 0
		rs.Status.ActiveJobs = podCounts.active
		rs.Status.PendingJobs = podCounts.pending
		clearAdvertisedCapacity(rs)
		if _, derr := r.reconcileDrains(ctx, log, rs, refs.gateway); derr != nil {
			log.Warn("could not release a scale set this RunnerSet gave up; will retry", "error", derr)
		}
		r.applyScaleSetRetiringCondition(rs)
		rs.Status.ObservedGeneration = rs.Generation
		if uerr := r.Status().Update(ctx, rs); uerr != nil && !apierrors.IsConflict(uerr) {
			return ctrl.Result{}, uerr
		}
		return ctrl.Result{}, err
	}

	// The listener is running: one session per scale set. Publish its accounting.
	st := handle.listener.Status()
	// The id, an entry removed by hand, and any lapsed one. A failure keeps the listener,
	// whose name is already recorded, and is returned once status is published.
	var recordErr error
	if !r.scaleSetRecordsCurrent(ctx, rs, refs.gateway, true, int64(st.ScaleSetID)) {
		recordErr = r.recordScaleSets(ctx, log, rs, refs.gateway, true, int64(st.ScaleSetID))
		if errors.Is(recordErr, errScaleSetRecordOutdated) {
			recordErr = nil
		}
	}
	drainNext, drainErr := r.reconcileDrains(ctx, log, rs, refs.gateway)
	lapse := soonest(r.applyScaleSetRetiringCondition(rs), drainNext)
	rs.Status.ActiveSessions = 1
	rs.Status.ActiveJobs = podCounts.active
	rs.Status.PendingJobs = podCounts.pending
	applyAdvertisedCapacity(rs, handle.capacity)
	applyObservedRunnerVersion(rs, observed)
	rs.Status.ObservedGeneration = rs.Generation
	r.setReadyCondition(rs, true, v2.ReasonListenerActive,
		fmt.Sprintf("references resolved (template via %s); scale-set listener active (scaleSetID %d, %d job(s) assigned)",
			refs.templateSource, st.ScaleSetID, st.AssignedJobs))

	r.applyRunnerLabelsCondition(rs, st.RegisteredLabels)

	// Worker-capacity conditions, identical to the classic path: the
	// ScaleSet tier provisions the same worker pods (one per assigned job), so a
	// namespace-quota, scheduling, or image-pull stall must surface here too rather
	// than hiding behind rising pendingJobs with Ready=True. capacityRequeue carries
	// the same two deadlines the classic call site describes.
	capacityRequeue := r.applyWorkerCapacityConditions(ctx, rs, refs.template, refs.gateway)

	if err := r.Status().Update(ctx, rs); err != nil && !apierrors.IsConflict(err) {
		return ctrl.Result{}, err
	}
	if recordErr != nil {
		return ctrl.Result{}, fmt.Errorf("record scale set: %w", recordErr)
	}
	if drainErr != nil {
		return ctrl.Result{}, drainErr
	}
	return ctrl.Result{RequeueAfter: soonest(soonest(max(reapAfter, 0), capacityRequeue), lapse)}, nil
}

// ensureScaleSetListener returns the running listener for key, starting one if none is
// running. Starting opens the session synchronously (so an auth/registration failure
// surfaces here rather than in a background goroutine); the poll loop then runs under a
// context derived from the manager-scoped reconcile ctx, so it lives until the set is
// deleted (stopScaleSetListener) or the manager shuts down (ctx cancel) — mirroring the
// classic multiplexer's lifecycle.
func (r *RunnerSetReconciler) ensureScaleSetListener(ctx context.Context, log *slog.Logger, key types.NamespacedName, rs *v2.RunnerSet, refs *resolvedRefs) (*scaleSetListenerHandle, error) {
	// The drain has run: this process deletes no more sessions, so it must open no
	// more. Without this a reconcile queued before shutdown opens
	// the scale set's single session on its way out, and since GitHub holds a session
	// until its owner deletes it, the successor AGC can never open its own.
	if r.stopped.Load() {
		return nil, errReconcilerStopped
	}

	runnerGroup := resolveRunnerGroupName(rs, refs.gateway)
	scaleSetName := scaleSetNameOf(rs)

	// The scale set's name and group are settled at registration, so a change to either
	// needs a fresh listener now, not at the next AGC rollout. Outside the lock: the stop
	// waits for the poll loop to exit.
	if name, group, ok := r.scaleSetListenerRegistration(key); ok && (name != scaleSetName || group != runnerGroup) {
		log.Info("scale-set registration changed; restarting the listener",
			"fromScaleSet", name, "toScaleSet", scaleSetName, "fromGroup", group, "toGroup", runnerGroup)
		r.stopScaleSetListener(key)
	}

	// Recorded before anything is registered: an entry is what keeps the name reserved
	// once the label changes.
	if _, _, running := r.scaleSetListenerRegistration(key); !running {
		if err := r.recordScaleSets(ctx, log, rs, refs.gateway, true, 0); err != nil {
			if errors.Is(err, errScaleSetRecordOutdated) {
				return nil, err
			}
			return nil, fmt.Errorf("record scale set %q before registering it: %w", scaleSetName, err)
		}
	}

	r.scaleSetListenersMu.Lock()
	defer r.scaleSetListenersMu.Unlock()
	if h, ok := r.scaleSetListeners[key]; ok {
		return h, nil
	}

	ssClient, err := r.buildScaleSetClient(rs, refs.gateway)
	if err != nil {
		return nil, fmt.Errorf("build scale-set client: %w", err)
	}

	// The Target seam own-refs the real RunnerSet and re-resolves its template/proxy
	// per job — identical to the classic path, so worker pods GC and egress-proxy
	// wiring carry over unchanged (the App token never reaches the worker; §4 security).
	target := r.provisionerTarget(rs)

	// The first runs-on label names the scale set; the rest are registered on it as
	// additional match targets.
	var extraLabels []string
	if len(rs.Spec.RunnerLabels) > 1 {
		extraLabels = rs.Spec.RunnerLabels[1:]
	}

	// Owner-bound sink for the listener's session-failure conditions and events;
	// the reconciler drains both channels on its next reconcile.
	sink := &scaleSetStatusSink{
		key:  key,
		cond: r.condUpdater(),
		ev:   r.eventRecorder(),
	}

	// Allocated before the listener so its Capacity closure can record into it from
	// the first poll, and stored on the handle below so the reconcile can read it.
	capacity := &capacityRecord{}

	cfg := r.scaleSetListenerConfig(log, rs, ssClient, scaleSetName, target)
	cfg.ExtraLabels = extraLabels
	// The GitHub-side authorization boundary: which repositories may target this set's
	// runners.
	cfg.RunnerGroupName = runnerGroup
	// Per-RunnerSet ConfigMap persisting the concluded-job guards, so a hard-killed AGC
	// does not replay an assignment it concluded but had not yet deleted.
	cfg.Guards = r.scaleSetGuardStore(rs)
	cfg.Capacity = r.scaleSetCapacityFunc(key, target, capacity)
	// Nil ScaleSetMetrics yields a nil recorder, which the listener treats as
	// metrics-disabled.
	cfg.Metrics = r.ScaleSetMetrics.RecorderFor(key.Namespace, key.Name)
	cfg.Conditions, cfg.Events = sink, sink

	l, err := scalesetlistener.New(cfg)
	if err != nil {
		return nil, err
	}

	// Derive the listener's context from the manager-scoped reconcile ctx (which is
	// cancelled on manager shutdown), so a stopped manager tears the loop down; the
	// stored cancel stops it on RunnerSet delete without waiting for shutdown.
	lctx, cancel := context.WithCancel(ctx)
	done, err := l.Start(lctx)
	if err != nil {
		cancel()
		// A refused session still learned the id, and an entry without one can never have
		// its scale set deleted.
		if id := l.Status().ScaleSetID; id != 0 {
			if rerr := r.recordScaleSets(ctx, log, rs, refs.gateway, true, int64(id)); rerr != nil {
				log.Warn("could not record the scale-set id", "scaleSetID", id, "err", rerr)
			}
		}
		return nil, err
	}
	h := &scaleSetListenerHandle{
		listener: l, client: ssClient, scaleSetName: scaleSetName, cancel: cancel, done: done,
		runnerGroup: runnerGroup, capacity: capacity,
	}
	r.scaleSetListeners[key] = h
	return h, nil
}

// scaleSetListenerConfig is what the live and the draining listeners of rs share: how a job
// becomes a worker, and what its start and end do. The caller adds the rest.
func (r *RunnerSetReconciler) scaleSetListenerConfig(log *slog.Logger, rs *v2.RunnerSet, ssClient *scaleset.Client, scaleSetName string, target *runnerSetTarget) scalesetlistener.Config {
	key := client.ObjectKeyFromObject(rs)
	return scalesetlistener.Config{
		Client:       ssClient,
		ScaleSetName: scaleSetName,
		OwnerName:    key.Namespace + "/" + key.Name,
		// Asked before each assigned job's JIT config is minted, so a job the ceiling
		// will reject registers no runner at GitHub. The ceiling verdict is
		// translated into the listener's own vocabulary; every other error travels
		// as-is, and the listener treats it as "provision anyway".
		CheckCapacity: func(ctx context.Context) error {
			return listenerProvisionError(r.Provisioner.CheckScaleSetCapacity(ctx, target))
		},
		// Asked next, so a job whose previous worker pod is still terminating registers
		// no runner on each re-offer.
		CheckWorker: func(ctx context.Context, jobID string) error {
			return listenerProvisionError(r.Provisioner.CheckScaleSetWorkerPod(ctx, target, jobID))
		},
		// Asked last before the mint, so a fork pull request's job on a set that refuses
		// them registers no runner. The policy is re-read per job, so an edit to
		// spec.forkPullRequests applies to the next job without a listener restart.
		CheckSource: func(ctx context.Context, job scalesetlistener.Job) error {
			if r.acceptsForkPullRequests(ctx, key) {
				return nil
			}
			return listenerProvisionError(r.Provisioner.RefuseForkJob(ctx, target, provisioner.ScaleSetJob{
				JobID:      job.JobID,
				Owner:      job.Owner,
				Repository: job.Repository,
				RunID:      job.RunID,
				JobName:    job.JobName,
				EventName:  job.EventName,
			}))
		},
		Provision: func(ctx context.Context, job scalesetlistener.Job) error {
			err := r.Provisioner.ProvisionScaleSetWorker(ctx, target, provisioner.ScaleSetJob{
				JobID:     job.JobID,
				JITConfig: job.JITConfig,
				// The runner record is pre-registered before the pod exists and
				// outlives it, so the name goes onto the pod for the reaper to
				// deregister and the sweep to recognize as claimed.
				RunnerName: job.RunnerName,
				// The assignment message is the only place this tier learns which
				// workflow run a job belongs to, and the listener does not retain it —
				// so it goes onto the worker pod, where eviction recovery reads it back
				// after the pod is gone.
				Owner:      job.Owner,
				Repository: job.Repository,
				RunID:      job.RunID,
				JobName:    job.JobName,
			})
			// The authoritative ceiling check, losing the race the pre-check above
			// could not close: same translation, so the job is re-offered rather than
			// redelivered.
			return listenerProvisionError(err)
		},
		// Keyed by the runner that held the job, which need not be the one minted for it.
		Cleanup: func(ctx context.Context, jobID, runnerName string) error {
			return r.Provisioner.CleanupScaleSetJob(ctx, target, jobID, runnerName)
		},
		// The start names the run the runner is serving, which need not be the one its
		// worker was created for, so it replaces the pod's run identity.
		Started: func(ctx context.Context, job scalesetlistener.Job) error {
			return r.Provisioner.MarkScaleSetJobStarted(ctx, target, provisioner.ScaleSetJob{
				JobID:      job.JobID,
				RunnerName: job.RunnerName,
				Owner:      job.Owner,
				Repository: job.Repository,
				RunID:      job.RunID,
				JobName:    job.JobName,
			})
		},
		// Flaky-job detection: a failure is recorded, and a later attempt paired with it.
		Completed: func(ctx context.Context, job scalesetlistener.Job, result string) error {
			_, err := r.Provisioner.RecordScaleSetJobCompleted(ctx, target, provisioner.ScaleSetJob{
				JobID:       job.JobID,
				RunnerName:  job.RunnerName,
				Owner:       job.Owner,
				Repository:  job.Repository,
				RunID:       job.RunID,
				JobName:     job.JobName,
				EventName:   job.EventName,
				WorkflowRef: job.WorkflowRef,
			}, result)
			return err
		},
		// The shared cross-tier poll-error counter, which is the classic tier's series
		// rather than this tier's own: a namespace-bound recorder over
		// actions_gateway_message_poll_errors_total, so poll health stays rate-able on
		// the same query after classic is removed.
		PollErrors: r.Metrics.PollErrors(key.Namespace),
		// The sweep's safety check: which runner records a live worker pod is relying
		// on, so a record whose worker has not started yet — offline, and otherwise
		// indistinguishable from a stale one — is never collected.
		ClaimedRunnerNames: func(ctx context.Context) (map[string]struct{}, error) {
			return r.claimedRunnerNames(ctx, key)
		},
		Liveness: r.Liveness,
		Log:      log,
	}
}

// acceptsForkPullRequests reports whether the live RunnerSet sets spec.forkPullRequests
// to Accept. An unreadable set reads as Refuse, the secure default.
func (r *RunnerSetReconciler) acceptsForkPullRequests(ctx context.Context, key types.NamespacedName) bool {
	rs := &v2.RunnerSet{}
	if err := r.Get(ctx, key, rs); err != nil {
		return false
	}
	return rs.Spec.ForkPullRequests == v2.ForkPullRequestsAccept
}

// resolveRunnerGroupName returns the GitHub runner group a set's scale set belongs in:
// the set's own spec.runnerGroup, else its gateway's defaultRunnerGroup, else empty
// (GitHub's default group). Mirrors the templateRef/proxyRef inheritance chain (§H.4)
// so a tenant declares its GitHub-side boundary once, on the gateway.
func resolveRunnerGroupName(rs *v2.RunnerSet, gw *v2.ActionsGateway) string {
	if rs.Spec.RunnerGroup != "" {
		return rs.Spec.RunnerGroup
	}
	if gw != nil {
		return gw.Spec.DefaultRunnerGroup
	}
	return ""
}

// claimedRunnerNames returns the runner names stamped on this set's worker pods that
// are not already gone — the records the start-up sweep must leave alone.
//
// A pod in ANY phase claims its record, including Pending: that is the whole point, as
// a worker still waiting to be scheduled has an offline record that looks exactly like
// a stale one. Only a pod already being deleted releases its claim, since the reaper is
// deregistering it anyway.
func (r *RunnerSetReconciler) claimedRunnerNames(ctx context.Context, key types.NamespacedName) (map[string]struct{}, error) {
	var pods corev1.PodList
	if err := r.List(ctx, &pods,
		client.InNamespace(key.Namespace),
		client.MatchingLabels{provisioner.LabelRunnerSet: key.Name},
	); err != nil {
		return nil, fmt.Errorf("list worker pods: %w", err)
	}
	claimed := make(map[string]struct{}, len(pods.Items))
	for i := range pods.Items {
		pod := &pods.Items[i]
		if !pod.DeletionTimestamp.IsZero() {
			continue
		}
		if name := pod.Annotations[provisioner.AnnotationRunnerName]; name != "" {
			claimed[name] = struct{}{}
		}
	}
	return claimed, nil
}

// scaleSetCapacityFunc returns the CapacityFunc advertised as X-ScaleSetMaxCapacity:
// this tier's whole admission ladder as one integer per poll. GitHub keeps
// totalAssignedJobs at or below it, so a withheld slot is a job never assigned.
// provisioner.AdvertiseCapacity owns the rungs and their composition, and Admit walks
// the same rungs for the classic tier (TestAdmissionRungParity_* holds the pairing);
// this function supplies the no-ceiling default and publishes the accounting. The
// provisioner's ceilingCheck still backstops per pod, so a stale read never
// over-provisions. Design: docs/design/04-operational-flows.md § The ladder as an
// integer.
func (r *RunnerSetReconciler) scaleSetCapacityFunc(key types.NamespacedName, target *runnerSetTarget, rec *capacityRecord) scalesetlistener.CapacityFunc {
	advertise := r.Provisioner.AdvertiseCapacity(target, defaultScaleSetMaxCapacity)
	// Read once here, in the reconcile goroutine that built this closure, rather than
	// per poll from the listener's: the field is assigned by ensureMaps and the poll
	// loop must not race it. Same capture channelConditionUpdater makes.
	wake := r.wakeCh
	drained := false
	return func(ctx context.Context) int {
		adv := advertise(ctx)
		// Still reported once the last drain has ended, so the gauge returns to zero.
		draining := r.drainAssigned(key, drainKey{})
		if drained = drained || draining > 0; drained {
			adv.Total = withholdForDrains(adv.Total, adv.Withheld, draining)
		}
		r.ScaleSetMetrics.SetAdvertisedCapacity(key.Namespace, key.Name, adv.Total)
		for reason, slots := range adv.Withheld {
			r.ScaleSetMetrics.SetCapacityWithheld(key.Namespace, key.Name, reason, slots)
		}
		// Recorded, not published: status belongs to the reconcile goroutine, and a poll
		// writing it would race every other status write. A change wakes that goroutine,
		// because an idle set requeues after nothing and the record would otherwise sit
		// unread until controller-runtime's 10h default resync.
		if rec.record(adv) {
			wakeReconciler(wake, key.Namespace, key.Name)
		}
		return int(adv.Total)
	}
}

// buildScaleSetClient builds the per-RunnerSet scale-set protocol client. Tests inject
// ScaleSetClientFactory to point it at the scalesettest fake; production derives the
// config URL and API base from the resolved gateway's githubURL and lets the client's
// defaults clone the proxy-patched http.DefaultTransport (so its Actions Service
// traffic routes through the per-tenant egress proxy like the classic path). It is
// built lazily here — well after main() patches http.DefaultTransport — so the default
// transport already carries the proxy CA (the proxy-client init-order rule).
func (r *RunnerSetReconciler) buildScaleSetClient(rs *v2.RunnerSet, gw *v2.ActionsGateway) (*scaleset.Client, error) {
	if r.ScaleSetClientFactory != nil {
		return r.ScaleSetClientFactory(rs, gw)
	}
	// APIBase is stated rather than left empty for the public case: the client's own
	// default is the same value, and passing it explicitly keeps one resolver
	// answering "which GitHub API?" across the AGC and the GMC. GHES also
	// needs the JobAvailable→acquire path, which the client already handles by the
	// one rule (§5a-U8).
	//
	// The fake-GitHub re-point rewrites only the CONFIG URL, and the API base is then
	// derived from the result — so the stub path goes through that same resolver
	// rather than carrying a second copy of the GHES rule.
	configURL := gw.Spec.GitHubURL
	if stubURL, ok := scaleSetStubConfigURL(r.ScaleSetStubBaseURL, configURL); ok {
		configURL = stubURL
	}
	return scaleset.New(scaleset.Config{
		TokenProvider: r.TokenManager,
		ConfigURL:     configURL,
		APIBase:       githubapp.DeriveAPIBaseURL(configURL),
	})
}

// scaleSetStubConfigURL re-points a gateway's config URL at a fake-GitHub stub,
// keeping the org (or owner/repo) path: the client derives the runners REST prefix
// from it and rejects a pathless URL outright.
//
// It applies only to a gateway whose githubURL already names the stub's host:port,
// swapping the https scheme the CRD pattern and webhook require for the plaintext one
// the stub serves. Any other host is left alone, so a gateway pointed at an
// unreachable host still fails to bootstrap where the stub env is set;
// `E2E_AGC_ScaleSetRecovery` depends on that listener staying down.
func scaleSetStubConfigURL(stubBase, githubURL string) (string, bool) {
	if stubBase == "" {
		return "", false
	}
	stub, err := url.Parse(stubBase)
	if err != nil || stub.Host == "" {
		return "", false
	}
	gw, err := url.Parse(githubURL)
	if err != nil || gw.Host != stub.Host {
		return "", false
	}
	return stub.Scheme + "://" + stub.Host + gw.Path, true
}

// stopScaleSetListener cancels and drops the scale-set listener for key, if present,
// waiting for its loop to exit (which deletes the session) so a re-created listener
// replays the queue to a fresh session rather than colliding on a live one. Idempotent.
func (r *RunnerSetReconciler) stopScaleSetListener(key types.NamespacedName) {
	r.scaleSetListenersMu.Lock()
	h, ok := r.scaleSetListeners[key]
	if ok {
		delete(r.scaleSetListeners, key)
	}
	r.scaleSetListenersMu.Unlock()
	if !ok {
		return
	}
	h.cancel()
	<-h.done
}

// applyRunnerLabelsCondition publishes RunnerLabelsIncomplete: whether the scale set at
// GitHub carries every label the RunnerSet declares. registered is what the server
// reported when the listener ensured the set; nil means no observation yet, which is
// not "the server returned no labels", and leaves the condition untouched.
//
// Compared on every reconcile, not once at listener start, and advisory: it never
// gates Ready. Why: docs/design/appendix-h-v2-api-decomposition.md §H.7.
func (r *RunnerSetReconciler) applyRunnerLabelsCondition(rs *v2.RunnerSet, registered []string) {
	if registered == nil {
		return
	}
	have := make(map[string]bool, len(registered))
	for _, l := range registered {
		have[l] = true
	}
	var missing []string
	for _, want := range rs.Spec.RunnerLabels {
		if !have[want] {
			missing = append(missing, want)
		}
	}

	status, reason, msg := metav1.ConditionFalse, v2.ReasonLabelsRegistered,
		fmt.Sprintf("scale set %q carries every declared runnerLabel", scaleSetNameOf(rs))
	if len(missing) > 0 {
		status, reason = metav1.ConditionTrue, v2.ReasonLabelsNotRegistered
		msg = fmt.Sprintf(
			"scale set %q does not carry runnerLabel(s) %v (registered: %v); jobs whose runs-on names them stay queued at GitHub. "+
				"Labels are fixed when the scale set is created and cannot be changed afterwards (the Actions Service accepts a "+
				"labels PATCH and discards it, measured 2026-08-24), and on GitHub Enterprise Server "+
				"below 3.21 the appliance drops all but the name label unless a site admin enables "+
				"DistributedTask.AllowRunnerScaleSetCustomLabels. See docs/operations/troubleshooting.md",
			scaleSetNameOf(rs), missing, registered)
	}

	was := meta.IsStatusConditionTrue(rs.Status.Conditions, v2.ConditionRunnerLabelsIncomplete)
	meta.SetStatusCondition(&rs.Status.Conditions, metav1.Condition{
		Type:               v2.ConditionRunnerLabelsIncomplete,
		Status:             status,
		Reason:             reason,
		Message:            msg,
		ObservedGeneration: rs.Generation,
	})
	if len(missing) > 0 && !was {
		r.recordEvent(rs, corev1.EventTypeWarning, "RunnerLabelsNotRegistered", "EnsureScaleSet", "%s", msg)
	}
}

// scaleSetNameOf is the scale set's name at GitHub: the RunnerSet's first runnerLabel.
func scaleSetNameOf(rs *v2.RunnerSet) string {
	if len(rs.Spec.RunnerLabels) == 0 {
		return ""
	}
	return rs.Spec.RunnerLabels[0]
}

// applyAdvertisedCapacity publishes the listener's most recent capacity advertisement
// on status, so a tenant can read why intake is throttled without Prometheus. Before
// the first poll it leaves both fields at their zero values: an advertisement of 0
// would read as "intake fully withheld", which is why advertisedCapacity is a
// pointer. The reasons are sorted, because the advertisement carries them in a map
// and an unsorted write would produce a status update whenever Go's map iteration
// order changed.
func applyAdvertisedCapacity(rs *v2.RunnerSet, rec *capacityRecord) {
	adv, ok := rec.last()
	if !ok {
		return
	}
	total := adv.Total
	rs.Status.AdvertisedCapacity = &total

	reasons := make([]string, 0, len(adv.Withheld))
	for reason := range adv.Withheld {
		reasons = append(reasons, reason)
	}
	sort.Strings(reasons)

	withheld := make([]v2.WithheldCapacity, 0, len(reasons))
	for _, reason := range reasons {
		withheld = append(withheld, v2.WithheldCapacity{Reason: reason, Slots: adv.Withheld[reason]})
	}
	rs.Status.WithheldCapacity = withheld
}

// clearAdvertisedCapacity drops the published advertisement, for the paths that stop
// (or never start) a listener: an unresolved reference, a failed listener start, and
// gateway teardown. It is the capacity twin of zeroing activeSessions there — a set
// with no session advertises nothing, and leaving the last advertisement behind would
// report withheld slots against intake that no longer exists.
func clearAdvertisedCapacity(rs *v2.RunnerSet) {
	rs.Status.AdvertisedCapacity = nil
	rs.Status.WithheldCapacity = nil
}

// listenerProvisionError translates the provisioner's verdicts that must not be redelivered
// into the scale-set listener's vocabulary, so the job is re-offered on a backoff: a full
// worker ceiling and a previous worker pod still terminating. Every other
// error travels as-is.
func listenerProvisionError(err error) error {
	switch {
	case provisioner.IsCeilingReached(err):
		return fmt.Errorf("%w: %w", scalesetlistener.ErrCapacityUnavailable, err)
	case provisioner.IsWorkerTerminating(err):
		return fmt.Errorf("%w: %w", scalesetlistener.ErrWorkerTerminating, err)
	case provisioner.IsForkJobRefused(err):
		return fmt.Errorf("%w: %w", scalesetlistener.ErrJobRefused, err)
	default:
		return err
	}
}
