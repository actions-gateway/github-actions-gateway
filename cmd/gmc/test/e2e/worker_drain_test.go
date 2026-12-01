//go:build e2e
// +build e2e

package e2e

import (
	"encoding/json"
	"fmt"
	"os/exec"
	"sort"
	"strconv"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/actions-gateway/github-actions-gateway/gmc/test/utils"
)

// E2E_AGC_WorkerNodeDrain measures what a real `kubectl drain` does to a
// scheduled worker pod object, which is all the AGC's eviction detection reads. A
// drain cordons the node and POSTs each pod's eviction subresource, and an
// admitted eviction is a graceful DELETE, not the kubelet's Failed/Evicted. The
// envtest half (cmd/agc/internal/controller/integration/drain_eviction_test.go)
// has no kubelet, so there a worker pod has no node to drain.
//
// # Why the drained pod is deliberately held Pending
//
// The worker pod here never starts its container: its image cannot be pulled, so
// it is *scheduled* (it has a nodeName, and a drain evicts it) and stays Pending
// indefinitely, holding its worker slot until the drain removes it. That is the
// only way to make the drain the cause of the pod's removal at this tier. A
// worker pod running the real runner image against fakegithub exits on its own
// within seconds, because fakegithub's synthetic payload is not a job the runner
// can execute, so a drain aimed at it would land on a pod that had already failed
// by itself, and "no rerun fired" would be measuring the runner's exit.
//
// The cost: this spec does not exercise the wrapper's SIGTERM relay, because
// there is no live container to signal. The wrapper unit tests cover that half,
// and its end-to-end form needs a real GitHub job to report.
//
// A never-started worker also sits on the unrecovered side of drained-worker
// recovery. A real kubelet publishes a transient Failed-with-deletionTimestamp
// even for it, so recovery additionally requires a recorded container exit that
// the mark predates; this worker has none, so "no rerun fired" is the correct
// assertion. Design boundary: docs/design/04-operational-flows.md § Which
// disruptions are recovered, and which are not; operator-facing:
// docs/operations/troubleshooting.md, "Draining a Worker Auto-Re-Runs the Jobs It
// Interrupts".
//
// Serial because it cordons a node; multi-node because a cordoned node must leave
// somewhere for the cluster's other workloads to live.
var _ = Describe("E2E_AGC_WorkerNodeDrain", Ordered, Serial, Label("multi-node"), func() {
	const (
		tenantNS   = "tenant-drain"
		agName     = "drainprobe-ag"
		secretName = "github-app-secret" //nolint:gosec // G101: the NAME of a Kubernetes Secret object, not a credential value.

		// unpullableImage holds the worker pod scheduled-but-Pending for as long as
		// the spec needs it (see the package-level note above). `.invalid` is a
		// reserved TLD, so the pull can never succeed — the same seam
		// E2E_AGC_WorkerPodLifecycle uses for its stuck-Pending arm.
		unpullableImage = "registry.invalid/drain-probe-runner:none"
		// pendingDeadline must outlast the whole spec: the stuck-Pending reaper deletes a
		// stuck-Pending worker once it elapses, and a reaped pod would remove the
		// drain's subject before the drain ran.
		pendingDeadline = "30m"
	)

	var (
		drainPFCmd  *exec.Cmd
		drainedNode string
	)

	tenant := utils.RunnerTenant(tenantNS, agName, secretName, unpullableImage).
		WithLifecycle("30m", pendingDeadline)
	agcName, rsName := tenant.AGCName(), tenant.RunnerSetName(0)

	BeforeAll(func() {
		utils.CreateNamespace(tenantNS, nil)
		utils.CreateGitHubAppSecret(tenantNS, secretName, 12345, 67890, testRSAKeyPEM)
		utils.ApplyFakegithubEgressNetworkPolicy(tenantNS)

		// ApplyWithWebhookRetry, not Apply: a Serial spec can be the first CR applied
		// after the GMC rollout, before its validating webhook is serving, and the
		// bare apply then fails with a webhook context-deadline rather than anything
		// this spec is about.
		tenant.ApplyWithWebhookRetry()

		By("waiting for the AGC to be ready and fully reconciled")
		utils.WaitForDeploymentReady(tenantNS, agcName, 4*time.Minute)
		utils.WaitForRunnerSetReconciled(tenantNS, 4*time.Minute)

		drainPFCmd = startFakegithubPortForward(19890)
	})

	AfterEach(func() {
		if CurrentSpecReport().Failed() {
			utils.DumpAGCSessionDiagnostics(tenantNS, agcName, infraNamespace, fakegithubServiceName)
		}
	})

	AfterAll(func() {
		// Uncordon first and unconditionally: leaving a node unschedulable would
		// strand every suite that runs after this one, including this suite's own
		// teardown pods.
		if drainedNode != "" {
			By("uncordoning " + drainedNode)
			out, err := utils.Run(exec.Command("kubectl", "uncordon", drainedNode))
			if err != nil {
				_, _ = fmt.Fprintf(GinkgoWriter, "uncordon %s failed: %v\n%s\n", drainedNode, err, out)
			}
		}
		if drainPFCmd != nil && drainPFCmd.Process != nil {
			_ = drainPFCmd.Process.Kill()
		}
		utils.DeleteActionsGatewayCR(tenantNS, agName)
		utils.DeleteNamespace(tenantNS)
	})

	It("E2E_AGC_DrainedWorkerGetsNoAutomaticRerun: a drained worker pod is deleted, never Evicted, and triggers no rerun", func() {
		By("confirming a rerun would be observable if one fired")
		// The whole spec turns on an absence, so the way it could be observed has to
		// be checked first. The AGC builds the rerun-failed-jobs URL from
		// GITHUB_API_BASE_URL; if that did not point at fakegithub, a rerun would
		// leave for the real api.github.com and fakegithub would report zero no
		// matter what the drain did.
		Expect(agcEnvValue(tenantNS, agcName, "GITHUB_API_BASE_URL")).To(ContainSubstring(fakegithubServiceName),
			"the AGC must address fakegithub for REST calls, or an absent rerun proves nothing")

		By("enqueuing a job on this tenant's own scale set")
		// The assignment carries the job's workflow run and repository, which is the
		// identity recovery needs; without it no rerun could fire regardless of the
		// drain, and the measurement would be vacuous. The run is this spec's own,
		// which is what scopes the rerun assertion: /control/reruns is process-wide,
		// and another spec's rerun must not be readable as ours.
		waitForScaleSetSession(tenant.ScaleSetName(0))
		job := scaleSetEnqueue(tenant.ScaleSetName(0))
		runID := strconv.FormatInt(job.WorkflowRunID, 10)
		Expect(job.OwnerName).NotTo(BeEmpty(), "the assignment must name the job's repository owner")
		Expect(job.RepositoryName).NotTo(BeEmpty(), "the assignment must name the job's repository")
		Expect(rerunCountForRun(runID)).To(Equal(0),
			"no rerun may exist for this spec's run before the spec has done anything")

		By("waiting for the worker pod to be scheduled onto a node")
		var podName string
		Eventually(func(g Gomega) {
			podName, drainedNode = workerPodAndNode(g, tenantNS, rsName)
			g.Expect(podName).NotTo(BeEmpty(), "no worker pod yet")
			g.Expect(drainedNode).NotTo(BeEmpty(), "worker pod %s is not scheduled yet", podName)
		}, 4*time.Minute, 1*time.Second).Should(Succeed())
		// AddReportEntry, not GinkgoWriter: this spec exists to produce a measurement,
		// and GinkgoWriter output is discarded on a passing spec — exactly the run
		// whose numbers we want. Report entries survive into the suite output and the
		// JUnit report either way.
		AddReportEntry("Q421 drained worker pod", podName+" on node "+drainedNode)

		By("confirming the drain's subject is a live worker, not one that already ended")
		// The load-bearing precondition. If the pod had reached a terminal phase on
		// its own, the drain would be evicting a corpse and every assertion below
		// would be about the runner's exit rather than the drain.
		Expect(podPhase(tenantNS, podName)).To(Equal("Pending"),
			"the worker pod must still be live when the drain starts")

		By("recording the node-disruption-safety annotations the AGC stamped")
		// The AGC marks every worker pod safe-to-evict=false / do-not-disrupt so
		// autoscalers and deschedulers leave a mid-job worker alone. `kubectl drain`
		// honours none of them — they are advisory to those controllers only — which
		// is exactly why the drain path needs its own answer rather than inheriting
		// theirs.
		safeToEvict := podAnnotation(tenantNS, podName, "cluster-autoscaler.kubernetes.io/safe-to-evict")
		AddReportEntry("Q421 safe-to-evict annotation on the drained worker", safeToEvict)
		Expect(safeToEvict).To(Equal("false"),
			"worker pods must carry the disruption-safety marker, or this spec is not draining a normally-protected pod")

		By("sampling the worker pod's phase/reason across the drain")
		// The measurement itself. An eviction is not instantaneous — the kubelet gets
		// a grace period — so the pod may publish a terminal phase before the object
		// is removed. Which phase (and with what reason) is exactly what decides
		// whether recovery could fire, and it is only visible while it is happening.
		observed := newPhaseRecorder(tenantNS, podName)
		stopSampling := observed.start(200 * time.Millisecond)

		By("cordoning the node and draining this tenant's worker pods off it")
		// A real `kubectl drain`, scoped by --pod-selector to this RunnerSet's workers:
		// an unscoped drain would also evict the GMC, cert-manager and fakegithub and
		// destabilise every spec that follows, and the per-pod action is identical.
		// --force is required because kubectl cannot resolve a RunnerSet CR as a known
		// controller kind; an operator draining a node with workers on it needs it too.
		drainOut, drainErr := utils.Run(exec.Command("kubectl", "drain", drainedNode,
			"--pod-selector", "actions-gateway.com/runner-set="+rsName,
			"--ignore-daemonsets",
			"--delete-emptydir-data",
			"--force",
			"--timeout=3m",
		))
		AddReportEntry("Q421 kubectl drain output", drainOut)
		Expect(drainErr).NotTo(HaveOccurred(), "drain must complete: %s", drainOut)

		By("waiting for the worker pod to be gone")
		Eventually(func(g Gomega) {
			out, err := utils.Run(exec.Command("kubectl", "get", "pod", podName,
				"-n", tenantNS, "--ignore-not-found", "-o", "name"))
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(strings.TrimSpace(out)).To(BeEmpty(), "worker pod %s still exists", podName)
		}, 2*time.Minute, 1*time.Second).Should(Succeed())

		stopSampling()
		seq := observed.sequence()
		AddReportEntry("Q421 observed pod phase/reason sequence", strings.Join(seq, " -> "))

		By("asserting the drained pod never took the shape recovery acts on")
		Expect(seq).NotTo(BeEmpty(), "the sampler saw nothing; the measurement did not run")
		Expect(seq).NotTo(ContainElement("Failed/Evicted"),
			"a drained worker reached PodFailed/Evicted — the kubelet-eviction shape. "+
				"That contradicts the premise Q417 scoped eviction detection on, and means "+
				"the drain path DOES reach recovery: re-read the experiment before trusting either")

		By("asserting no automatic rerun was requested for this run")
		// Eviction recovery waits out evictionRetryDelay before calling GitHub, so a
		// rerun that was going to fire needs room to appear. Consistently is the
		// right assertion shape here: the claim is that none ever arrives.
		Consistently(func(g Gomega) {
			g.Expect(rerunCountForRun(runID)).To(Equal(0),
				"a drained worker triggered an automatic rerun; the AGC now recovers the drain path "+
					"and this experiment's premise (and Q417's) needs revisiting")
		}, 45*time.Second, 3*time.Second).Should(Succeed())
	})
})

