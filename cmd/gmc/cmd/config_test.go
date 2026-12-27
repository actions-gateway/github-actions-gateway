package main

import (
	"flag"
	"fmt"
	"maps"
	"slices"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/labels"

	v2 "github.com/actions-gateway/github-actions-gateway/api/v2"
	"github.com/actions-gateway/github-actions-gateway/gmc/internal/controller"
)

func fakeGetenv(env map[string]string) func(string) string {
	return func(k string) string { return env[k] }
}

// TestAddFlags verifies the flag surface binds with the documented defaults and
// parses overrides, so the ~25 declarations extracted from main() stay
// test-reachable.
func TestAddFlags(t *testing.T) {
	t.Run("defaults", func(t *testing.T) {
		fs := flag.NewFlagSet("gmc", flag.ContinueOnError)
		f := addFlags(fs)
		if err := fs.Parse(nil); err != nil {
			t.Fatalf("parse: %v", err)
		}
		if f.metricsAddr != "0" {
			t.Errorf("metricsAddr default = %q, want \"0\"", f.metricsAddr)
		}
		if f.probeAddr != ":8081" {
			t.Errorf("probeAddr default = %q, want \":8081\"", f.probeAddr)
		}
		if !f.secureMetrics {
			t.Error("secureMetrics must default to true (secure by default)")
		}
		if f.enableHTTP2 {
			t.Error("enableHTTP2 must default to false (CVE mitigation)")
		}
		if f.enableLeaderElection {
			t.Error("enableLeaderElection must default to false")
		}
		if !f.leaderElectReleaseOnCancel {
			t.Error("leaderElectReleaseOnCancel must default to true")
		}
		if f.leaderElectLeaseDuration != 15*time.Second ||
			f.leaderElectRenewDeadline != 10*time.Second ||
			f.leaderElectRetryPeriod != 2*time.Second {
			t.Errorf("leader-election defaults = %s/%s/%s, want 15s/10s/2s",
				f.leaderElectLeaseDuration, f.leaderElectRenewDeadline, f.leaderElectRetryPeriod)
		}
		if f.fqdnPolicyBackend != string(controller.FQDNBackendNone) {
			t.Errorf("fqdnPolicyBackend default = %q, want %q", f.fqdnPolicyBackend, controller.FQDNBackendNone)
		}
		if f.githubBlobEgress != string(controller.GitHubBlobEgressPublished) || f.additionalGitHubBlobHosts != "" {
			t.Errorf("blob egress defaults = %q/%q, want Published and none", f.githubBlobEgress, f.additionalGitHubBlobHosts)
		}
		if f.webhookCertName != "tls.crt" || f.webhookCertKey != "tls.key" {
			t.Errorf("webhook cert name/key defaults = %q/%q, want tls.crt/tls.key",
				f.webhookCertName, f.webhookCertKey)
		}
		if f.allowFloatingImageTags || f.allowAgcExtraEnv || f.enableTenantServiceMonitors {
			t.Error("dev/test opt-in flags must all default to false")
		}
		if f.allowUncheckedRunnerTemplatePodShape {
			t.Error("--allow-unchecked-runner-template-pod-shape must default to false: the pod-shape rules are on unless the platform opts out")
		}
		if f.controllerWorkerSeparation != string(controller.WorkerSeparationRequired) {
			t.Errorf("controllerWorkerSeparation default = %q, want required", f.controllerWorkerSeparation)
		}
		if f.controlPlanePriorityClass != "" {
			t.Errorf("controlPlanePriorityClass default = %q, want empty: the class must exist, so the chart names it", f.controlPlanePriorityClass)
		}
	})

	t.Run("overrides", func(t *testing.T) {
		fs := flag.NewFlagSet("gmc", flag.ContinueOnError)
		f := addFlags(fs)
		err := fs.Parse([]string{
			"--metrics-secure=false",
			"--enable-http2=true",
			"--leader-elect=true",
			"--allowed-priority-classes=high",
			"--fqdn-policy-backend=cilium",
			"--allow-floating-image-tags=true",
			"--allow-unchecked-runner-template-pod-shape=true",
		})
		if err != nil {
			t.Fatalf("parse: %v", err)
		}
		if f.secureMetrics {
			t.Error("--metrics-secure=false must set secureMetrics false")
		}
		if !f.enableHTTP2 {
			t.Error("--enable-http2=true must set enableHTTP2 true")
		}
		if !f.enableLeaderElection {
			t.Error("--leader-elect=true must set enableLeaderElection true")
		}
		if f.allowedPriorityClasses != "high" {
			t.Errorf("allowedPriorityClasses = %q, want \"high\"", f.allowedPriorityClasses)
		}
		if f.fqdnPolicyBackend != "cilium" {
			t.Errorf("fqdnPolicyBackend = %q, want \"cilium\"", f.fqdnPolicyBackend)
		}
		if !f.allowFloatingImageTags {
			t.Error("--allow-floating-image-tags=true must set the flag")
		}
		if !f.allowUncheckedRunnerTemplatePodShape {
			t.Error("--allow-unchecked-runner-template-pod-shape=true must set the flag")
		}
	})
}

