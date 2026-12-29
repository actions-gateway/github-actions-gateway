//go:build e2e
// +build e2e

package utils

import (
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"time"

	// ST1001: the gomega dot-import is the sanctioned ginkgo/gomega idiom — the
	// matcher DSL (Expect/Succeed/HaveOccurred) is designed to read unqualified,
	// and every other e2e file in this tree imports it the same way. Accepted
	// here rather than repo-wide so a dot-import of anything else still fails.
	. "github.com/onsi/gomega" //nolint:revive,staticcheck
)

// ApplyManifest applies a raw YAML manifest by writing it to a temp file and
// running kubectl apply -f. This avoids the stdin limitation of utils.Run which
// uses cmd.CombinedOutput() and does not honour cmd.Stdin.
func ApplyManifest(yaml string) error {
	_, err := ApplyManifestOutput(yaml)
	return err
}

// ApplyManifestOutput applies a raw YAML manifest like ApplyManifest but returns
// kubectl's combined output (stdout+stderr) alongside the error, so callers can
// assert on an admission-webhook rejection message — e.g. to prove the webhook
// ran (its validation text appears) rather than being unreachable (a transport
// error appears). On apply failure Run wraps the output into the error, but the
// returned string carries the raw output verbatim for substring assertions.
func ApplyManifestOutput(yaml string) (string, error) {
	f, err := os.CreateTemp("", "e2e-manifest-*.yaml")
	if err != nil {
		return "", err
	}
	defer func() { _ = os.Remove(f.Name()) }()
	if _, err := f.WriteString(yaml); err != nil {
		return "", err
	}
	// Close before apply, and CHECK it: a failed Close means the manifest was
	// never fully flushed, so kubectl would apply a truncated document and the
	// spec would fail somewhere far from the real cause.
	if err := f.Close(); err != nil {
		return "", err
	}
	cmd := exec.Command("kubectl", "apply", "-f", f.Name())
	return Run(cmd)
}

// webhookTransportErrorRe matches the apiserver's error text when it could not
// COMPLETE a call to an admission webhook — a transport-level failure (the
// webhook Service had no ready endpoint for the picked pod, its TLS listener was
// mid-restart, or the POST outran its per-call deadline) — as opposed to the
// webhook running and DENYING the request. The apiserver emits these phrases
// only for the unreachable case; a genuine rejection reads
// `admission webhook "…" denied the request: …` and matches none of them. The
// signatures mirror manager_np_test.go's admission-reachability probe.
var webhookTransportErrorRe = regexp.MustCompile(
	`(?i)failed calling webhook|failed to call webhook|context deadline exceeded|` +
		`connection refused|no route to host|no endpoints available`)

// ApplyManifestWithWebhookRetry applies a manifest that triggers the GMC
// admission webhooks, retrying ONLY while the apiserver reports it could not
// reach the webhook: under the parallel suite a single webhook POST can hit
// `context deadline exceeded` with the GMC pod Ready, and failurePolicy: Fail
// turns that one stall into a hard failure.
//
// A webhook DENIAL, or any non-transport error, is returned on the first attempt.
// kubectl apply is idempotent, so re-applying objects an earlier attempt created
// is safe. A persistent outage surfaces the last transport error once the bounded
// budget elapses.
func ApplyManifestWithWebhookRetry(yaml string) error {
	const (
		budget = 90 * time.Second
		gap    = 3 * time.Second
	)
	deadline := time.Now().Add(budget)
	for {
		err := ApplyManifest(yaml)
		if err == nil || !webhookTransportErrorRe.MatchString(err.Error()) {
			return err
		}
		if !time.Now().Before(deadline) {
			return err
		}
		time.Sleep(gap)
	}
}

// CreateNamespace creates a namespace and applies the given labels.
//
// It stamps the actions-gateway.com/tenant=managed marker the GMC admission
// policies require (cmd/gmc/config/admission-policy/): without it the GMC
// reconcile is denied at the PSA-stamping step and provisions nothing. A caller
// may override the marker by passing it in labels, or drop it with
// UnlabelNamespace.
func CreateNamespace(name string, labels map[string]string) {
	cmd := exec.Command("kubectl", "create", "namespace", name, "--dry-run=client", "-o", "yaml")
	yaml, err := Run(cmd)
	Expect(err).NotTo(HaveOccurred(), "generate namespace yaml")
	Expect(ApplyManifest(yaml)).To(Succeed(), "apply namespace %s", name)

	merged := map[string]string{"actions-gateway.com/tenant": "managed"}
	for k, v := range labels {
		merged[k] = v
	}
	for k, v := range merged {
		cmd = exec.Command("kubectl", "label", "--overwrite", "namespace", name, fmt.Sprintf("%s=%s", k, v))
		_, err = Run(cmd)
		Expect(err).NotTo(HaveOccurred(), "label namespace %s", name)
	}
}

