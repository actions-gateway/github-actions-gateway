package controller

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strings"

	"github.com/actions-gateway/github-actions-gateway/agc/internal/provisioner"
	"github.com/actions-gateway/github-actions-gateway/agc/internal/scalesetlistener"
	"github.com/actions-gateway/github-actions-gateway/api/apinames"
	"github.com/actions-gateway/github-actions-gateway/api/v2"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// The data keys of a guard ConfigMap, each holding a JSON-encoded
// scalesetlistener.GuardState. The live listener always owns guards.json, the only key an
// older AGC reads, and each draining listener owns one of its own (retiredGuardKey).
const (
	scaleSetGuardDataKey  = "guards.json"
	retiredGuardKeyPrefix = "guards-"
)

// scaleSetGuardConfigMapName derives the name of the ConfigMap persisting a scale-set
// listener's concluded-job guards. Budgeted against the object-name ceiling —
// the name is never a label value.
func scaleSetGuardConfigMapName(runnerSetName string) string {
	return apinames.Join(apinames.MaxObjectName, "scaleset-guards", runnerSetName)
}

// scaleSetGuardStore persists a scale-set listener's GuardState in a per-RunnerSet
// ConfigMap, owner-ref'd to the RunnerSet so it is garbage-collected with it. It backs
// the listener's Config.Guards seam: Load runs once per listener start, Save on
// each poll cycle that concluded or retired something — both from the poll goroutine,
// so there is a single writer per data key.
//
// Reads go through the uncached reader: the AGC runs no ConfigMap informer (the
// EventReader rationale), and a get-per-save is the same cost class as the message
// deletes the save gates.
type scaleSetGuardStore struct {
	writer client.Client
	reader client.Reader
	cmKey  types.NamespacedName
	// dataKey is the listener's key in the ConfigMap.
	dataKey string
	owner   metav1.OwnerReference
	// labels mark the ConfigMap as this RunnerSet's, so an operator can find it the
	// same way they find the set's worker pods.
	labels map[string]string
}

// scaleSetGuardStore builds the store for one RunnerSet. Falls back to the cached
// client when no APIReader is wired (tests).
func (r *RunnerSetReconciler) scaleSetGuardStore(rs *v2.RunnerSet) *scaleSetGuardStore {
	return r.scaleSetGuardStoreAt(rs, scaleSetGuardDataKey)
}

// scaleSetGuardStoreAt is scaleSetGuardStore for the listener that owns dataKey.
func (r *RunnerSetReconciler) scaleSetGuardStoreAt(rs *v2.RunnerSet, dataKey string) *scaleSetGuardStore {
	reader := r.APIReader
	if reader == nil {
		reader = r.Client
	}
	return &scaleSetGuardStore{
		writer:  r.Client,
		reader:  reader,
		cmKey:   types.NamespacedName{Namespace: rs.Namespace, Name: scaleSetGuardConfigMapName(rs.Name)},
		dataKey: dataKey,
		owner:   runnerSetOwnerRef(rs.Name, rs.UID),
		labels:  map[string]string{provisioner.LabelRunnerSet: rs.Name},
	}
}

// Load returns the persisted guard state; a ConfigMap that does not exist yet is the
// empty state. Corrupt data is an error rather than an empty read — treating it as
// empty would silently reopen the replay window, while failing keeps the listener down,
// visibly, until the ConfigMap is deleted or repaired.
func (s *scaleSetGuardStore) Load(ctx context.Context) (scalesetlistener.GuardState, error) {
	var state scalesetlistener.GuardState
	var cm corev1.ConfigMap
	if err := s.reader.Get(ctx, s.cmKey, &cm); err != nil {
		if apierrors.IsNotFound(err) {
			return state, nil
		}
		return state, fmt.Errorf("get guard ConfigMap %s: %w", s.cmKey.Name, err)
	}
	return s.decode(&cm, s.dataKey)
}

func (s *scaleSetGuardStore) decode(cm *corev1.ConfigMap, dataKey string) (scalesetlistener.GuardState, error) {
	var state scalesetlistener.GuardState
	raw := cm.Data[dataKey]
	if raw == "" {
		return state, nil
	}
	if err := json.Unmarshal([]byte(raw), &state); err != nil {
		return state, fmt.Errorf("guard ConfigMap %s holds unparseable state under %s (delete the ConfigMap to reset it): %w",
			s.cmKey.Name, dataKey, err)
	}
	return state, nil
}

