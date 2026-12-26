//go:build integration

package integration_test

import (
	"strings"
	"testing"

	"github.com/actions-gateway/github-actions-gateway/api/eventnote"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	eventsv1 "k8s.io/api/events/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// TestEventNote_APIServerLimit pins eventnote.Limit to the API server: it takes a
// note of that many bytes, refuses one more, and takes any note Cap returns.
func TestEventNote_APIServerLimit(t *testing.T) {
	create := func(note string) error {
		return k8sClient.Create(ctx, &eventsv1.Event{
			ObjectMeta:          metav1.ObjectMeta{GenerateName: "note-limit-", Namespace: metav1.NamespaceDefault},
			EventTime:           metav1.NowMicro(),
			ReportingController: "actions-gateway.com/test",
			ReportingInstance:   "test",
			Action:              "Test",
			Reason:              "Test",
			Type:                corev1.EventTypeWarning,
			Regarding:           corev1.ObjectReference{Kind: "Namespace", Name: metav1.NamespaceDefault, Namespace: metav1.NamespaceDefault},
			Note:                note,
		})
	}

	require.NoError(t, create(strings.Repeat("a", eventnote.Limit)))
	err := create(strings.Repeat("a", eventnote.Limit+1))
	assert.True(t, apierrors.IsInvalid(err), "one byte over: %v", err)
	// 600 runes, 1200 bytes: the limit counts bytes.
	wide := strings.Repeat("é", 600)
	err = create(wide)
	assert.True(t, apierrors.IsInvalid(err), "multi-byte over: %v", err)
	assert.NoError(t, create(eventnote.Cap(wide)))
}
