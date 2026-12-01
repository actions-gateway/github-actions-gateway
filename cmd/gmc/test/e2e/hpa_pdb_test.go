//go:build e2e
// +build e2e

package e2e

import (
	"fmt"
	"os/exec"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/actions-gateway/github-actions-gateway/gmc/test/utils"
)

var _ = Describe("E2E_GMC_HPA_PDB", Ordered, Serial, func() {
	const (
		tenantNS   = "tenant-hpa-pdb"
		agName     = "test-ag"
		secretName = "github-app-secret" //nolint:gosec // G101: the NAME of a Kubernetes Secret object, not a credential value.
	)

	tenant := utils.BaseTenant(tenantNS, agName, secretName)
	proxyName := tenant.ProxyName()

	BeforeAll(func() {
		utils.CreateNamespace(tenantNS, nil)
		utils.CreateGitHubAppSecret(tenantNS, secretName, 33333, 44444, testRSAKeyPEM)
		tenant.ApplyWithWebhookRetry()
		utils.WaitForDeploymentReady(tenantNS, proxyName, 4*time.Minute)
	})

	AfterAll(func() {
		utils.DeleteActionsGatewayCR(tenantNS, agName)
		utils.DeleteNamespace(tenantNS)
	})

	SetDefaultEventuallyTimeout(5 * time.Minute)
	SetDefaultEventuallyPollingInterval(2 * time.Second)

	It("E2E_GMC_HPAExists: HPA is present and references the proxy deployment", func() {
		By("checking HPA target reference")
		cmd := exec.Command("kubectl", "get", "hpa", proxyName,
			"-n", tenantNS,
			"-o", "jsonpath={.spec.scaleTargetRef.name}",
		)
		out, err := utils.Run(cmd)
		Expect(err).NotTo(HaveOccurred())
		Expect(out).To(Equal(proxyName))
	})

	// The floor is driven through the EgressProxy CR, never by patching the HPA's
	// spec.minReplicas. The GMC owns the HPA's whole spec and reconciles on every
	// proxy Deployment event, so the HPA's own scale-out would trigger the reconcile
	// that resets a patched floor to 1. desiredReplicas==2 would then hold only until
	// the HPA's next sync, a window no longer Eventually can reopen.
	It("E2E_GMC_HPADrivesScaleUp: HPA drives proxy Deployment replica count", func() {
		// The HPA controller only enforces minReplicas when it can read metrics.
		// Wait for ScalingActive=True before patching so the HPA is guaranteed to act.
		By("waiting for HPA to be scaling-active (metrics available)")
		Eventually(func(g Gomega) {
			cmd := exec.Command("kubectl", "get", "hpa", proxyName,
				"-n", tenantNS, "-o",
				`jsonpath={.status.conditions[?(@.type=="ScalingActive")].status}`)
			out, err := utils.Run(cmd)
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(out).To(Equal("True"), "HPA not yet scaling-active")
		}, 5*time.Minute, 10*time.Second).Should(Succeed())

		By("raising EgressProxy spec.minReplicas to 2 to trigger scale-up")
		cmd := exec.Command("kubectl", "patch", "egressproxies.actions-gateway.com", tenant.EgressProxyName(),
			"-n", tenantNS, "--type=merge", "-p", `{"spec":{"minReplicas":2}}`)
		_, err := utils.Run(cmd)
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(func() {
			cmd := exec.Command("kubectl", "patch", "egressproxies.actions-gateway.com", tenant.EgressProxyName(),
				"-n", tenantNS, "--type=merge", "-p", `{"spec":{"minReplicas":1}}`)
			_, _ = utils.Run(cmd)
		})

		// On failure, dump the HPA so a future flake is diagnosable rather than
		// a blind timeout — distinguishes "controller never reconciled" from
		// "scaled but we asserted the wrong field".
		DeferCleanup(func() {
			if CurrentSpecReport().Failed() {
				cmd := exec.Command("kubectl", "describe", "hpa", proxyName, "-n", tenantNS)
				if out, derr := utils.Run(cmd); derr == nil {
					_, _ = fmt.Fprintf(GinkgoWriter, "HPA state at failure:\n%s\n", out)
				}
			}
		})

		By("waiting for the GMC to propagate the floor to the HPA")
		Eventually(func(g Gomega) {
			cmd := exec.Command("kubectl", "get", "hpa", proxyName,
				"-n", tenantNS, "-o", "jsonpath={.spec.minReplicas}")
			out, err := utils.Run(cmd)
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(out).To(Equal("2"), "GMC has not propagated the EgressProxy minReplicas to the HPA yet")
		}, 2*time.Minute, 2*time.Second).Should(Succeed())

		// minReplicas is a hard floor the HPA enforces independent of metric readings, so
		// the scale-up is deterministic once the controller reconciles; only its sync
		// latency varies. desiredReplicas is asserted, not currentReplicas, which needs
		// the pod to start, and it may stay Pending on a constrained cluster.
		By("waiting for HPA desiredReplicas to reach 2")
		Eventually(func(g Gomega) {
			cmd := exec.Command("kubectl", "get", "hpa", proxyName,
				"-n", tenantNS, "-o", "jsonpath={.status.desiredReplicas}")
			out, err := utils.Run(cmd)
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(out).To(Equal("2"), "HPA desired replicas have not reached 2 yet")
		}, 5*time.Minute, 5*time.Second).Should(Succeed())

		// Regression guard: the reconciler must not claim .spec.replicas back from the
		// HPA. Every proxy pod that reaches Ready re-triggers a reconcile via the
		// Owns(Deployment) watch, so this window covers many passes.
		//
		// 15s, not 30s: this is a fixed cost paid on every run, inside a Serial spec, so
		// it lands whole on the suite's critical tail. The reconcile rate is what
		// determines whether a revert would be caught, not the wall-clock window, and at
		// 2s polling this samples the Deployment eight times. Widen it if a
		// replica-reclaiming regression ever slips through.
		By("asserting the reconciler leaves the HPA's replica count alone")
		Consistently(func(g Gomega) {
			cmd := exec.Command("kubectl", "get", "deployment", proxyName,
				"-n", tenantNS, "-o", "jsonpath={.spec.replicas}")
			out, err := utils.Run(cmd)
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(out).To(Equal("2"), "reconciler reverted the HPA's scale-out (Q283)")
		}, 15*time.Second, 2*time.Second).Should(Succeed())
	})

	It("E2E_GMC_PDBPreventsEvictionBelowMinAvailable: PDB blocks eviction when at minimum",
		Label("multi-node"), func() {
			By("waiting for proxy deployment to stabilize before eviction")
			utils.WaitForDeploymentReady(tenantNS, proxyName, 2*time.Minute)

			// The preceding spec's DeferCleanup patches the EgressProxy's minReplicas back to
			// 1, and the HPA's scale-down from 2 runs asynchronously. Between reading a pod
			// name and evicting it the ReplicaSet controller may terminate that pod, which
			// surfaces as NotFound instead of the PDB's 429. WaitForDeploymentReady does not
			// close the race (it checks readyReplicas != 0 only), so the {fetch pod name,
			// attempt eviction} pair is retried until it lands on the PDB rejection or a
			// successful eviction.
			By("evicting a proxy pod and asserting PDB outcome (retries on transient NotFound)")
			var evictionSucceeded bool
			Eventually(func(g Gomega) {
				podName := getPodName(tenantNS, tenant.ProxyPodSelector())
				g.Expect(podName).NotTo(BeEmpty(), "no proxy pod found yet")

				evictJSON := fmt.Sprintf(`{"apiVersion":"policy/v1","kind":"Eviction","metadata":{"name":"%s","namespace":"%s"}}`,
					podName, tenantNS)
				cmd := exec.Command("kubectl", "create", "--raw",
					fmt.Sprintf("/api/v1/namespaces/%s/pods/%s/eviction", tenantNS, podName),
					"-f", "-",
				)
				cmd.Stdin = strings.NewReader(evictJSON)
				out, err := utils.Run(cmd)
				if err == nil {
					// Eviction succeeded — acceptable when an extra replica
					// still satisfied minAvailable=1. Recovery is verified
					// after the Eventually loop exits.
					evictionSucceeded = true
					return
				}
				// Anything other than TooManyRequests is treated as transient
				// (NotFound from a Terminating pod, occasional 5xx, etc.) and
				// retried until the deployment settles.
				g.Expect(out).To(ContainSubstring("TooManyRequests"),
					"expected PDB to reject eviction with 429 TooManyRequests, got transient error: %s", out)
			}, 2*time.Minute, 1*time.Second).Should(Succeed())

			if evictionSucceeded {
				By("eviction succeeded — verify deployment recovered")
				utils.WaitForDeploymentReady(tenantNS, proxyName, 3*time.Minute)
			}
		})
})