// inFlight returns the in-flight jobs every listener of the set recorded, the draining
// ones' included.
func (s *scaleSetGuardStore) inFlight(ctx context.Context) ([]scalesetlistener.InFlightJob, error) {
	var cm corev1.ConfigMap
	if err := s.reader.Get(ctx, s.cmKey, &cm); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("get guard ConfigMap %s: %w", s.cmKey.Name, err)
	}
	var out []scalesetlistener.InFlightJob
	for _, dataKey := range slices.Sorted(maps.Keys(cm.Data)) {
		if dataKey != scaleSetGuardDataKey && !strings.HasPrefix(dataKey, retiredGuardKeyPrefix) {
			continue
		}
		state, err := s.decode(&cm, dataKey)
		if err != nil {
			return nil, err
		}
		out = append(out, state.InFlight...)
	}
	return out, nil
}

// moveRetiredGuards gives a scale set its saved state under the key its next listener
// reads: retired, just given up, takes guards.json with it, and the live name, if it was
// retiring, gets its state back. The listeners involved must be stopped.
func (r *RunnerSetReconciler) moveRetiredGuards(ctx context.Context, rs *v2.RunnerSet, retired, live *v2.ScaleSetRecord) error {
	if retired == nil && live == nil {
		return nil
	}
	return r.updateGuards(ctx, rs, func(data map[string]string) {
		if state := data[scaleSetGuardDataKey]; retired != nil && state != "" {
			data[retiredGuardKey(retired)] = state
			delete(data, scaleSetGuardDataKey)
		}
		if live != nil {
			if state := data[retiredGuardKey(live)]; state != "" && data[scaleSetGuardDataKey] == "" {
				data[scaleSetGuardDataKey] = state
			}
			delete(data, retiredGuardKey(live))
		}
	})
}

// dropRetiredGuards removes the saved state of a scale set that has been released.
func (r *RunnerSetReconciler) dropRetiredGuards(ctx context.Context, rs *v2.RunnerSet, rec *v2.ScaleSetRecord) error {
	return r.updateGuards(ctx, rs, func(data map[string]string) { delete(data, retiredGuardKey(rec)) })
}

// updateGuards applies mutate to the data of rs's guard ConfigMap, if it exists.
func (r *RunnerSetReconciler) updateGuards(ctx context.Context, rs *v2.RunnerSet, mutate func(map[string]string)) error {
	store := r.scaleSetGuardStore(rs)
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		var cm corev1.ConfigMap
		if err := store.reader.Get(ctx, store.cmKey, &cm); err != nil {
			return client.IgnoreNotFound(err)
		}
		before := maps.Clone(cm.Data)
		mutate(cm.Data)
		if maps.Equal(before, cm.Data) {
			return nil
		}
		return r.Update(ctx, &cm)
	})
}

// Save replaces the listener's persisted guard state, creating the ConfigMap on first use.
// A conflict is another listener of the set saving under its own key. Any other error is
// returned as-is: the listener holds the cycle's message deletes and retries on the next.
func (s *scaleSetGuardStore) Save(ctx context.Context, state scalesetlistener.GuardState) error {
	data, err := json.Marshal(state)
	if err != nil {
		return err
	}
	return retry.RetryOnConflict(retry.DefaultRetry, func() error { return s.save(ctx, string(data)) })
}

func (s *scaleSetGuardStore) save(ctx context.Context, data string) error {
	var cm corev1.ConfigMap
	err := s.reader.Get(ctx, s.cmKey, &cm)
	switch {
	case apierrors.IsNotFound(err):
		cm = corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{
				Namespace:       s.cmKey.Namespace,
				Name:            s.cmKey.Name,
				Labels:          s.labels,
				OwnerReferences: []metav1.OwnerReference{s.owner},
			},
			Data: map[string]string{s.dataKey: data},
		}
		return s.writer.Create(ctx, &cm)
	case err != nil:
		return fmt.Errorf("get guard ConfigMap %s: %w", s.cmKey.Name, err)
	}
	if cm.Data == nil {
		cm.Data = map[string]string{}
	}
	cm.Data[s.dataKey] = data
	return s.writer.Update(ctx, &cm)
}

