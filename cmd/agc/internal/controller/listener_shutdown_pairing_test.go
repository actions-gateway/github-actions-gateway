package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/actions-gateway/github-actions-gateway/agc/internal/provisioner"
	"github.com/actions-gateway/github-actions-gateway/agc/internal/runnercore"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

// runAttempts answers GitHub's run-jobs list: attempt n of run 900 ran job "build" on runner-n.
type runAttempts struct{}

func (runAttempts) RoundTrip(*http.Request) (*http.Response, error) {
	var jobs []map[string]any
	for n := 1; n <= 3; n++ {
		jobs = append(jobs, map[string]any{"name": "build", "runner_name": fmt.Sprintf("runner-%d", n), "run_attempt": n})
	}
	w := httptest.NewRecorder()
	err := json.NewEncoder(w).Encode(map[string]any{"total_count": len(jobs), "jobs": jobs})
	return w.Result(), err
}

// TestStopListeners_PairsTheCompletionsStillGathering: a job fails twice, its second
// failure is still waiting for the run's job list as the process exits, and its third
// attempt passes under the next process. That pass pairs only with a recorded second failure.
func TestStopListeners_PairsTheCompletionsStillGathering(t *testing.T) {
	attempt := func(n int) provisioner.ScaleSetJob {
		return provisioner.ScaleSetJob{JobID: fmt.Sprintf("job-%d", n), RunnerName: fmt.Sprintf("runner-%d", n),
			Owner: "org", Repository: "repo", RunID: "900", JobName: "build", EventName: "push"}
	}
	for name, inTeardown := range map[string]bool{
		"completed before the exit":           false,
		"completed as its listener tore down": true,
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx := context.Background()
				rs := rsObj("set", "team-a", nil)
				store := fake.NewClientBuilder().WithScheme(runnerSetTestScheme(t)).WithObjects(rs).Build()
				var exited atomic.Bool
				alive := func() error {
					if exited.Load() {
						return errors.New("the process has exited")
					}
					return nil
				}
				mortal := interceptor.NewClient(store, interceptor.Funcs{
					Create: func(ctx context.Context, c client.WithWatch, o client.Object, opts ...client.CreateOption) error {
						if err := alive(); err != nil {
							return err
						}
						return c.Create(ctx, o, opts...)
					},
					Update: func(ctx context.Context, c client.WithWatch, o client.Object, opts ...client.UpdateOption) error {
						if err := alive(); err != nil {
							return err
						}
						return c.Update(ctx, o, opts...)
					},
				})
				flaky := prometheus.NewCounterVec(prometheus.CounterOpts{Name: "t_flaky_total"}, []string{"namespace", "runner_set", "trigger"})
				process := func(c client.Client) *RunnerSetReconciler {
					p := provisioner.NewProvisioner(c, &runnercore.Metrics{ScaleSetFlakyJobs: flaky}, nil)
					p.GitHubAPIURL, p.HTTPClient = "https://github.test", &http.Client{Transport: runAttempts{}}
					p.TokenFunc = func(context.Context) (string, error) { return "tok", nil }
					r := &RunnerSetReconciler{Client: c, Provisioner: p}
					r.ensureMaps()
					return r
				}
				complete := func(r *RunnerSetReconciler, n int, result string) <-chan struct{} {
					done, err := r.Provisioner.RecordScaleSetJobCompleted(ctx, r.provisionerTarget(rs), attempt(n), result)
					require.NoError(t, err)
					return done
				}

				old := process(mortal)
				<-complete(old, 1, "failed")
				teardown, tornDown := make(chan struct{}), make(chan struct{})
				old.scaleSetListeners[types.NamespacedName{Namespace: "team-a", Name: "set"}] =
					&scaleSetListenerHandle{cancel: func() { close(teardown) }, done: tornDown}
				go func() {
					defer close(tornDown)
					<-teardown
					if inTeardown {
						time.Sleep(time.Second)
						complete(old, 2, "failed")
					}
				}()
				if !inTeardown {
					complete(old, 2, "failed")
				}
				start := time.Now()
				<-old.stopListeners()
				exited.Store(true)
				assert.LessOrEqual(t, time.Since(start), time.Second, "the exit waits out no pairing delay")

				<-complete(process(store), 3, "succeeded")
				assert.Equal(t, 1, testutil.CollectAndCount(flaky), "the third attempt's pass is a flaky job")
				// The old process's goroutines end, where the exit left any.
				time.Sleep(time.Minute)
			})
		})
	}
}
