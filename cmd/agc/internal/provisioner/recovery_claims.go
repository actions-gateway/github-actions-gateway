package provisioner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"time"

	"github.com/actions-gateway/github-actions-gateway/api/apinames"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// The durable recovery claim on the scale-set tier. Every recovery arm reads its
// evidence off a pod, and two of the causes DELETE their victim, so an at-most-once
// claim written back onto that pod can be lost with it. The claim lives in a
// per-RunnerSet ConfigMap instead, where the deletion does not reach it. Why a separate
// object rather than a field in the listener's guard ConfigMap:
// docs/design/04-operational-flows.md, "Detecting a disruption is not the same as
// claiming it".

// recoveryClaimDataKey is the one data key in a recovery-claim ConfigMap: the
// JSON-encoded recoveryClaimLedger.
const recoveryClaimDataKey = "recovery-claims.json"

// recoveryClaimTTL bounds how long a claim is kept. It has to outlive every rival
// claimant for the same pod: a stale informer copy (seconds), the watch handler's own
// disruptedWorkerRecoveryBudget, and the once-per-process orphaned-worker scan a
// restart runs on its first reconcile. An hour clears all three with room, and is far
// short of the in-flight record's own 24-hour bound, so the ledger does not become a
// second history of the set's jobs.
const recoveryClaimTTL = time.Hour

// openRecoveryClaimTTL is recoveryClaimTTL for a claim whose recovery has not ended,
// which has to outlast an AGC outage for the next process to finish it.
const openRecoveryClaimTTL = 24 * time.Hour

// maxRecoveryClaims caps the ledger independently of the TTL, so a RunnerSet under
// sustained preemption cannot grow the object toward the 1 MiB ConfigMap ceiling. Claims
// whose recovery has ended are dropped first, then the oldest; dropping one can cost
// at-most-once for that pod, which is a strictly better failure than the manual re-run
// this whole mechanism replaces.
const maxRecoveryClaims = 256

// errRecoveryClaimHeld reports that the pod's recovery is already someone else's — the
// other detection path, another reconcile, or another replica. The mechanism working,
// not an error.
var errRecoveryClaimHeld = errors.New("provisioner: the disruption's recovery is already claimed")

// recoveryClaim is one disrupted worker's claim. Cause is recorded for the operator
// reading the ConfigMap, never read back by the claim itself.
type recoveryClaim struct {
	ClaimedAt time.Time `json:"claimedAt"`
	Cause     string    `json:"cause"`
	// JobID is the job the worker's runner had started (AnnotationStartedJobID), empty
	// where none was recorded. It is what lets the orphaned-worker scan find a recovery
	// taken for a job off a worker created for a different one.
	JobID string `json:"jobID,omitempty"`
	// Worker is what recovering the claim needs, held until the recovery has ended or is
	// recorded in the failure ledger. A process that finds one another process left
	// finishes it (interrupted_recovery.go).
	Worker *claimedWorker `json:"worker,omitempty"`
}

// recoveryClaimLedger is the persisted set, keyed by worker pod name — the one
// identifier both detection paths and the orphaned-worker scan derive the same way
// (scaleSetPodName), and the one that outlives the pod itself.
type recoveryClaimLedger struct {
	Claims map[string]recoveryClaim `json:"claims,omitempty"`
}

// scaleSetRecoveryClaimsConfigMapName derives the name of the ConfigMap holding an
// owner's recovery claims. Budgeted against the object-name ceiling, like the guard
// ConfigMap it sits beside; the name is never a label value.
func scaleSetRecoveryClaimsConfigMapName(ownerName string) string {
	return apinames.Join(apinames.MaxObjectName, "scaleset-recovery-claims", ownerName)
}

// OwnedConfigMapNames names the ConfigMaps the provisioner keeps per owner: the recovery
// claims and the failure ledger.
func OwnedConfigMapNames(ownerName string) []string {
	return []string{scaleSetRecoveryClaimsConfigMapName(ownerName), scaleSetRerunLedgerConfigMapName(ownerName)}
}

// claimDisruptionRecovery enters podName in target's recovery-claim ledger under an
// optimistic lock, so exactly one caller ever proceeds to re-run the run behind that
// pod. It returns errRecoveryClaimHeld when the claim is already there, and any other
// error when no claim could be recorded at all — which is the one remaining way a
// detected disruption goes unrecovered.
//
// worker is what the next process needs to finish the recovery should this one stop
// before it ends, nil for a claim that recovers nothing.
func (p *Provisioner) claimDisruptionRecovery(ctx context.Context, target Target, podName, jobID, cause string, worker *claimedWorker) error {
	return p.updateRecoveryClaims(ctx, target, func(ledger *recoveryClaimLedger, now time.Time) (bool, error) {
		if _, held := ledger.Claims[podName]; held {
			return false, errRecoveryClaimHeld
		}
		ledger.Claims[podName] = recoveryClaim{ClaimedAt: now, Cause: cause, JobID: jobID, Worker: worker}
		return true, nil
	})
}