// TestResolveConfig covers the cross-flag validation resolveConfig centralizes:
// the happy path, allowlist disjointness, malformed CIDR/FQDN inputs, and a
// PriorityClassAllowlist watch that needs no POD_NAMESPACE.
func TestResolveConfig(t *testing.T) {
	t.Run("happy path with disjoint allowlists", func(t *testing.T) {
		cfg := &gmcFlags{
			allowedPriorityClasses:      "worker-high",
			allowedInfraPriorityClasses: "infra-high",
			fqdnPolicyBackend:           string(controller.FQDNBackendNone),
		}
		rc, err := resolveConfig(cfg, fakeGetenv(map[string]string{"POD_NAMESPACE": "gmc-system"}))
		if err != nil {
			t.Fatalf("resolveConfig: %v", err)
		}
		if rc.priorityClassAllowlist == nil || rc.infraPriorityClassAllowlist == nil ||
			rc.egressDestinationAllowlist == nil {
			t.Error("allowlists must be constructed")
		}
		if rc.fqdnBackend != controller.FQDNBackendNone {
			t.Errorf("fqdnBackend = %q, want none", rc.fqdnBackend)
		}
		if rc.workerSeparation != controller.WorkerSeparationRequired {
			t.Errorf("workerSeparation = %q, want required for an unset flag", rc.workerSeparation)
		}
		if rc.podNamespace != "gmc-system" {
			t.Errorf("podNamespace = %q, want gmc-system", rc.podNamespace)
		}
		if len(rc.cacheOptions.ByObject) == 0 {
			t.Error("the resolved config must carry the cache scoping")
		}
		if rc.allowUncheckedRunnerTemplatePodShape {
			t.Error("the pod-shape opt-out must stay off when its flag is unset")
		}
		cfg.allowUncheckedRunnerTemplatePodShape = true
		rc, err = resolveConfig(cfg, fakeGetenv(map[string]string{"POD_NAMESPACE": "gmc-system"}))
		if err != nil {
			t.Fatalf("resolveConfig: %v", err)
		}
		if !rc.allowUncheckedRunnerTemplatePodShape {
			t.Error("--allow-unchecked-runner-template-pod-shape must reach the resolved config the webhook is built from")
		}
	})

	t.Run("intersecting priority-class allowlists are rejected", func(t *testing.T) {
		cfg := &gmcFlags{
			allowedPriorityClasses:      "shared,worker",
			allowedInfraPriorityClasses: "shared,infra",
			fqdnPolicyBackend:           string(controller.FQDNBackendNone),
		}
		if _, err := resolveConfig(cfg, fakeGetenv(nil)); err == nil {
			t.Error("a class on both allowlists must fail startup (Q284 priority-inversion guard)")
		}
	})

	t.Run("malformed egress CIDR fails closed", func(t *testing.T) {
		cfg := &gmcFlags{
			allowedEgressCIDRs: "not-a-cidr",
			fqdnPolicyBackend:  string(controller.FQDNBackendNone),
		}
		if _, err := resolveConfig(cfg, fakeGetenv(nil)); err == nil {
			t.Error("a malformed --allowed-egress-cidrs must fail startup")
		}
	})

	t.Run("GitHub blob egress", func(t *testing.T) {
		const host = "productionresultssa999.blob.core.windows.net"
		rc, err := resolveConfig(&gmcFlags{additionalGitHubBlobHosts: host}, fakeGetenv(nil))
		if err != nil {
			t.Fatalf("resolveConfig: %v", err)
		}
		if rc.githubBlobEgress != controller.GitHubBlobEgressPublished {
			t.Errorf("githubBlobEgress = %q, want Published for an unset flag", rc.githubBlobEgress)
		}
		if len(rc.additionalGitHubBlobHosts) != 1 || rc.additionalGitHubBlobHosts[0] != host {
			t.Errorf("additionalGitHubBlobHosts = %q, want [%s]", rc.additionalGitHubBlobHosts, host)
		}
		for _, bad := range []*gmcFlags{
			{githubBlobEgress: "all"},
			{additionalGitHubBlobHosts: "*.blob.core.windows.net"},
		} {
			if _, err := resolveConfig(bad, fakeGetenv(nil)); err == nil {
				t.Errorf("%q / %q must fail startup", bad.githubBlobEgress, bad.additionalGitHubBlobHosts)
			}
		}
	})

	t.Run("unrecognized worker separation fails closed", func(t *testing.T) {
		cfg := &gmcFlags{controllerWorkerSeparation: "off"}
		if _, err := resolveConfig(cfg, fakeGetenv(nil)); err == nil {
			t.Error("an unrecognized --controller-worker-separation must fail startup")
		}
	})

	t.Run("control-plane class joins the infra allowlist", func(t *testing.T) {
		cfg := &gmcFlags{controlPlanePriorityClass: "gag-control-plane"}
		rc, err := resolveConfig(cfg, fakeGetenv(nil))
		if err != nil {
			t.Fatalf("resolveConfig: %v", err)
		}
		if rc.controlPlanePriorityClass != "gag-control-plane" {
			t.Errorf("controlPlanePriorityClass = %q, want gag-control-plane", rc.controlPlanePriorityClass)
		}
		if !rc.infraPriorityClassAllowlist.Allowed("gag-control-plane") {
			t.Error("the control-plane class must be on the infra allowlist, so the disjointness checks cover it")
		}
	})

	t.Run("control-plane class on the worker allowlist fails startup", func(t *testing.T) {
		cfg := &gmcFlags{controlPlanePriorityClass: "gag-control-plane", allowedPriorityClasses: "gag-control-plane"}
		if _, err := resolveConfig(cfg, fakeGetenv(nil)); err == nil {
			t.Error("a worker allowlist naming the control-plane class must fail startup")
		}
	})

	t.Run("malformed control-plane class fails startup", func(t *testing.T) {
		cfg := &gmcFlags{controlPlanePriorityClass: "Not A Class"}
		if _, err := resolveConfig(cfg, fakeGetenv(nil)); err == nil {
			t.Error("an invalid --control-plane-priority-class must fail startup")
		}
	})

	t.Run("unrecognized fqdn backend fails closed", func(t *testing.T) {
		cfg := &gmcFlags{fqdnPolicyBackend: "bogus"}
		if _, err := resolveConfig(cfg, fakeGetenv(nil)); err == nil {
			t.Error("an unrecognized --fqdn-policy-backend must fail startup")
		}
	})

	// The PriorityClassAllowlist watch reads a CLUSTER-scoped CR, so it needs
	// no POD_NAMESPACE to locate its object.
	t.Run("PriorityClassAllowlist watch without POD_NAMESPACE starts", func(t *testing.T) {
		cfg := &gmcFlags{
			priorityClassAllowlistName: "gag-priorityclass-allowlist",
			fqdnPolicyBackend:          string(controller.FQDNBackendNone),
		}
		if _, err := resolveConfig(cfg, fakeGetenv(nil)); err != nil {
			t.Errorf("a cluster-scoped allowlist watch must not require POD_NAMESPACE: %v", err)
		}
	})
}

