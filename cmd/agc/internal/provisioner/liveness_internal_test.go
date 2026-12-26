package provisioner

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/actions-gateway/github-actions-gateway/githubapp/heartbeat"
)

// newLiveness returns a Monitor on a clock that runs offset ahead of a fixed start.
func newLiveness() (m *heartbeat.Monitor, offset *atomic.Int64) {
	offset = &atomic.Int64{}
	start := time.Unix(1_000_000, 0)
	return &heartbeat.Monitor{Now: func() time.Time { return start.Add(time.Duration(offset.Load())) }}, offset
}

func TestAbandonedRerunSweeper_Liveness(t *testing.T) {
	p := NewProvisioner(fake.NewClientBuilder().WithScheme(waiterScheme()).Build(), nil, slog.New(slog.DiscardHandler))
	p.AbandonedRerunSweepInterval = time.Millisecond
	m, offset := newLiveness()
	s := NewAbandonedRerunSweeper(p)
	s.Liveness = m
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); _ = s.Start(ctx) }()
	t.Cleanup(func() { cancel(); <-done })

	past := int64(s.interval + heartbeat.DefaultBound + time.Second)
	live := func() bool { return m.Check(nil) == nil }

	offset.Add(past)
	require.Eventually(t, live, 20*time.Second, time.Millisecond, "an idle sweeper keeps ticking")

	p.abandonedRerunsMu.Lock()
	unlock := sync.OnceFunc(p.abandonedRerunsMu.Unlock)
	defer unlock()
	require.Eventually(t, func() bool {
		offset.Add(past)
		time.Sleep(20 * time.Millisecond)
		return !live()
	}, 20*time.Second, time.Millisecond, "a sweeper blocked on a held lock is wedged")
	unlock()
	require.Eventually(t, live, 20*time.Second, time.Millisecond)
}

type keyOnlyTarget struct{ Target }

func (keyOnlyTarget) Key() types.NamespacedName {
	return types.NamespacedName{Namespace: "ns", Name: "set"}
}

func TestCreatePodWithQuotaRetry_DeclaresTheOperatorsDelay(t *testing.T) {
	tried := make(chan struct{}, 1)
	c := fake.NewClientBuilder().WithScheme(waiterScheme()).WithInterceptorFuncs(interceptor.Funcs{
		Create: func(context.Context, client.WithWatch, client.Object, ...client.CreateOption) error {
			tried <- struct{}{}
			return apierrors.NewForbidden(schema.GroupResource{Resource: "pods"}, "p", errors.New("exceeded quota: q"))
		},
	}).Build()
	p := NewProvisioner(c, nil, slog.New(slog.DiscardHandler))
	m, offset := newLiveness()
	ctx, cancel := context.WithCancel(heartbeat.WithBeat(context.Background(), m.Register("listener", heartbeat.DefaultBound)))
	done := make(chan error, 1)
	const delay = 2 * time.Hour
	go func() {
		done <- p.createPodWithQuotaRetry(ctx, keyOnlyTarget{}, &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: "ns", Name: "p"}}, 1, delay, slog.New(slog.DiscardHandler))
	}()
	<-tried

	require.Eventually(t, func() bool {
		offset.Store(int64(delay))
		ok := m.Check(nil) == nil
		if !ok {
			offset.Store(0)
		}
		return ok
	}, 20*time.Second, time.Millisecond)
	cancel()
	assert.ErrorIs(t, <-done, context.Canceled)
}

// slowResolveTarget takes a while to fail each Resolve.
type slowResolveTarget struct {
	*stubTarget
	resolving func()
}

func (s slowResolveTarget) Resolve(context.Context) (*ResolvedSpec, error) {
	s.resolving()
	return nil, errors.New("template not found")
}

func TestSweepInterruptedRecoveries_StampsEachSetAndClaim(t *testing.T) {
	const items, each = 4, heartbeat.DefaultBound / 2
	run := func(t *testing.T, sweep func(ctx context.Context, slow func())) {
		m, offset := newLiveness()
		ctx := heartbeat.WithBeat(context.Background(), m.Register("sweeper", heartbeat.DefaultBound))
		calls := 0
		sweep(ctx, func() {
			calls++
			offset.Add(int64(each))
			assert.NoError(t, m.Check(nil), "slow call %d of a pass that keeps moving", calls)
		})
		assert.Equal(t, items, calls)
	}

	t.Run("sets", func(t *testing.T) {
		run(t, func(ctx context.Context, slow func()) {
			c := fake.NewClientBuilder().WithScheme(waiterScheme()).WithInterceptorFuncs(interceptor.Funcs{
				Get: func(context.Context, client.WithWatch, client.ObjectKey, client.Object, ...client.GetOption) error {
					slow()
					return errors.New("apiserver timeout")
				},
			}).Build()
			p := NewProvisioner(c, nil, slog.New(slog.DiscardHandler))
			for i := range items {
				p.watchInterrupted(&stubTarget{key: client.ObjectKey{Namespace: "ns", Name: fmt.Sprintf("set-%d", i)}})
			}
			p.sweepInterruptedRecoveries(ctx)
		})
	})

	t.Run("claims of one set", func(t *testing.T) {
		run(t, func(ctx context.Context, slow func()) {
			p := NewProvisioner(fake.NewClientBuilder().WithScheme(waiterScheme()).Build(), nil, slog.New(slog.DiscardHandler))
			target := slowResolveTarget{&stubTarget{key: client.ObjectKey{Namespace: "ns", Name: "set"}}, slow}
			claims := &recoveryClaimLedger{Claims: map[string]recoveryClaim{}}
			for i := range items {
				claims.Claims[fmt.Sprintf("pod-%d", i)] = recoveryClaim{Cause: recoveryCauseEviction, Worker: &claimedWorker{}}
			}
			_, remaining, err := p.resumeClaims(ctx, target, claims, nil, slog.New(slog.DiscardHandler))
			assert.NoError(t, err)
			assert.True(t, remaining)
		})
	})
}