// retargetRecoveryClaim records job, which podName's runner was seen starting after its
// claim, on a claim that recorded none. A job the worker was created for is left
// unrecorded, since a claim recording none covers that job already.
func (p *Provisioner) retargetRecoveryClaim(ctx context.Context, target Target, podName string, job ScaleSetJob) error {
	key := target.Key()
	if job.JobID == "" || scaleSetPodName(key.Name, job.JobID) == podName {
		return nil
	}
	return p.updateRecoveryClaims(ctx, target, func(ledger *recoveryClaimLedger, _ time.Time) (bool, error) {
		c, held := ledger.Claims[podName]
		if !held || c.JobID != "" {
			return false, nil
		}
		if c.Worker != nil {
			started := claimedWorkerOf(withStart(key.Name, c.Worker.pod(key.Namespace, podName, ""), job))
			started.OwnLimit = c.Worker.OwnLimit
			c.Worker = started
		}
		c.JobID = job.JobID
		ledger.Claims[podName] = c
		return true, nil
	})
}

// updateRecoveryClaims applies mutate to target's recovery-claim ledger under the
// ConfigMap's optimistic lock, re-reading and re-applying on a conflict. mutate reports
// whether it changed the ledger, and an error it returns ends the update unwritten.
//
// The ConfigMap is created on first use and owner-ref'd to target, so the garbage
// collector reaps it with the owner. Reads go through the uncached reader for the same
// reason the guard store's do: the AGC runs no ConfigMap informer, and a cached read
// would answer "unclaimed" from a copy that predates the rival's write.
func (p *Provisioner) updateRecoveryClaims(ctx context.Context, target Target, mutate func(ledger *recoveryClaimLedger, now time.Time) (bool, error)) error {
	// Serialise this process's own claims, so the compare-and-swap below arbitrates
	// between REPLICAS rather than between the goroutines of one AGC. A node drain
	// disrupts every worker it holds at once and both detection paths see each of them,
	// so the uncontended case is the one worth engineering for: one mutex for all
	// owners is enough because a claim happens only on a disruption, and the work it
	// serialises — one round trip — is what the per-pod claim it replaced cost anyway.
	p.claimMu.Lock()
	defer p.claimMu.Unlock()

	key := target.Key()
	cmKey := types.NamespacedName{Namespace: key.Namespace, Name: scaleSetRecoveryClaimsConfigMapName(key.Name)}
	reader := client.Reader(p.Client)
	if p.APIReader != nil {
		reader = p.APIReader
	}

	// A conflict means another replica's claim landed, so the loop retries rather than
	// counting: claimMu turns a replica's claims into a back-to-back burst that wins one
	// round per write, which outlasts any count sized to the replica set (the
	// failure ledger's loop measured it). Each round needs a rival write, so the loop ends
	// when those stop; ctx ends it sooner where the caller set a deadline — the watch
	// path's disruptedWorkerRecoveryBudget, but not the reconcile scan's.
	for {
		if err := ctx.Err(); err != nil {
			return fmt.Errorf("provisioner: write recovery claims: %w", err)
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
			return fmt.Errorf("provisioner: get recovery-claim ConfigMap %s: %w", cmKey.Name, err)
		}

		ledger, err := decodeRecoveryClaims(cm.Data[recoveryClaimDataKey])
		if err != nil {
			// A ledger nobody can parse arbitrates nothing, and treating it as empty
			// would silently re-run every disruption twice. Refusing leaves the run
			// reported rather than doubly re-run, and names the object to delete.
			return fmt.Errorf("provisioner: recovery-claim ConfigMap %s holds unparseable state "+
				"(delete the ConfigMap to reset it): %w", cmKey.Name, err)
		}
		now := p.nowFn().UTC()
		changed, err := mutate(ledger, now)
		if err != nil || !changed {
			return err
		}
		pruneRecoveryClaims(ledger, now)

		data, err := json.Marshal(ledger)
		if err != nil {
			return fmt.Errorf("provisioner: encode recovery claims for %s: %w", cmKey.Name, err)
		}
		if cm.Data == nil {
			cm.Data = map[string]string{}
		}
		cm.Data[recoveryClaimDataKey] = string(data)

		if cm.ResourceVersion == "" {
			err = p.Client.Create(ctx, &cm)
		} else {
			// Update carries the resourceVersion the read returned, so the apiserver
			// compares and swaps: a rival that claimed in between loses this write and
			// wins the re-read below.
			err = p.Client.Update(ctx, &cm)
		}
		switch {
		case err == nil:
			return nil
		case apierrors.IsConflict(err) || apierrors.IsAlreadyExists(err):
		default:
			return fmt.Errorf("provisioner: write recovery claims %s: %w", cmKey.Name, err)
		}
	}
}