func TestBuildCacheOptions(t *testing.T) {
	t.Run("GMC child kinds are limited to the managed-by label", func(t *testing.T) {
		opts := buildCacheOptions(&gmcFlags{})
		want := map[string]bool{
			"*v1.Deployment": true, "*v2.HorizontalPodAutoscaler": true, "*v1.Service": true,
			"*v1.ServiceAccount": true, "*v1.NetworkPolicy": true, "*v1.PodDisruptionBudget": true,
			"*v1.ClusterRoleBinding": true, "*v1.RoleBinding": true,
		}
		got := map[string]bool{}
		for obj, by := range opts.ByObject {
			kind := fmt.Sprintf("%T", obj)
			got[kind] = true
			if by.Label == nil {
				t.Errorf("%s: no label selector", kind)
				continue
			}
			if !by.Label.Matches(labels.Set{"app.kubernetes.io/managed-by": "actions-gateway-gmc"}) {
				t.Errorf("%s: selector %q excludes the GMC's own label", kind, by.Label)
			}
			if by.Label.Matches(labels.Set{"app.kubernetes.io/managed-by": "Helm"}) || by.Label.Matches(labels.Set{}) {
				t.Errorf("%s: selector %q admits an object the GMC did not create", kind, by.Label)
			}
		}
		if !maps.Equal(got, want) {
			t.Errorf("limited kinds = %v, want %v", got, want)
		}
	})

	t.Run("PriorityClassAllowlist watch is name-pinned and cluster-scoped", func(t *testing.T) {
		opts := buildCacheOptions(&gmcFlags{priorityClassAllowlistName: "pc"})
		var found bool
		for k, v := range opts.ByObject {
			if _, isPCA := k.(*v2.PriorityClassAllowlist); !isPCA {
				continue
			}
			found = true
			if v.Field == nil {
				t.Error("the watch must pin the informer to the object by name")
			}
			if len(v.Namespaces) != 0 {
				t.Error("a cluster-scoped kind must not be namespace-scoped")
			}
		}
		if !found {
			t.Fatal("the watch must scope the PriorityClassAllowlist informer")
		}
	})
}