// restampConfigMapOwners moves the RunnerSet owner reference on rs's long-lived
// ConfigMaps to the version this AGC stamps, once per process per set. Each takes the
// reference only on create, so one a v1.10.0 AGC created still names v2alpha1. The
// garbage collector retries a reference whose version it cannot map instead of acting
// on it, which leaves the ConfigMap behind once the set is deleted (measured on
// kube-controller-manager 1.36.1).
//
// A reference to an earlier set of the same name is left alone: naming this set would
// tie the ConfigMap to this set's lifetime. It does not hide the contents, since Load and
// readRerunLedger read by name. A failed write warns and retries on the next reconcile,
// never holding up the set or its deletion.
func (r *RunnerSetReconciler) restampConfigMapOwners(ctx context.Context, log *slog.Logger, rs *v2.RunnerSet) {
	key := types.NamespacedName{Namespace: rs.Namespace, Name: rs.Name}
	if uid, done := r.ownerRefsRestamped.Load(key); done && uid == rs.UID {
		return
	}
	reader := r.APIReader
	if reader == nil {
		reader = r.Client
	}
	want := runnerSetOwnerRef(rs.Name, rs.UID)
	for _, name := range append(provisioner.OwnedConfigMapNames(rs.Name), scaleSetGuardConfigMapName(rs.Name)) {
		err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
			var cm corev1.ConfigMap
			if err := reader.Get(ctx, types.NamespacedName{Namespace: rs.Namespace, Name: name}, &cm); err != nil {
				return client.IgnoreNotFound(err)
			}
			changed := false
			for i := range cm.OwnerReferences {
				if ref := &cm.OwnerReferences[i]; ref.UID == rs.UID && ref.APIVersion != want.APIVersion {
					ref.APIVersion = want.APIVersion
					changed = true
				}
			}
			if !changed {
				return nil
			}
			return r.Update(ctx, &cm)
		})
		if err != nil {
			log.Warn("could not update a ConfigMap's owner reference; it would outlive this RunnerSet", "configMap", name, "error", err)
			return
		}
	}
	r.ownerRefsRestamped.Store(key, rs.UID)
}

// recoverOrphanedScaleSetWorkers re-runs the workflow runs whose worker pods were
// already gone when this process started. The stored in-flight set is the record
// a preempted or drained worker cannot leave behind itself; the provisioner decides
// which entries lost their pod and runs the scan once per process.
//
// Read-only on the ConfigMap, deliberately: each listener's poll goroutine stays its key's
// single writer, which is what lets Save replace the whole state rather than merge it.
// Nothing here requeues — a set with no stored state is the overwhelmingly common case,
// and a read that fails is retried by the next reconcile.
//
// An empty set is passed on rather than short-circuited, so that it spends the
// provisioner's once-per-process claim — see RecoverOrphanedScaleSetWorkers for why the
// verdict is dated to the process. Only the read failure above returns without
// claiming, which is what keeps the question open for the next reconcile.
//
// The returned channel closes once every recovery this call started has finished. The
// reconcile ignores it, because it must not stall on GitHub; tests block on it.
func (r *RunnerSetReconciler) recoverOrphanedScaleSetWorkers(ctx context.Context, log *slog.Logger, rs *v2.RunnerSet) <-chan struct{} {
	inFlight, err := r.scaleSetGuardStore(rs).inFlight(ctx)
	if err != nil {
		log.Warn("could not read persisted in-flight jobs; workers lost while this AGC was down will not be recovered", "error", err)
		return closedChan()
	}
	done, err := r.Provisioner.RecoverOrphanedScaleSetWorkers(ctx, r.provisionerTarget(rs), orphanedWorkers(inFlight))
	if err != nil {
		log.Warn("orphaned scale-set worker recovery scan failed", "error", err)
	}
	return done
}

var _ provisioner.InFlightLister = (*runnerSetTarget)(nil)

// InFlightJobs reads the set's persisted in-flight jobs (provisioner.InFlightLister), so
// abandoned-run recovery can name the job a lost runner left without one. Read
// live, like Load, and read-only: each listener stays its key's single writer.
func (t *runnerSetTarget) InFlightJobs(ctx context.Context) ([]provisioner.OrphanedWorker, error) {
	reader := t.reader
	if reader == nil {
		reader = t.client
	}
	store := &scaleSetGuardStore{
		reader: reader,
		cmKey:  types.NamespacedName{Namespace: t.key.Namespace, Name: scaleSetGuardConfigMapName(t.key.Name)},
	}
	inFlight, err := store.inFlight(ctx)
	if err != nil {
		return nil, err
	}
	return orphanedWorkers(inFlight), nil
}

// orphanedWorkers converts the listener's in-flight records into the provisioner's type.
func orphanedWorkers(inFlight []scalesetlistener.InFlightJob) []provisioner.OrphanedWorker {
	out := make([]provisioner.OrphanedWorker, 0, len(inFlight))
	for _, j := range inFlight {
		out = append(out, provisioner.OrphanedWorker{
			JobID:      j.JobID,
			Owner:      j.Owner,
			Repository: j.Repository,
			RunID:      j.RunID,
			Started:    j.Started,
			AssignedAt: j.ProvisionedAt,
		})
	}
	return out
}

// closedChan returns an already-closed done channel, for the exits that start no
// recovery, so a caller can always receive without a nil check.
func closedChan() <-chan struct{} {
	ch := make(chan struct{})
	close(ch)
	return ch
}