// recoveryAlreadyClaimed reports which of jobIDs already have their recovery claimed
// — the read half of the ledger, for a caller that has no evidence of its own to act on.
// A claim covers the job its worker's runner had started; a claim recording no job
// covers the job the worker was created for, the only one its pod name says. An
// unreadable ledger answers false: the orphaned-worker scan is the only caller, and
// leaving a lost worker un-re-run is the worse of the two failures there.
func (p *Provisioner) recoveryAlreadyClaimed(ctx context.Context, target Target, jobIDs map[string]bool) map[string]bool {
	key := target.Key()
	ledger, err := p.readRecoveryClaims(ctx, target)
	if err != nil {
		return nil
	}
	claimed := make(map[string]bool, len(jobIDs))
	for _, c := range ledger.Claims {
		if jobIDs[c.JobID] {
			claimed[c.JobID] = true
		}
	}
	for jobID := range jobIDs {
		if c, held := ledger.Claims[scaleSetPodName(key.Name, jobID)]; held && c.JobID == "" {
			claimed[jobID] = true
		}
	}
	return claimed
}

// readRecoveryClaims reads target's recovery-claim ledger live. A missing ConfigMap reads
// as an empty one.
func (p *Provisioner) readRecoveryClaims(ctx context.Context, target Target) (*recoveryClaimLedger, error) {
	key := target.Key()
	cmKey := types.NamespacedName{Namespace: key.Namespace, Name: scaleSetRecoveryClaimsConfigMapName(key.Name)}
	var cm corev1.ConfigMap
	if err := p.liveReader().Get(ctx, cmKey, &cm); err != nil && !apierrors.IsNotFound(err) {
		return nil, fmt.Errorf("provisioner: get recovery-claim ConfigMap %s: %w", cmKey.Name, err)
	}
	return decodeRecoveryClaims(cm.Data[recoveryClaimDataKey])
}

// decodeRecoveryClaims parses the persisted ledger, returning an initialised empty one
// for an absent or empty value. Unparseable data is an error rather than an empty read
// — see the caller for why.
func decodeRecoveryClaims(raw string) (*recoveryClaimLedger, error) {
	ledger := &recoveryClaimLedger{Claims: map[string]recoveryClaim{}}
	if raw == "" {
		return ledger, nil
	}
	if err := json.Unmarshal([]byte(raw), ledger); err != nil {
		return nil, err
	}
	if ledger.Claims == nil {
		ledger.Claims = map[string]recoveryClaim{}
	}
	return ledger, nil
}

// pruneRecoveryClaims drops claims past their TTL and then, if the set is still over
// maxRecoveryClaims, those whose recovery has ended and then the oldest of what is left.
// Called on every write, since nothing else reads the object for as long as it lives.
func pruneRecoveryClaims(ledger *recoveryClaimLedger, now time.Time) {
	for name, c := range ledger.Claims {
		ttl := recoveryClaimTTL
		if c.Worker != nil {
			ttl = openRecoveryClaimTTL
		}
		if c.ClaimedAt.Before(now.Add(-ttl)) {
			delete(ledger.Claims, name)
		}
	}
	if len(ledger.Claims) <= maxRecoveryClaims {
		return
	}
	names := make([]string, 0, len(ledger.Claims))
	for name := range ledger.Claims {
		names = append(names, name)
	}
	// The name breaks a tie so the prune is deterministic.
	sort.Slice(names, func(i, j int) bool {
		a, b := ledger.Claims[names[i]], ledger.Claims[names[j]]
		if ended := a.Worker == nil; ended != (b.Worker == nil) {
			return ended
		}
		if a.ClaimedAt.Equal(b.ClaimedAt) {
			return names[i] < names[j]
		}
		return a.ClaimedAt.Before(b.ClaimedAt)
	})
	for _, name := range names[:len(ledger.Claims)-maxRecoveryClaims] {
		delete(ledger.Claims, name)
	}
}