// TestResolveImages covers required-env enforcement, digest pinning (and its
// dev/test opt-out), and AGC_EXTRA_*/WRAPPER_IMAGE forwarding.
func TestResolveImages(t *testing.T) {
	const digest = "@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	noEnviron := func() []string { return nil }

	t.Run("missing AGC_IMAGE is an error", func(t *testing.T) {
		_, err := resolveImages(&gmcFlags{}, fakeGetenv(nil), noEnviron)
		if err == nil {
			t.Error("resolveImages must require AGC_IMAGE")
		}
	})

	t.Run("floating tag rejected without the opt-out", func(t *testing.T) {
		env := map[string]string{
			"AGC_IMAGE":   "ghcr.io/org/agc:v1",
			"PROXY_IMAGE": "ghcr.io/org/proxy:v1",
		}
		if _, err := resolveImages(&gmcFlags{}, fakeGetenv(env), noEnviron); err == nil {
			t.Error("a floating (non-digest) tag must be rejected by default")
		}
	})

	t.Run("floating tag allowed with the opt-out", func(t *testing.T) {
		env := map[string]string{
			"AGC_IMAGE":   "ghcr.io/org/agc:v1",
			"PROXY_IMAGE": "ghcr.io/org/proxy:v1",
		}
		if _, err := resolveImages(&gmcFlags{allowFloatingImageTags: true}, fakeGetenv(env), noEnviron); err != nil {
			t.Errorf("--allow-floating-image-tags must permit floating tags: %v", err)
		}
	})

	t.Run("digest-pinned images with AGC_EXTRA and wrapper", func(t *testing.T) {
		env := map[string]string{
			"AGC_IMAGE":        "ghcr.io/org/agc" + digest,
			"PROXY_IMAGE":      "ghcr.io/org/proxy" + digest,
			"WRAPPER_IMAGE":    "ghcr.io/org/wrapper" + digest,
			"WRAPPER_DELIVERY": "imagevolume",
		}
		environ := func() []string {
			return []string{"AGC_EXTRA_FOO=bar", "UNRELATED=x", "AGC_EXTRA_BAZ=qux"}
		}
		img, err := resolveImages(&gmcFlags{allowAgcExtraEnv: true}, fakeGetenv(env), environ)
		if err != nil {
			t.Fatalf("resolveImages: %v", err)
		}
		if img.agcImage != env["AGC_IMAGE"] || img.proxyImage != env["PROXY_IMAGE"] {
			t.Errorf("image passthrough mismatch: %+v", img)
		}
		got := map[string]string{}
		for _, e := range img.agcExtraEnv {
			got[e.Name] = e.Value
		}
		if got["FOO"] != "bar" || got["BAZ"] != "qux" {
			t.Errorf("AGC_EXTRA_* not forwarded (prefix-stripped): %v", got)
		}
		if _, unrelated := got["UNRELATED"]; unrelated {
			t.Error("non-AGC_EXTRA_ env must not be forwarded")
		}
		if got["WRAPPER_IMAGE"] != env["WRAPPER_IMAGE"] || got["WRAPPER_DELIVERY"] != "imagevolume" {
			t.Errorf("WRAPPER_IMAGE/WRAPPER_DELIVERY not forwarded: %v", got)
		}
		// Order is load-bearing: the slice lands in the AGC pod template.
		// environ() hands FOO over before BAZ; the sort must undo that, leaving
		// WRAPPER_* after the AGC_EXTRA_* block.
		var names []string
		for _, e := range img.agcExtraEnv {
			names = append(names, e.Name)
		}
		want := []string{"BAZ", "FOO", "WRAPPER_IMAGE", "WRAPPER_DELIVERY"}
		if !slices.Equal(names, want) {
			t.Errorf("AGC_EXTRA_* forwarding order is %v, want %v", names, want)
		}
	})

	t.Run("AGC_EXTRA not forwarded without the opt-in flag", func(t *testing.T) {
		env := map[string]string{
			"AGC_IMAGE":   "ghcr.io/org/agc" + digest,
			"PROXY_IMAGE": "ghcr.io/org/proxy" + digest,
		}
		environ := func() []string { return []string{"AGC_EXTRA_FOO=bar"} }
		img, err := resolveImages(&gmcFlags{}, fakeGetenv(env), environ)
		if err != nil {
			t.Fatalf("resolveImages: %v", err)
		}
		for _, e := range img.agcExtraEnv {
			if e.Name == "FOO" {
				t.Error("AGC_EXTRA_* must not be forwarded without --allow-agc-extra-env")
			}
		}
	})

	t.Run("floating wrapper image rejected without the opt-out", func(t *testing.T) {
		env := map[string]string{
			"AGC_IMAGE":     "ghcr.io/org/agc" + digest,
			"PROXY_IMAGE":   "ghcr.io/org/proxy" + digest,
			"WRAPPER_IMAGE": "ghcr.io/org/wrapper:v1",
		}
		if _, err := resolveImages(&gmcFlags{}, fakeGetenv(env), noEnviron); err == nil {
			t.Error("a floating WRAPPER_IMAGE must be rejected by default")
		}
	})
}
