package v2

import (
	"context"
	"testing"
	"time"

	agcv2 "github.com/actions-gateway/github-actions-gateway/api/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// TestScaleSetHeldName covers both admission paths against a name another tenant's set
// has given up and its status still holds.
func TestScaleSetHeldName(t *testing.T) {
	ctx := context.Background()
	const acme = "https://github.com/acme"
	deadline := metav1.NewTime(time.Now().Add(time.Hour).Truncate(time.Second))
	since := metav1.NewTime(deadline.Add(-24 * time.Hour))

	holder := scaleSetRS("secret-set", "tenant-a", "gw-a", "ci-large")
	holder.UID = "rs"
	holder.Status.ScaleSets = []agcv2.ScaleSetRecord{{
		Name: "ci", GitHubURL: acme, GatewayUID: "gw", RunnerSetUID: "rs", RetiringSince: &since, Deadline: &deadline,
	}}
	gwA := v2Gateway("tenant-a", "gw-a", acme, "")
	gwA.UID = "gw"
	gwB := v2Gateway("tenant-b", "gw-b", acme, "")
	taker := scaleSetRS("taker", "tenant-b", "gw-b", "ci")

	t.Run("a create is refused, with the deadline and without the holder", func(t *testing.T) {
		v := &RunnerSetCustomValidator{reader: fakeReader(t, gwA, gwB, holder)}
		_, err := v.ValidateCreate(ctx, taker)
		require.ErrorContains(t, err, "is being retired")
		assert.Contains(t, err.Error(), deadline.UTC().Format(time.RFC3339))
		assert.NotContains(t, err.Error(), "secret-set")
		assert.NotContains(t, err.Error(), "tenant-a")
	})

	t.Run("a rename onto it is refused", func(t *testing.T) {
		old := scaleSetRS("taker", "tenant-b", "gw-b", "other")
		v := &RunnerSetCustomValidator{reader: fakeReader(t, gwA, gwB, holder, old)}
		_, err := v.ValidateUpdate(ctx, old, taker)
		require.ErrorContains(t, err, "is being retired")
	})

	t.Run("an update that keeps the name is not frozen", func(t *testing.T) {
		edited := taker.DeepCopy()
		edited.Labels = map[string]string{"team": "b"}
		v := &RunnerSetCustomValidator{reader: fakeReader(t, gwA, gwB, holder, taker)}
		_, err := v.ValidateUpdate(ctx, taker, edited)
		require.NoError(t, err)
	})

	t.Run("a gateway that would bring a waiting set onto it is refused", func(t *testing.T) {
		v := &ActionsGatewayCustomValidator{reader: fakeReader(t, gwA, holder, taker)}
		_, err := v.ValidateCreate(ctx, gwB)
		require.ErrorContains(t, err, "is being retired")
		assert.NotContains(t, err.Error(), "secret-set")
	})

	t.Run("a holder in the same namespace is named", func(t *testing.T) {
		v := &RunnerSetCustomValidator{reader: fakeReader(t, gwA, v2Gateway("tenant-a", "gw-2", acme, ""), holder)}
		_, err := v.ValidateCreate(ctx, scaleSetRS("taker", "tenant-a", "gw-2", "ci"))
		require.ErrorContains(t, err, "secret-set")
	})
}
