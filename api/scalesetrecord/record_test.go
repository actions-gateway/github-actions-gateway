package scalesetrecord

import (
	"testing"
	"time"

	v2 "github.com/actions-gateway/github-actions-gateway/api/v2"
	"github.com/stretchr/testify/assert"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
)

func TestHeld(t *testing.T) {
	now := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
	at := func(d time.Duration) *metav1.Time { m := metav1.NewTime(now.Add(d)); return &m }
	stored := func(uid types.UID) bool { return uid == "gw" }
	retiring := func(gateway types.UID, deadline *metav1.Time) v2.ScaleSetRecord {
		return v2.ScaleSetRecord{GatewayUID: gateway, RunnerSetUID: "rs", RetiringSince: at(-time.Hour), Deadline: deadline}
	}
	for name, tc := range map[string]struct {
		rec  v2.ScaleSetRecord
		want bool
	}{
		"live, gateway stored":               {v2.ScaleSetRecord{GatewayUID: "gw", RunnerSetUID: "rs"}, true},
		"live, gateway gone or re-created":   {v2.ScaleSetRecord{GatewayUID: "old", RunnerSetUID: "rs"}, false},
		"live, copied into a re-created set": {v2.ScaleSetRecord{GatewayUID: "gw", RunnerSetUID: "old"}, false},
		"retiring outlives its gateway":      {retiring("old", at(time.Hour)), true},
		"retiring, just inside the lapse":    {retiring("gw", at(-LapseAfter+time.Second)), true},
		"retiring, 15 minutes past":          {retiring("gw", at(-LapseAfter)), false},
		"retiring with no deadline":          {retiring("gw", nil), false},
		"retiring, copied into a re-created set": {func() v2.ScaleSetRecord {
			r := retiring("gw", at(time.Hour))
			r.RunnerSetUID = "old"
			return r
		}(), false},
	} {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, tc.want, Held(&tc.rec, "rs", stored, now))
		})
	}
}