// UnlabelNamespace removes the given label keys from a namespace. A control
// namespace that must stay outside every tenant selector calls it after
// CreateNamespace to drop the markers that function stamps.
func UnlabelNamespace(name string, keys ...string) {
	for _, k := range keys {
		cmd := exec.Command("kubectl", "label", "namespace", name, k+"-")
		_, err := Run(cmd)
		Expect(err).NotTo(HaveOccurred(), "unlabel %s on namespace %s", k, name)
	}
}

// DeleteNamespace deletes a namespace, ignoring not-found errors.
func DeleteNamespace(name string) {
	cmd := exec.Command("kubectl", "delete", "namespace", name, "--ignore-not-found", "--wait=false")
	_, _ = Run(cmd)
}

// CreateGitHubAppSecret creates a Kubernetes Secret with GitHub App credentials
// in the given namespace. The privateKeyPEM must be a valid RSA PEM block.
//
// The key goes through a temp file and --from-file, never --from-literal: Run
// echoes every command's argv to the GinkgoWriter and into failure messages, and
// the live-GitHub tier passes a live App key
// (docs/development/testing.md § End-to-end tests).
func CreateGitHubAppSecret(ns, name string, appID, installID int64, privateKeyPEM []byte) {
	// CreateTemp opens at 0600, so the PEM is never world-readable on disk.
	keyFile, err := os.CreateTemp("", "e2e-github-app-key-*.pem")
	Expect(err).NotTo(HaveOccurred(), "create temp file for GitHub App private key")
	defer func() { _ = os.Remove(keyFile.Name()) }()
	_, err = keyFile.Write(privateKeyPEM)
	Expect(err).NotTo(HaveOccurred(), "write GitHub App private key")
	// Closed before kubectl reads it, and CHECKED for the same reason
	// ApplyManifest checks: an unflushed write would hand kubectl a truncated
	// PEM, and the failure would surface far from the real cause.
	Expect(keyFile.Close()).To(Succeed(), "close GitHub App private key file")

	cmd := exec.Command("kubectl", "create", "secret", "generic", name,
		"-n", ns,
		fmt.Sprintf("--from-literal=appId=%d", appID),
		fmt.Sprintf("--from-literal=installationId=%d", installID),
		"--from-file=privateKey="+keyFile.Name(),
		"--dry-run=client", "-o", "yaml",
	)
	yaml, err := Run(cmd)
	Expect(err).NotTo(HaveOccurred(), "generate secret yaml")
	Expect(ApplyManifest(yaml)).To(Succeed(), "create secret %s/%s", ns, name)
}

// ApplyFakegithubEgressNetworkPolicy stamps an additive NetworkPolicy that lets
// workload-labeled pods in `ns` reach the fakegithub Service in the e2e-infra
// namespace on port 8080.
//
// The GMC's workload NetworkPolicy restricts port-8080 egress to the proxy pods,
// and the e2e AGC reaches fakegithub directly (NO_PROXY includes
// `svc.cluster.local`), so without this policy no broker session registers.
// NetworkPolicies are additive, so the deny-by-default for everything else stands.
func ApplyFakegithubEgressNetworkPolicy(ns string) {
	manifest := fmt.Sprintf(`apiVersion: networking.k8s.io/v1
kind: NetworkPolicy
metadata:
  name: e2e-fakegithub-egress
  namespace: %s
spec:
  podSelector:
    matchLabels:
      actions-gateway/component: workload
  policyTypes: [Egress]
  egress:
  - to:
    - namespaceSelector:
        matchLabels:
          kubernetes.io/metadata.name: e2e-infra
      podSelector:
        matchLabels:
          app: fakegithub
    ports:
    - port: 8080
      protocol: TCP
`, ns)
	Expect(ApplyManifest(manifest)).To(Succeed(), "apply fakegithub egress NP in %s", ns)
}