// agcEnvValue reads one env var off an AGC Deployment's manager container —
// a v2 per-gateway "<gw>-agc" Deployment.
func agcEnvValue(ns, deploy, name string) string {
	GinkgoHelper()
	out, err := utils.Run(exec.Command("kubectl", "get", "deployment", deploy,
		"-n", ns,
		"-o", fmt.Sprintf("jsonpath={.spec.template.spec.containers[0].env[?(@.name=='%s')].value}", name),
	))
	Expect(err).NotTo(HaveOccurred())
	return strings.TrimSpace(out)
}

// agcPodIdentity returns the UIDs of an AGC Deployment's pods, sorted and joined —
// the identity of the control-plane process(es) a test is running against. A change
// between two reads means the AGC that observed an event is gone, and any in-process
// state it held (a delayed re-run, an in-flight session) went with it.
func agcPodIdentity(ns, deploy string) string {
	GinkgoHelper()
	out, err := utils.Run(exec.Command("kubectl", "get", "pods",
		"-n", ns, "-l", "app="+deploy,
		"-o", "jsonpath={range .items[*]}{.metadata.uid}{\"\\n\"}{end}"))
	Expect(err).NotTo(HaveOccurred())
	uids := strings.Fields(out)
	sort.Strings(uids)
	return strings.Join(uids, ",")
}

