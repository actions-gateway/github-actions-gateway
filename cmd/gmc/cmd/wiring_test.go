package main

import (
	"context"
	"flag"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/healthz"

	"github.com/actions-gateway/github-actions-gateway/githubapp/heartbeat"
	"github.com/actions-gateway/github-actions-gateway/gmc/internal/allowlist"
	"github.com/actions-gateway/github-actions-gateway/gmc/internal/controller"
)

func TestDeploymentOwnerRef(t *testing.T) {
	s := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(s); err != nil {
		t.Fatal(err)
	}
	d := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Namespace: "gmc-system", Name: "gmc", UID: "d-uid"}}
	r := fake.NewClientBuilder().WithScheme(s).WithObjects(d).Build()

	ref, err := deploymentOwnerRef(context.Background(), r, "gmc-system", "gmc")
	if err != nil {
		t.Fatalf("deploymentOwnerRef: %v", err)
	}
	want := metav1.OwnerReference{APIVersion: "apps/v1", Kind: "Deployment", Name: "gmc", UID: "d-uid"}
	if *ref != want {
		t.Errorf("owner = %+v, want %+v", *ref, want)
	}

	if ref, err := deploymentOwnerRef(context.Background(), r, "gmc-system", "missing"); err == nil || ref != nil {
		t.Errorf("missing Deployment: got %+v, %v; want nil and an error", ref, err)
	}
}

// TestSeedIPRanges pins the startup order the e2e chart-reinstall check relies on:
// a GMC that never completes a fetch still owns the ConfigMap it seeded
// from, and one it refused for age is adopted too.
func TestSeedIPRanges(t *testing.T) {
	owner := metav1.OwnerReference{APIVersion: "apps/v1", Kind: "Deployment", Name: "gmc", UID: "d-uid"}
	run := func(t *testing.T, fetchedAt time.Time) (*controller.IPRangeCache, corev1.ConfigMap) {
		t.Helper()
		s := runtime.NewScheme()
		if err := clientgoscheme.AddToScheme(s); err != nil {
			t.Fatal(err)
		}
		cm := &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{Namespace: "gmc-system", Name: controller.IPRangeStoreName},
			Data:       map[string]string{"cidrs": "140.82.112.0/20", "fetchedAt": fetchedAt.UTC().Format(time.RFC3339Nano)},
		}
		c := fake.NewClientBuilder().WithScheme(s).WithObjects(cm).Build()
		store := &controller.IPRangeStore{
			Reader: c, Writer: c, Namespace: "gmc-system", Name: controller.IPRangeStoreName,
			Owner: &owner, MaxAge: 49 * time.Hour,
		}
		cache := &controller.IPRangeCache{}
		seedIPRanges(context.Background(), store, cache)
		var got corev1.ConfigMap
		if err := c.Get(context.Background(), client.ObjectKeyFromObject(cm), &got); err != nil {
			t.Fatal(err)
		}
		return cache, got
	}

	t.Run("a usable copy seeds the cache and gains the owner", func(t *testing.T) {
		cache, cm := run(t, time.Now().Add(-time.Hour))
		if len(cache.Snapshot()) != 1 {
			t.Errorf("seeded %d CIDRs, want 1", len(cache.Snapshot()))
		}
		if len(cm.OwnerReferences) != 1 || cm.OwnerReferences[0].UID != owner.UID {
			t.Errorf("owners = %+v, want the Deployment", cm.OwnerReferences)
		}
	})
	t.Run("a copy refused for age is not served but is still adopted", func(t *testing.T) {
		cache, cm := run(t, time.Now().Add(-72*time.Hour))
		if n := len(cache.Snapshot()); n != 0 {
			t.Errorf("seeded %d CIDRs from a refused copy, want 0", n)
		}
		if len(cm.OwnerReferences) != 1 {
			t.Errorf("owners = %+v, want the Deployment", cm.OwnerReferences)
		}
	})
}

// TestRunnerTemplateValidator covers the hand-off from the resolved config to the
// namespaced RunnerTemplate webhook: the pod-shape opt-out reaches the validator
// only when its flag set it, and the PriorityClass allowlist is the shared one.
func TestRunnerTemplateValidator(t *testing.T) {
	for _, optOut := range []bool{false, true} {
		rc := &resolvedConfig{
			priorityClassAllowlist:               allowlist.New([]string{"worker-high"}),
			allowUncheckedRunnerTemplatePodShape: optOut,
		}
		v := runnerTemplateValidator(rc)
		if v.AllowUncheckedPodShape != optOut {
			t.Errorf("opt-out flag %v: validator AllowUncheckedPodShape = %v", optOut, v.AllowUncheckedPodShape)
		}
		if v.PriorityClasses != rc.priorityClassAllowlist {
			t.Errorf("opt-out flag %v: validator must share the resolved PriorityClass allowlist", optOut)
		}
	}
}

// probeManager records the checks setupHealthChecks registers.
type probeManager struct {
	ctrl.Manager
	healthz, readyz map[string]healthz.Checker
}

func (m *probeManager) AddHealthzCheck(name string, c healthz.Checker) error {
	m.healthz[name] = c
	return nil
}

func (m *probeManager) AddReadyzCheck(name string, c healthz.Checker) error {
	m.readyz[name] = c
	return nil
}

func TestSetupHealthChecks_OnlyLivenessFollowsTheLoops(t *testing.T) {
	now := time.Unix(1_000_000, 0)
	live := &heartbeat.Monitor{Now: func() time.Time { return now }}
	m := &probeManager{healthz: map[string]healthz.Checker{}, readyz: map[string]healthz.Checker{}}
	if err := setupHealthChecks(m, false, live); err != nil {
		t.Fatal(err)
	}
	if err := m.healthz["loops"](nil); err != nil {
		t.Errorf("a replica running no loop must pass liveness: %v", err)
	}

	live.Register("loop", time.Minute)
	now = now.Add(2 * time.Minute)
	if m.healthz["loops"](nil) == nil {
		t.Error("liveness passed with a wedged loop")
	}
	if err := m.readyz["readyz"](nil); err != nil {
		t.Errorf("readiness must not follow the loops: %v", err)
	}
}

func TestLoopLivenessCheck_OffOnlyOnFalse(t *testing.T) {
	for _, tc := range []struct {
		name     string
		args     []string
		wantFail bool
	}{
		{name: "default", wantFail: true},
		{name: "true", args: []string{"--loop-liveness-check=true"}, wantFail: true},
		{name: "false", args: []string{"--loop-liveness-check=false"}, wantFail: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fs := flag.NewFlagSet("gmc", flag.ContinueOnError)
			cfg := addFlags(fs)
			if err := fs.Parse(tc.args); err != nil {
				t.Fatal(err)
			}
			live := newLivenessMonitor(cfg.loopLivenessCheck)
			now := time.Unix(1_000_000, 0)
			if live != nil {
				live.Now = func() time.Time { return now }
			}
			m := &probeManager{healthz: map[string]healthz.Checker{}, readyz: map[string]healthz.Checker{}}
			if err := setupHealthChecks(m, false, live); err != nil {
				t.Fatal(err)
			}

			beat := live.Register("loop", heartbeat.DefaultBound)
			now = now.Add(2 * heartbeat.DefaultBound)
			if registered := beat != nil; registered != tc.wantFail {
				t.Errorf("loop registered = %v, want %v", registered, tc.wantFail)
			}
			if failed := m.healthz["loops"](nil) != nil; failed != tc.wantFail {
				t.Errorf("liveness failed on an overdue loop = %v, want %v", failed, tc.wantFail)
			}
		})
	}
}
