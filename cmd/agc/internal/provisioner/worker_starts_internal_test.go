package provisioner

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

// startsRig is a Provisioner whose cached pod list can lag the apiserver.
type startsRig struct {
	p       *Provisioner
	live    client.WithWatch
	target  *stubTarget
	liveErr error
	// onCreate runs before a worker pod reaches the apiserver.
	onCreate func(pod string) error
	// lagging hides every worker pod from the cached list.
	lagging bool
	// liveLists counts the pod lists that bypassed the cache.
	liveLists int
}

func newStartsRig(maxWorkers int32) *startsRig {
	g := &startsRig{target: scaleSetSecretTestTarget(&ResolvedSpec{WorkerImage: "runner:test", MaxWorkers: int32Ptr(maxWorkers)})}
	g.live = fake.NewClientBuilder().WithScheme(clientgoscheme.Scheme).WithInterceptorFuncs(interceptor.Funcs{
		Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			if pod, ok := obj.(*corev1.Pod); ok {
				if g.onCreate != nil {
					if err := g.onCreate(pod.Name); err != nil {
						return err
					}
				}
				pod.Status.Phase = corev1.PodPending
			}
			return c.Create(ctx, obj, opts...)
		},
	}).Build()
	cached := interceptor.NewClient(g.live, interceptor.Funcs{
		List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
			if _, ok := list.(*corev1.PodList); ok && g.lagging {
				return nil
			}
			return c.List(ctx, list, opts...)
		},
	})
	g.p = NewProvisioner(cached, nil, nil)
	g.p.APIReader = interceptor.NewClient(g.live, interceptor.Funcs{
		List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
			g.liveLists++
			if g.liveErr != nil {
				return g.liveErr
			}
			return c.List(ctx, list, opts...)
		},
	})
	return g
}

func (g *startsRig) start(job string) error {
	return g.p.ProvisionScaleSetWorker(context.Background(), g.target, ScaleSetJob{JobID: job, JITConfig: "eyJ4IjoxfQ=="})
}

func (g *startsRig) pods(t *testing.T) int {
	t.Helper()
	var l corev1.PodList
	require.NoError(t, g.live.List(context.Background(), &l))
	return len(l.Items)
}

// A renamed set has two listeners, so one can count pods while the other is creating one.
func TestWorkerStarts_ConcurrentStartsShareTheCeiling(t *testing.T) {
	g := newStartsRig(1)
	creating, release := make(chan struct{}), make(chan struct{})
	first := scaleSetPodName("gpu", "job-a")
	g.onCreate = func(pod string) error {
		if pod == first {
			close(creating)
			<-release
		}
		return nil
	}
	done := make(chan error, 1)
	go func() { done <- g.start("job-a") }()
	select {
	case <-creating:
	case <-time.After(10 * time.Second):
		require.Fail(t, "the first worker never reached its create")
	}
	err := g.start("job-b")
	close(release)
	require.NoError(t, <-done)
	assert.True(t, IsCeilingReached(err), "got %v", err)
	assert.Equal(t, 1, g.pods(t), "maxWorkers is 1")
}

func TestWorkerStarts_CountsAPodTheCacheLacks(t *testing.T) {
	g := newStartsRig(1)
	g.lagging = true
	require.NoError(t, g.start("job-a"))
	require.Zero(t, g.liveLists, "with no start to miss, the cache is enough")
	err := g.start("job-b")
	assert.True(t, IsCeilingReached(err), "got %v", err)
	assert.Equal(t, 1, g.pods(t), "maxWorkers is 1")
}

func TestWorkerStarts_ADeletedPodFreesItsSlot(t *testing.T) {
	g := newStartsRig(1)
	g.lagging = true
	require.NoError(t, g.start("job-a"))
	require.NoError(t, g.live.DeleteAllOf(context.Background(), &corev1.Pod{}, client.InNamespace("team-a")))
	require.NoError(t, g.start("job-b"), "a worker gone before the cache saw it holds no slot")
	assert.Equal(t, 1, g.pods(t))
}

func TestWorkerStarts_AFailedCreateFreesItsSlot(t *testing.T) {
	g := newStartsRig(1)
	g.onCreate = func(string) error { return errors.New("refused") }
	require.ErrorContains(t, g.start("job-a"), "refused")
	g.onCreate = nil
	require.NoError(t, g.start("job-b"))
}

func TestWorkerStarts_ASeenPodNeedsNoLiveList(t *testing.T) {
	g := newStartsRig(3)
	for _, job := range []string{"job-a", "job-b", "job-c"} {
		require.NoError(t, g.start(job))
	}
	assert.True(t, IsCeilingReached(g.start("job-d")))
	assert.Zero(t, g.liveLists)
}

func TestWorkerStarts_AnUnreadableCountStartsNothing(t *testing.T) {
	g := newStartsRig(2)
	g.lagging = true
	require.NoError(t, g.start("job-a"))
	g.liveErr = errors.New("apiserver down")
	require.ErrorContains(t, g.start("job-b"), "apiserver down")
	assert.Equal(t, 1, g.pods(t))
	g.liveErr = nil
	require.NoError(t, g.start("job-b"), "the failed attempt must not keep a slot")
}