// podPhase returns a pod's current .status.phase.
func podPhase(ns, name string) string {
	GinkgoHelper()
	out, err := utils.Run(exec.Command("kubectl", "get", "pod", name,
		"-n", ns, "-o", "jsonpath={.status.phase}"))
	Expect(err).NotTo(HaveOccurred())
	return strings.TrimSpace(out)
}

// podAnnotation returns one annotation off a pod, or "" when it is absent.
func podAnnotation(ns, name, key string) string {
	GinkgoHelper()
	out, err := utils.Run(exec.Command("kubectl", "get", "pod", name,
		"-n", ns, "-o", fmt.Sprintf("jsonpath={.metadata.annotations['%s']}", strings.ReplaceAll(key, ".", `\.`))))
	Expect(err).NotTo(HaveOccurred())
	return strings.TrimSpace(out)
}

// workerPodAndNode returns the first worker pod of RunnerSet rsName in ns and the
// node it is bound to (empty while unscheduled).
func workerPodAndNode(g Gomega, ns, rsName string) (podName, nodeName string) {
	out, err := utils.Run(exec.Command("kubectl", "get", "pods",
		"-n", ns,
		"-l", "actions-gateway.com/runner-set="+rsName,
		"-o", "jsonpath={.items[0].metadata.name} {.items[0].spec.nodeName}",
	))
	g.Expect(err).NotTo(HaveOccurred())
	fields := strings.Fields(out)
	if len(fields) > 0 {
		podName = fields[0]
	}
	if len(fields) > 1 {
		nodeName = fields[1]
	}
	return podName, nodeName
}

