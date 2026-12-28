// Package scalesetrecord holds the rules the GMC and the AGC must apply alike to the
// scale-set entries in RunnerSet.status: whether an entry still reserves its name, and
// which GitHub scope that name belongs to. See docs/design/05-security.md § Cross-tenant
// job acquisition via a shared scale-set name.
package scalesetrecord

import (
	"time"

	v2 "github.com/actions-gateway/github-actions-gateway/api/v2"
	"k8s.io/apimachinery/pkg/types"
)

// LapseAfter is how long past its deadline a retiring entry still reserves its name.
const LapseAfter = 15 * time.Minute

// Held reports whether rec, read from the RunnerSet whose UID is runnerSetUID, still
// reserves its name. An entry with no retiringSince is held while the gateway it was
// served under is stored, and a retiring one until LapseAfter past its deadline.
//
// Once an entry is not held its name may be another tenant's, so nothing may act on
// its scale set again.
func Held(rec *v2.ScaleSetRecord, runnerSetUID types.UID, gatewayStored func(types.UID) bool, now time.Time) bool {
	if rec.RunnerSetUID != runnerSetUID {
		return false
	}
	if rec.RetiringSince == nil {
		return gatewayStored(rec.GatewayUID)
	}
	return rec.Deadline != nil && now.Before(LapsesAt(rec))
}

// LapsesAt is the moment a retiring entry stops reserving its name. rec must carry a
// deadline.
func LapsesAt(rec *v2.ScaleSetRecord) time.Time {
	return rec.Deadline.Add(LapseAfter)
}
