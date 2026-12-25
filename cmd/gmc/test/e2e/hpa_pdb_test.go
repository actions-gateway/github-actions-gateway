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

	setFloor := func(n int) {
		GinkgoHelper()
		_, err := utils.Run(exec.Command("kubectl", "patch", "egressproxies.actions-gateway.com", tenant.EgressProxyName(),
			"-n", tenantNS, "--type=merge", "-p", fmt.Sprintf(`{"spec":{"minReplicas":%d}}`, n)))
		Expect(err).NotTo(HaveOccurred())
	}
	waitForPDB := func(jsonpath, want string) {
		GinkgoHelper()
		Eventually(func(g Gomega) {
			out, err := utils.Run(exec.Command("kubectl", "get", "pdb", proxyName, "-n", tenantNS, "-o", "jsonpath="+jsonpath))
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(out).To(Equal(want), "PDB %s", jsonpath)
		}, 5*time.Minute, 2*time.Second).Should(Succeed())
	}
	proxyPodNames := func() string {
		GinkgoHelper()
		out, err := utils.Run(exec.Command("kubectl", "get", "pods", "-n", tenantNS, "-l", tenant.ProxyPodSelector(),
			"--field-selector=status.phase=Running", "-o", "jsonpath={.items[*].metadata.name}"))
		Expect(err).NotTo(HaveOccurred())
		return out
	}
	evict := func(pod string) (string, error) {
		cmd := exec.Command("kubectl", "create", "--raw",
			fmt.Sprintf("/api/v1/namespaces/%s/pods/%s/eviction", tenantNS, pod), "-f", "-")
		cmd.Stdin = strings.NewReader(fmt.Sprintf(
			`{"apiVersion":"policy/v1","kind":"Eviction","metadata":{"name":"%s","namespace":"%s"}}`, pod, tenantNS))
		return utils.Run(cmd)
	}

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

	// Runs while the pool still has its one-replica floor.
	It("E2E_GMC_PDBAdmitsEvictionOfALoneProxy: a one-replica pool does not block a drain", func() {
		waitForPDB("{.spec.maxUnavailable}/{.status.currentHealthy}/{.status.disruptionsAllowed}", "1/1/1")
		out, err := evict(strings.TrimSpace(proxyPodNames()))
		Expect(err).NotTo(HaveOccurred(), "evicting the only proxy should be admitted: %s", out)
		utils.WaitForDeploymentReady(tenantNS, proxyName, 3*time.Minute)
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
		// HPA. Why 15s: docs/development/testing.md § End-to-end tests, "The HPA
		// spec's hands-off window".
		By("asserting the reconciler leaves the HPA's replica count alone")
		Consistently(func(g Gomega) {
			cmd := exec.Command("kubectl", "get", "deployment", proxyName,
				"-n", tenantNS, "-o", "jsonpath={.spec.replicas}")
			out, err := utils.Run(cmd)
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(out).To(Equal("2"), "reconciler reverted the HPA's scale-out (Q283)")
		}, 15*time.Second, 2*time.Second).Should(Succeed())
	})

	It("E2E_GMC_PDBPreventsEvictionBelowMinAvailable: PDB refuses to evict the last ready proxy of a pool of two",
		Label("multi-node"), func() {
			By("holding the pool at two ready proxies")
			setFloor(2)
			DeferCleanup(setFloor, 1)
			waitForPDB("{.spec.minAvailable}/{.status.currentHealthy}/{.status.disruptionsAllowed}", "1/2/1")

			// The API server spends the budget as it admits the first eviction, so the
			// second is refused whether or not a replacement pod is already starting.
			pods := strings.Fields(proxyPodNames())
			Expect(len(pods)).To(BeNumerically(">=", 2))
			out, err := evict(pods[0])
			Expect(err).NotTo(HaveOccurred(), "the first eviction should be admitted: %s", out)
			out, err = evict(pods[1])
			Expect(err).To(HaveOccurred(), "the second eviction should be refused")
			Expect(out).To(ContainSubstring("TooManyRequests"))

			utils.WaitForDeploymentReady(tenantNS, proxyName, 3*time.Minute)
		})
})