// rerunCountForRun reports how many rerun-failed-jobs calls fakegithub has
// accepted (201) for the given workflow run. Filtering by run rather than
// reading the global count is what makes the assertion this spec's own.
func rerunCountForRun(runID string) int {
	GinkgoHelper()
	out := fakegithubControlRequest(nil, "GET", "/control/reruns?run=%2Fruns%2F"+runID+"%2F", nil)
	var result struct {
		Count int `json:"count"`
	}
	Expect(json.Unmarshal([]byte(out), &result)).To(Succeed(), "parse reruns response: %s", out)
	return result.Count
}

// waitForRerun polls until a rerun-failed-jobs call has landed for runID, and
// reports whether one did inside timeout. It returns rather than asserting, so a
// caller can tell a re-run that is genuinely missing from one whose recovery was
// invalidated by something the spec does not control.
func waitForRerun(runID string, timeout, interval time.Duration) bool {
	GinkgoHelper()
	deadline := time.Now().Add(timeout)
	for {
		if rerunCountForRun(runID) >= 1 {
			return true
		}
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(interval)
	}
}

// refusedRerunCountForRun reports how many rerun-failed-jobs calls fakegithub
// refused with the 403 still-running answer for the given run — the run must
// have been marked non-concluded via setRunConcluded.
func refusedRerunCountForRun(runID string) int {
	GinkgoHelper()
	out := fakegithubControlRequest(nil, "GET", "/control/reruns?run=%2Fruns%2F"+runID+"%2F", nil)
	var result struct {
		RefusedCount int `json:"refusedCount"`
	}
	Expect(json.Unmarshal([]byte(out), &result)).To(Succeed(), "parse reruns response: %s", out)
	return result.RefusedCount
}