// DeleteRunnerSet deletes the RunnerSet name in ns, or every one there when name is "", and
// waits for it. It turns the drain off first: a delete otherwise waits for the set's jobs,
// and for a minute with none.
func DeleteRunnerSet(ns, name string) (string, error) {
	names := []string{name}
	if name == "" {
		out, err := Run(exec.Command("kubectl", "get", "runnersets.actions-gateway.com", "-n", ns,
			"-o", `jsonpath={range .items[*]}{.metadata.name}{"\n"}{end}`))
		if err != nil {
			return out, err
		}
		names = strings.Fields(out)
	}
	for _, name := range names {
		if out, err := Run(exec.Command("kubectl", "patch", "runnersets.actions-gateway.com", name, "-n", ns,
			"--type", "merge", "-p", `{"spec":{"scaleSetDrainTimeout":"0s"}}`)); err != nil && !strings.Contains(out+err.Error(), "NotFound") {
			return out, err
		}
		if out, err := Run(exec.Command("kubectl", "delete", "runnersets.actions-gateway.com", name,
			"-n", ns, "--ignore-not-found", "--timeout=2m")); err != nil {
			return out, err
		}
	}
	return "", nil
}

// DeleteActionsGatewayCR deletes a namespace's RunnerSets and then its
// ActionsGateway, waiting on each so their finalizers clear while the AGC that
// owns them is still running. Gateway-first wedges the namespace in Terminating
// (docs/development/testing.md § End-to-end tests). The RunnerSet delete is
// namespace-wide because every caller tears down its own namespace; timeouts
// prevent hangs if a controller is unavailable.
func DeleteActionsGatewayCR(ns, name string) {
	_, _ = DeleteRunnerSet(ns, "")
	_, _ = Run(exec.Command("kubectl", "delete", "actionsgateways.actions-gateway.com", name,
		"-n", ns, "--ignore-not-found", "--timeout=5m"))
}

// WaitForDeploymentReady waits until a Deployment reaches the desired ready replica count.
func WaitForDeploymentReady(ns, name string, timeout time.Duration) {
	EventuallyWithOffset(1, func(g Gomega) {
		cmd := exec.Command("kubectl", "get", "deployment", name,
			"-n", ns,
			"-o", "jsonpath={.status.readyReplicas}",
		)
		out, err := Run(cmd)
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(out).NotTo(BeEmpty(), "readyReplicas not yet set")
		g.Expect(out).NotTo(Equal("0"), "no ready replicas yet")
	}, timeout, 2*time.Second).Should(Succeed(), "deployment %s/%s not ready", ns, name)
}

// WaitForRunnerSetReconciled waits until at least one RunnerSet in ns has a
// populated .status.observedGeneration and a Ready condition that is not a
// reference-resolution failure (a reason ending in NotFound). The AGC reaches
// that only after its token fetch, agent registration and listener start have
// succeeded, so it is the signal that a broker session is imminent. Deployment
// readiness is a far weaker one and must not gate a session wait:
// docs/development/testing.md § End-to-end tests, "Waiting for the AGC".
func WaitForRunnerSetReconciled(ns string, timeout time.Duration) {
	EventuallyWithOffset(1, func(g Gomega) {
		cmd := exec.Command("kubectl", "get", "runnersets.actions-gateway.com",
			"-n", ns,
			"-o", `jsonpath={range .items[*]}{.status.observedGeneration}{" "}{.status.conditions[?(@.type=="Ready")].reason}{"\n"}{end}`,
		)
		out, err := Run(cmd)
		g.Expect(err).NotTo(HaveOccurred())
		reconciled := false
		for _, line := range GetNonEmptyLines(out) {
			fields := strings.Fields(line)
			if len(fields) == 0 || fields[0] == "0" {
				continue
			}
			if len(fields) > 1 && strings.HasSuffix(fields[1], "NotFound") {
				continue
			}
			reconciled = true
			break
		}
		g.Expect(reconciled).To(BeTrue(), "no RunnerSet in %s has a reconciled status yet: %q", ns, out)
	}, timeout, 2*time.Second).Should(Succeed(), "no RunnerSet in %s reached a reconciled status", ns)
}

// WaitForCondition waits until the given jsonpath expression on a resource equals expectedValue.
func WaitForCondition(resource, ns, name, jsonpath, expectedValue string, timeout time.Duration) {
	EventuallyWithOffset(1, func(g Gomega) {
		cmd := exec.Command("kubectl", "get", resource, name,
			"-n", ns,
			"-o", fmt.Sprintf("jsonpath={%s}", jsonpath),
		)
		out, err := Run(cmd)
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(out).To(Equal(expectedValue),
			"%s/%s %s jsonpath %s: got %q want %q", resource, name, ns, jsonpath, out, expectedValue)
	}, timeout, 3*time.Second).Should(Succeed())
}

// ResourceExists returns true if the named resource exists in ns.
func ResourceExists(resource, ns, name string) bool {
	cmd := exec.Command("kubectl", "get", resource, name, "-n", ns, "--ignore-not-found")
	out, err := Run(cmd)
	if err != nil {
		return false
	}
	return strings.TrimSpace(out) != ""
}
