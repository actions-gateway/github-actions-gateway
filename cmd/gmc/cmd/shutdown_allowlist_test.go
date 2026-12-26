package main

import (
	"context"
	"testing"
	"time"

	schedulingv1 "k8s.io/api/scheduling/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/rest"
	toolscache "k8s.io/client-go/tools/cache"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/config"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
	"sigs.k8s.io/controller-runtime/pkg/webhook"

	v2 "github.com/actions-gateway/github-actions-gateway/api/v2"
	"github.com/actions-gateway/github-actions-gateway/gmc/internal/allowlist"
)

func TestPriorityClassAllowlist_FollowsEditsUntilTheWebhookServerStops(t *testing.T) {
	const listName, workerClass, infraClass = "platform", "runner-batch", "gag-infra-high"
	cluster := fake.NewClientBuilder().WithScheme(scheme).WithObjects(
		&v2.PriorityClassAllowlist{ObjectMeta: metav1.ObjectMeta{Name: listName}},
		&schedulingv1.PriorityClass{ObjectMeta: metav1.ObjectMeta{Name: workerClass}, Value: 1},
		&schedulingv1.PriorityClass{ObjectMeta: metav1.ObjectMeta{Name: infraClass}, Value: 100},
	).Build()

	server := newLingeringWebhookServer(webhook.NewServer(webhook.Options{
		Host: "127.0.0.1", Port: freePort(t), CertDir: writeServingCert(t),
	}))
	mgr, err := ctrl.NewManager(&rest.Config{Host: "127.0.0.1:1"}, ctrl.Options{
		Scheme:                 scheme,
		Metrics:                metricsserver.Options{BindAddress: "0"},
		HealthProbeBindAddress: "0",
		Controller:             config.Controller{SkipNameValidation: new(true)},
		WebhookServer:          server,
		NewCache: func(*rest.Config, cache.Options) (cache.Cache, error) {
			return &clientBackedCache{cluster: cluster, started: make(chan struct{})}, nil
		},
		NewClient: func(*rest.Config, client.Options) (client.Client, error) { return cluster, nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	mgr.GetWebhookServer()

	rc := &resolvedConfig{
		priorityClassAllowlist:      allowlist.New(nil),
		infraPriorityClassAllowlist: allowlist.New(nil),
	}
	if err := registerPriorityClassAllowlist(mgr, &gmcFlags{priorityClassAllowlistName: listName}, rc, server); err != nil {
		t.Fatal(err)
	}
	lingering, endLinger := make(chan struct{}), make(chan time.Time)
	linger := newWebhookLinger(server)
	linger.after = func(time.Duration) <-chan time.Time {
		close(lingering)
		return endLinger
	}
	if err := mgr.Add(linger); err != nil {
		t.Fatal(err)
	}
	// A leader-only runnable that is slow to stop keeps the server serving past the linger.
	leaderStopping, endLeader := make(chan struct{}), make(chan struct{})
	if err := mgr.Add(manager.RunnableFunc(func(ctx context.Context) error {
		<-ctx.Done()
		close(leaderStopping)
		<-endLeader
		return nil
	})); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	stopped := make(chan error, 1)
	go func() { stopped <- mgr.Start(ctx) }()

	// allow writes the object until both webhook allowlists match it: a write that lands
	// between the fake informer's list and its watch is not delivered.
	allow := func(phase string, want bool) {
		t.Helper()
		var spec v2.PriorityClassAllowlistSpec
		if want {
			spec.AllowedPriorityClasses = []string{workerClass}
			spec.AllowedInfraPriorityClasses = []string{infraClass}
		}
		for deadline := time.Now().Add(20 * time.Second); ; time.Sleep(20 * time.Millisecond) {
			var obj v2.PriorityClassAllowlist
			if err := cluster.Get(context.Background(), client.ObjectKey{Name: listName}, &obj); err != nil {
				t.Fatal(err)
			}
			obj.Spec = spec
			if err := cluster.Update(context.Background(), &obj); err != nil {
				t.Fatal(err)
			}
			worker, infra := rc.priorityClassAllowlist.Allowed(workerClass), rc.infraPriorityClassAllowlist.Allowed(infraClass)
			if worker == want && infra == want {
				return
			}
			if time.Now().After(deadline) {
				t.Fatalf("%s: allowlist edit not applied: worker class allowed=%v, infra class allowed=%v, want %v", phase, worker, infra, want)
			}
		}
	}
	waitFor := func(what string, ch <-chan struct{}) {
		t.Helper()
		select {
		case <-ch:
		case err := <-stopped:
			t.Fatalf("manager stopped before %s: %v", what, err)
		case <-time.After(shutdownTestTimeout):
			t.Fatalf("timed out waiting for %s", what)
		}
	}

	allow("running", true)
	waitFor("the leader-only runnables", mgr.Elected())
	cancel()
	waitFor("the linger", lingering)
	allow("lingering", false)
	allow("lingering", true)
	close(endLinger)
	waitFor("the leader-only runnables to stop", leaderStopping)
	allow("after the linger", false)
	select {
	case <-server.stopped:
		t.Error("webhook server stopped while the allowlist was still expected to follow edits")
	default:
	}

	close(endLeader)
	select {
	case err := <-stopped:
		if err != nil {
			t.Errorf("manager stop: %v", err)
		}
	case <-time.After(shutdownTestTimeout):
		t.Fatal("manager did not stop")
	}
}

func TestServingRunnable_StopsWithTheServer(t *testing.T) {
	serverStopped, returned := make(chan struct{}), make(chan struct{})
	r := &servingRunnable{serverStopped: serverStopped, runnable: manager.RunnableFunc(func(ctx context.Context) error {
		<-ctx.Done()
		close(returned)
		return nil
	})}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := r.Start(ctx); err != nil {
		t.Fatal(err)
	}
	select {
	case <-returned:
		t.Fatal("runnable stopped before the server")
	case <-time.After(100 * time.Millisecond):
	}
	close(serverStopped)
	select {
	case <-returned:
	case <-time.After(shutdownTestTimeout):
		t.Fatal("runnable outlived the server")
	}
}

// clientBackedCache serves the two informers the allowlist reconciler watches from a
// client, and stops them when the manager stops its caches.
type clientBackedCache struct {
	cache.Cache
	cluster client.WithWatch
	started chan struct{}
	ctx     context.Context //nolint:containedctx // the lifetime every informer is run with
}

func (c *clientBackedCache) Start(ctx context.Context) error {
	c.ctx = ctx
	close(c.started)
	<-ctx.Done()
	return nil
}

func (c *clientBackedCache) WaitForCacheSync(ctx context.Context) bool {
	select {
	case <-c.started:
		return true
	case <-ctx.Done():
		return false
	}
}

func (c *clientBackedCache) GetInformer(_ context.Context, obj client.Object, _ ...cache.InformerGetOption) (cache.Informer, error) {
	newList := func() client.ObjectList { return &v2.PriorityClassAllowlistList{} }
	if _, ok := obj.(*schedulingv1.PriorityClass); ok {
		newList = func() client.ObjectList { return &schedulingv1.PriorityClassList{} }
	}
	informer := toolscache.NewSharedIndexInformer(plainListWatch{&toolscache.ListWatch{
		ListWithContextFunc: func(ctx context.Context, _ metav1.ListOptions) (runtime.Object, error) {
			list := newList()
			return list, c.cluster.List(ctx, list)
		},
		WatchFuncWithContext: func(ctx context.Context, _ metav1.ListOptions) (watch.Interface, error) {
			return c.cluster.Watch(ctx, newList())
		},
	}}, obj, 0, toolscache.Indexers{})
	go informer.Run(c.ctx.Done())
	return informer, nil
}

// plainListWatch opts out of streaming lists, which the fake client cannot serve.
type plainListWatch struct{ *toolscache.ListWatch }

func (plainListWatch) IsWatchListSemanticsUnSupported() bool { return true }