// setRunConcluded marks a workflow run (non-)concluded on fakegithub: a
// non-concluded run refuses rerun-failed-jobs with 403 "This workflow is
// already running", the answer real GitHub gives until it concludes the
// original run.
func setRunConcluded(runID string, concluded bool) {
	GinkgoHelper()
	fakegithubControlRequest(nil, "POST",
		fmt.Sprintf("/control/runstate?run=%s&concluded=%t", runID, concluded), nil)
}

// phaseRecorder samples a pod's phase/reason on an interval and keeps the
// distinct values in the order they were first seen. A drain is a window, not an
// instant: the interesting states exist only while it is in flight, so they have
// to be captured as they happen rather than read afterwards from a pod that no
// longer exists.
type phaseRecorder struct {
	namespace string
	podName   string
	jsonPath  string
	seen      chan string
	done      chan struct{}
}

func newPhaseRecorder(namespace, podName string) *phaseRecorder {
	return newFieldRecorder(namespace, podName, "{.status.phase}/{.status.reason}")
}

// newFieldRecorder is newPhaseRecorder over an arbitrary jsonpath, for a spec that
// needs a different projection of the same "sample it while it is happening"
// behaviour — the graceful-deletion spec samples the deletionTimestamp alongside the phase, because
// whether one is set at the moment a terminal phase is published is exactly what
// distinguishes a disrupted worker from a job that failed on its own.
func newFieldRecorder(namespace, podName, jsonPath string) *phaseRecorder {
	return &phaseRecorder{
		namespace: namespace,
		podName:   podName,
		jsonPath:  jsonPath,
		// Buffered well past the number of samples a drain window produces, so a
		// sample is never dropped and never blocks the sampler.
		seen: make(chan string, 4096),
		done: make(chan struct{}),
	}
}

// start begins sampling and returns a function that stops it and blocks until the
// sampling goroutine has exited.
func (r *phaseRecorder) start(interval time.Duration) func() {
	stopped := make(chan struct{})
	go func() {
		defer close(r.done)
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-stopped:
				return
			case <-ticker.C:
				out, err := utils.Run(exec.Command("kubectl", "get", "pod", r.podName,
					"-n", r.namespace, "--ignore-not-found",
					"-o", "jsonpath="+r.jsonPath,
				))
				if err != nil {
					continue
				}
				if s := strings.TrimSpace(out); s != "" {
					select {
					case r.seen <- s:
					default:
					}
				}
			}
		}
	}()
	return func() {
		close(stopped)
		<-r.done
	}
}

// sequence returns the distinct phase/reason values in first-seen order. Call it
// only after the stop function returned by start has run.
func (r *phaseRecorder) sequence() []string {
	close(r.seen)
	var out []string
	seen := map[string]bool{}
	for s := range r.seen {
		if !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	return out
}
