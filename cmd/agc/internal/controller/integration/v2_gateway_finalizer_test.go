//go:build integration

package integration_test

import (
	"context"
	"testing"
	"time"

	"github.com/actions-gateway/github-actions-gateway/api/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// The teardown hold stands in for the GMC's cleanup finalizer, which keeps a deleted
// gateway stored while its AGC finishes.
const teardownHold = `{"metadata":{"finalizers":["test.actions-gateway.com/hold-teardown"]}}`

func (f *recordFixture) deleteGatewayHeld() {
	f.t.Helper()
	require.NoError(f.t, k8sClient.Patch(ctx, f.gw, client.RawPatch(types.MergePatchType, []byte(teardownHold))))
	f.t.Cleanup(f.releaseGateway)
	require.NoError(f.t, k8sClient.Delete(ctx, f.gw))
}

func (f *recordFixture) releaseGateway() {
	_ = client.IgnoreNotFound(k8sClient.Patch(context.Background(), f.gw.DeepCopy(),
		client.RawPatch(types.MergePatchType, []byte(`{"metadata":{"finalizers":null}}`))))
}

func (f *recordFixture) waitFinalizer(want bool, msg string) {
	f.t.Helper()
	require.Eventually(f.t, func() bool {
		return want == (len(f.get().Finalizers) == 1)
	}, 20*time.Second, 50*time.Millisecond, msg)
}

func TestV2_GatewayTeardown_ReleasesASetThatIsKept(t *testing.T) {
	f := newRecordFixture(t, "v2-gw-release", "release-ci")
	f.waitServed("release-ci")
	f.waitFinalizer(true, "a served set carries the finalizer")

	f.deleteGatewayHeld()
	f.waitFinalizer(false, "a terminating gateway must release its sets")
	require.Never(t, func() bool { return len(f.get().Finalizers) > 0 },
		2*time.Second, 50*time.Millisecond, "the AGC must not put the finalizer back")

	f.stop()
	f.releaseGateway()
	rs := f.get()
	require.NoError(t, k8sClient.Delete(ctx, rs))
	require.True(t, apierrors.IsNotFound(k8sClient.Get(ctx, f.key, &v2.RunnerSet{})),
		"with no AGC left, deleting the set must not hang")
}

// The set is renamed while no AGC runs and its gateway is deleted next, so the AGC
// first sees both together.
func TestV2_GatewayTeardown_DrainResumesWhenTheGatewayIsReapplied(t *testing.T) {
	f := newRecordFixture(t, "v2-gw-resume", "resume-old")
	first := f.waitServed("resume-old")
	f.stop()
	f.rename("resume-new")
	f.deleteGatewayHeld()

	f.stop = startRunnerSetReconcilerWithScaleSet(t, f.srv)
	f.waitFinalizer(false, "a terminating gateway must release its sets")
	marked := f.entry("resume-old")
	require.NotNil(t, marked)
	require.NotNil(t, marked.RetiringSince, "the clock must be running before the set is released")
	require.NotNil(t, marked.Deadline)
	assert.Nil(t, f.entry("resume-new"), "nothing may be recorded or registered during teardown")

	f.stop()
	f.releaseGateway()
	gw := newGatewayForSet("gw", f.key.Namespace, "")
	require.NoError(t, k8sClient.Create(ctx, gw))
	t.Cleanup(func() { _ = client.IgnoreNotFound(k8sClient.Delete(context.Background(), gw)) })
	f.stop = startRunnerSetReconcilerWithScaleSet(t, f.srv)

	f.waitServed("resume-new")
	f.waitFinalizer(true, "the re-applied gateway's AGC puts the finalizer back")
	resumed := f.waitRetiring("resume-old")
	assert.Equal(t, first.ID, resumed.ID)
	assert.True(t, resumed.RetiringSince.Equal(marked.RetiringSince), "the clock must not restart")
	assert.True(t, resumed.Deadline.Equal(marked.Deadline))
}
