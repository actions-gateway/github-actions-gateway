package main

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/go-logr/logr"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	ctrlmetrics "sigs.k8s.io/controller-runtime/pkg/metrics"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
	"sigs.k8s.io/controller-runtime/pkg/webhook"

	"github.com/actions-gateway/github-actions-gateway/api/eventnote"
	"github.com/actions-gateway/github-actions-gateway/githubapp/heartbeat"
	"github.com/actions-gateway/github-actions-gateway/githubapp/httpx"
	"github.com/actions-gateway/github-actions-gateway/gmc/internal/controller"
	webhookv2 "github.com/actions-gateway/github-actions-gateway/gmc/internal/webhook/v2"
)

// newManager constructs the controller-runtime manager from the resolved config,
// metrics server options, and webhook server. The options include the two-layer
// Secret isolation (metadata-only Secret informers, one per tenant namespace,
// plus DisableFor here so r.Get() bypasses the cache and reads Secret bodies
// fresh) and LeaderElectionReleaseOnCancel for fast failover
// (safe because main() exits immediately after mgr.Start returns).
func newManager(cfg *gmcFlags, rc *resolvedConfig, metricsOpts metricsserver.Options,
	webhookServer webhook.Server) (ctrl.Manager, error) {
	// Dedupe API server warnings to one log line per unique message per process.
	// The default handler logs every occurrence, and an API-version
	// deprecation warning repeats on every read/write of a deprecated-version CR —
	// under reconcile churn they dominate the log.
	restCfg := ctrl.GetConfigOrDie()
	restCfg.WarningHandlerWithContext = logf.NewKubeAPIWarningLogger(
		logf.KubeAPIWarningLoggerOptions{Deduplicate: true})
	return ctrl.NewManager(restCfg, ctrl.Options{
		Scheme:                 scheme,
		Metrics:                metricsOpts,
		WebhookServer:          webhookServer,
		Cache:                  rc.cacheOptions,
		NewClient:              controller.NewManagedChildClient,
		HealthProbeBindAddress: cfg.probeAddr,
		LeaderElection:         cfg.enableLeaderElection,
		LeaderElectionID:       "actions-gateway-gmc-leader",
		LeaseDuration:          &cfg.leaderElectLeaseDuration,
		RenewDeadline:          &cfg.leaderElectRenewDeadline,
		RetryPeriod:            &cfg.leaderElectRetryPeriod,
		// DisableFor ensures r.Get() calls bypass the cache entirely and hit the
		// API server directly, so the actual Secret contents are always read fresh
		// and never persist in-process after the call returns.
		Client: client.Options{
			Cache: &client.CacheOptions{
				DisableFor: []client.Object{&corev1.Secret{}},
			},
		},
		// LeaderElectionReleaseOnCancel makes the leader step down voluntarily when
		// the Manager ends, so the standby takes over in ~RetryPeriod instead of
		// waiting out LeaseDuration. Safe because main() exits immediately after
		// mgr.Start returns, with no post-stop cleanup that could race the release.
		LeaderElectionReleaseOnCancel: cfg.leaderElectReleaseOnCancel,
		GracefulShutdownTimeout:       new(gracefulShutdownTimeout),
	})
}

// registerControllers wires every GMC controller onto the manager, the v2 ones
// only when the v2 CRDs are installed, and fails closed when VerifyCRDSchemas
// reports a finding. It returns an error instead of exiting so the flow stays
// test-reachable and main owns the single exit. V2Installed must run before
// NewMetrics, so the scrape-time collectors do not spin a failed informer on a
// cluster without the v2 CRDs.
func registerControllers(mgr ctrl.Manager, cfg *gmcFlags, rc *resolvedConfig, img gmcImages, live *heartbeat.Monitor) error {
	// Bounded client for the GitHub meta IP-range fetch: an overall 60s
	// deadline plus a transport ResponseHeaderTimeout, so a slow api.github.com
	// cannot wedge the reconcile.
	httpClient := httpx.NewClientWithTimeout(60 * time.Second)

	// IPRangeCache is shared between the per-CR reconciler (read path) and the
	// periodic IPRangeReconciler (write path), keeping per-CR reconciles off the
	// network.
	ipCache := &controller.IPRangeCache{}

	// The v2 controllers and the IPRange reconciler's v2 refresh paths depend on
	// the actions-gateway.com/v2 CRDs, which ship in the SEPARATE, opt-in
	// actions-gateway-crds-v2 chart. Detect them once at startup: on an install
	// without that chart the kinds are absent, so registering the v2 controllers
	// unconditionally would spin a source.Kind retry loop. Installing the v2 CRDs
	// later requires a GMC restart to enable the v2 controllers.
	v2Enabled, err := controller.V2Installed(mgr.GetRESTMapper())
	if err != nil {
		return fmt.Errorf("detect actions-gateway.com/v2 CRDs: %w", err)
	}
	if v2Enabled {
		setupLog.Info("actions-gateway.com/v2 CRDs detected; enabling v2 controllers")
	} else {
		setupLog.Info("actions-gateway.com/v2 CRDs not installed; v2 controllers disabled " +
			"(install the actions-gateway-crds-v2 chart and restart the GMC to enable them)")
	}

	// The kinds being served says nothing about their SCHEMA being current, and the
	// v2 CRDs are applied out-of-band, so `helm upgrade` never carries a field
	// change into them. A field the stored schema does not declare is pruned
	// on write with no error, so a boundary a tenant declared can be inert. Refuse
	// to start on one rather than provision against it. Bounded so a wedged
	// apiserver cannot hold startup open indefinitely.
	crdCtx, cancelCRDCheck := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancelCRDCheck()
	if err := controller.VerifyCRDSchemas(crdCtx, mgr.GetAPIReader()); err != nil {
		return fmt.Errorf("verify installed CRD schemas: %w", err)
	}

	// A worker class at or above a controller's lets the scheduler preempt that
	// controller in any tenant namespace. Refuse to start on one; the
	// priorityclass-allowlist reconciler keeps the order on every later edit.
	if err := controller.VerifyPriorityOrder(crdCtx, mgr.GetAPIReader(),
		rc.priorityClassAllowlist, rc.infraPriorityClassAllowlist, rc.controlPlanePriorityClass); err != nil {
		return fmt.Errorf("verify PriorityClass order: %w", err)
	}

	// Register the GMC's custom metrics. The scrape-time collectors list the
	// relevant CRs from the manager cache, so they must be given a cached reader;
	// v2Enabled gates the v2 ActionsGateway/EgressProxy passes.
	gmcMetrics := controller.NewMetrics(mgr.GetClient(), v2Enabled)
	// Emit actions_gateway_build_info{component="gmc",version=…} 1 so the running
	// binary version is correlatable straight from metrics during an incident.
	registerBuildInfo(ctrlmetrics.Registry, "gmc", version)

	parsedAPIServerCIDRs, err := parseAPIServerCIDRs(cfg.apiServerCIDRs)
	if err != nil {
		return fmt.Errorf("invalid --apiserver-cidrs value: %w", err)
	}

	// IP-range refresh cadence; EgressRulesStale trips when a gateway's
	// allowlist goes unrefreshed for just over two of these intervals.
	ipInterval := 24 * time.Hour
	egressStaleThreshold := 2*ipInterval + time.Hour

	// The GMC reads Secrets only through a RoleBinding it creates in each tenant
	// namespace, naming its own ServiceAccount; without that identity no
	// gateway could read its credential, so refuse to start.
	if rc.podNamespace == "" || rc.podServiceAccount == "" {
		return fmt.Errorf("POD_NAMESPACE and POD_SERVICE_ACCOUNT must both be set: " +
			"the GMC binds its own ServiceAccount to read Secrets in tenant namespaces")
	}
	// Seed the IP-range cache from the last persisted fetch before any controller
	// reconciles, so a restart does not strip GitHub egress from every CIDR-mode pool
	// until a fresh /meta fetch lands. A copy too old to trust seeds nothing.
	ipStore := &controller.IPRangeStore{
		Reader:    mgr.GetAPIReader(),
		Writer:    mgr.GetClient(),
		Namespace: rc.podNamespace,
		Name:      controller.IPRangeStoreName,
		MaxAge:    egressStaleThreshold,
	}
	if rc.deploymentName != "" {
		ownerCtx, cancelOwner := context.WithTimeout(context.Background(), 10*time.Second)
		owner, err := deploymentOwnerRef(ownerCtx, mgr.GetAPIReader(), rc.podNamespace, rc.deploymentName)
		cancelOwner()
		if err != nil {
			setupLog.Error(err, "persisting GitHub IP ranges without an owner; helm uninstall will leave the ConfigMap behind",
				"configMap", controller.IPRangeStoreName)
		}
		ipStore.Owner = owner
	}
	seedCtx, cancelSeed := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancelSeed()
	seedIPRanges(seedCtx, ipStore, ipCache)

	secretWatches := &controller.TenantSecretWatches{
		Config:     mgr.GetConfig(),
		HTTPClient: mgr.GetHTTPClient(),
		Scheme:     mgr.GetScheme(),
		Mapper:     mgr.GetRESTMapper(),
	}
	if err := (&controller.TenantSecretAccessReconciler{
		Client:                  mgr.GetClient(),
		Scheme:                  mgr.GetScheme(),
		ServiceAccountName:      rc.podServiceAccount,
		ServiceAccountNamespace: rc.podNamespace,
		Watches:                 secretWatches,
	}).SetupWithManager(mgr); err != nil {
		return fmt.Errorf("create tenant-secret-access controller: %w", err)
	}

	if v2Enabled {
		// ActionsGateway reconciler (v2 M3a): provisions the per-tenant AGC control
		// plane and wires its egress through the EgressProxy named by defaultProxyRef.
		if err := (&controller.ActionsGatewayV2Reconciler{
			Client:                    mgr.GetClient(),
			Scheme:                    mgr.GetScheme(),
			AGCImage:                  img.agcImage,
			AGCExtraEnv:               img.agcExtraEnv,
			APIServerCIDRs:            parsedAPIServerCIDRs,
			WorkerSeparation:          rc.workerSeparation,
			ControlPlanePriorityClass: rc.controlPlanePriorityClass,
			DisableLoopLivenessCheck:  !cfg.loopLivenessCheck,
			IPCache:                   ipCache,
			EgressStaleThreshold:      egressStaleThreshold,
			EnableServiceMonitor:      cfg.enableTenantServiceMonitors,
			Recorder:                  eventnote.Wrap(mgr.GetEventRecorder("actionsgateway-v2-controller")),
			Reader:                    mgr.GetAPIReader(),
			SecretWatches:             secretWatches,
		}).SetupWithManager(mgr); err != nil {
			return fmt.Errorf("create actionsgateway-v2 controller: %w", err)
		}

		// EgressProxy reconciler (v2 M2): reconciles a standalone EgressProxy into a
		// proxy pool it owns. Shares the GitHub IP-range cache so the proxy
		// NetworkPolicy's GitHub-CIDR egress allowlist stays current, and the platform
		// egress allowlist that gates which referrer GitHub hosts it emits.
		if err := (&controller.EgressProxyReconciler{
			EgressAllowlist:           rc.egressDestinationAllowlist,
			Client:                    mgr.GetClient(),
			APIReader:                 mgr.GetAPIReader(),
			Scheme:                    mgr.GetScheme(),
			IPCache:                   ipCache,
			IPStore:                   ipStore,
			ProxyImage:                img.proxyImage,
			FQDNBackend:               rc.fqdnBackend,
			GitHubBlobEgress:          rc.githubBlobEgress,
			AdditionalGitHubBlobHosts: rc.additionalGitHubBlobHosts,
			WorkerSeparation:          rc.workerSeparation,
			ControlPlanePriorityClass: rc.controlPlanePriorityClass,
			EnableServiceMonitor:      cfg.enableTenantServiceMonitors,
			EgressStaleThreshold:      egressStaleThreshold,
			Recorder:                  eventnote.Wrap(mgr.GetEventRecorder("egressproxy-controller")),
		}).SetupWithManager(mgr); err != nil {
			return fmt.Errorf("create egressproxy controller: %w", err)
		}

		// NamespacePSA reconciler: stamps the namespace Pod Security
		// Admission labels from its actions-gateway.com/security-profile label.
		if err := (&controller.NamespacePSAReconciler{
			Client:   mgr.GetClient(),
			Recorder: eventnote.Wrap(mgr.GetEventRecorder("namespace-psa-controller")),
		}).SetupWithManager(mgr); err != nil {
			return fmt.Errorf("create namespace-psa controller: %w", err)
		}
	}

	if err := mgr.Add(&controller.IPRangeReconciler{
		Client:         mgr.GetClient(),
		Fetcher:        &controller.HTTPGitHubIPRangeFetcher{Client: httpClient},
		Cache:          ipCache,
		Interval:       ipInterval,
		Log:            slog.New(logr.ToSlogHandler(ctrl.Log.WithName("ipranges"))),
		Metrics:        gmcMetrics,
		Store:          ipStore,
		Liveness:       live,
		APIServerCIDRs: parsedAPIServerCIDRs,
		// Without the v2 CRDs the EgressProxy / ActionsGateway refresh passes
		// are disabled to avoid a "no matches for kind" error on every tick.
		V2Enabled: v2Enabled,
	}); err != nil {
		return fmt.Errorf("register IP range reconciler: %w", err)
	}
	return nil
}

// registerPriorityClassAllowlist keeps the dynamic halves of both PriorityClass
// allowlists in step with the PriorityClassAllowlist named by the flag, for as long as
// server serves admission. It registers nothing when the flag is empty.
func registerPriorityClassAllowlist(mgr ctrl.Manager, cfg *gmcFlags, rc *resolvedConfig, server *lingeringWebhookServer) error {
	if cfg.priorityClassAllowlistName == "" {
		return nil
	}
	if err := (&controller.PriorityClassAllowlistReconciler{
		Client:         mgr.GetClient(),
		Name:           cfg.priorityClassAllowlistName,
		Allowlist:      rc.priorityClassAllowlist,
		InfraAllowlist: rc.infraPriorityClassAllowlist,
	}).SetupWithManager(&servingManager{Manager: mgr, server: server}); err != nil {
		return fmt.Errorf("create priorityclass-allowlist controller: %w", err)
	}
	return nil
}

// runnerTemplateValidator builds the namespaced RunnerTemplate validator from the
// resolved config: the worker PriorityClass allowlist and the pod-shape
// opt-out (--allow-unchecked-runner-template-pod-shape).
func runnerTemplateValidator(rc *resolvedConfig) *webhookv2.RunnerTemplateCustomValidator {
	return &webhookv2.RunnerTemplateCustomValidator{
		PriorityClasses:        rc.priorityClassAllowlist,
		AllowUncheckedPodShape: rc.allowUncheckedRunnerTemplatePodShape,
	}
}

// registerWebhooks registers the GMC's admission webhooks and their shutdown linger.
// The caller gates this on ENABLE_WEBHOOKS != "false". It returns an error instead of
// exiting so the flow stays test-reachable and main owns the single exit.
func registerWebhooks(mgr ctrl.Manager, rc *resolvedConfig, server *lingeringWebhookServer) error {
	// v2 M2: reserved-pod-field validating webhooks for the RunnerTemplate data
	// kinds. The namespaced kind's podTemplate.spec.priorityClassName is gated
	// against the same platform PriorityClass allowlist as priorityTiers.
	if rc.allowUncheckedRunnerTemplatePodShape {
		setupLog.Info("WARNING: --allow-unchecked-runner-template-pod-shape is set; a namespaced RunnerTemplate is not held to Pod Security baseline or to the restricted volume types, so a host-reaching pod shape and a node-mounted nfs or iscsi volume are refused only if the platform's own admission policy refuses them")
	}
	if err := webhookv2.SetupRunnerTemplateWebhooksWithManager(mgr, runnerTemplateValidator(rc)); err != nil {
		return fmt.Errorf("create RunnerTemplate webhook: %w", err)
	}
	// Gate tenant-authored EgressProxy destinationFQDNs/destinationCIDRs
	// against the platform egress allowlist, reject FQDN intent when the
	// cluster declares no --fqdn-policy-backend, and gate
	// spec.scheduling.priorityClassName against the infra-only allowlist.
	if err := webhookv2.SetupEgressProxyWebhookWithManager(
		mgr, rc.egressDestinationAllowlist, rc.fqdnBackend, rc.infraPriorityClassAllowlist); err != nil {
		return fmt.Errorf("create EgressProxy webhook: %w", err)
	}
	// Gate the v2 ActionsGateway spec.scheduling.priorityClassName on the AGC
	// control-plane pod against the infra-only allowlist. The egress allowlist backs
	// this webhook's and the RunnerSet webhook's GitHub host warning.
	if err := webhookv2.SetupActionsGatewayWebhookWithManager(mgr, rc.infraPriorityClassAllowlist, rc.egressDestinationAllowlist); err != nil {
		return fmt.Errorf("create ActionsGateway webhook: %w", err)
	}
	// Reject two ScaleSet-protocol RunnerSets sharing a runnerLabel under
	// one gateway, and gate priorityTiers[].priorityClassName against the platform
	// PriorityClass allowlist.
	if err := webhookv2.SetupRunnerSetWebhookWithManager(mgr, rc.priorityClassAllowlist, rc.egressDestinationAllowlist); err != nil {
		return fmt.Errorf("create RunnerSet webhook: %w", err)
	}
	if err := mgr.Add(newWebhookLinger(server)); err != nil {
		return fmt.Errorf("add webhook shutdown linger: %w", err)
	}
	return nil
}

// newLivenessMonitor returns the monitor the GMC's loops register with, or nil when the
// check is off: a nil Monitor registers nothing and its Check passes.
func newLivenessMonitor(enabled bool) *heartbeat.Monitor {
	if !enabled {
		setupLog.Info("loop liveness check is off (--loop-liveness-check=false); a stuck loop will not restart the GMC or any AGC")
		return nil
	}
	return &heartbeat.Monitor{}
}

// setupHealthChecks registers the /healthz and /readyz probes. /healthz fails when a
// loop registered with live stops making progress; a standby replica runs none, so its
// check passes. When webhooks are enabled, readiness also waits for the webhook server
// to listen, so a fresh pod does not join the webhook Service's endpoints before the
// admission port is bound.
func setupHealthChecks(mgr ctrl.Manager, enableWebhooks bool, live *heartbeat.Monitor) error {
	if err := mgr.AddHealthzCheck("loops", live.Check); err != nil {
		return fmt.Errorf("set up health check: %w", err)
	}
	if err := mgr.AddReadyzCheck("readyz", healthz.Ping); err != nil {
		return fmt.Errorf("set up ready check: %w", err)
	}
	if enableWebhooks {
		if err := mgr.AddReadyzCheck("webhook", mgr.GetWebhookServer().StartedChecker()); err != nil {
			return fmt.Errorf("set up webhook ready check: %w", err)
		}
	}
	return nil
}

// deploymentOwnerRef returns a non-controller owner reference to the named
// Deployment, or nil and the error when it cannot be read.
func deploymentOwnerRef(ctx context.Context, r client.Reader, namespace, name string) (*metav1.OwnerReference, error) {
	var d appsv1.Deployment
	if err := r.Get(ctx, client.ObjectKey{Namespace: namespace, Name: name}, &d); err != nil {
		return nil, fmt.Errorf("read Deployment %s/%s: %w", namespace, name, err)
	}
	return &metav1.OwnerReference{APIVersion: "apps/v1", Kind: "Deployment", Name: d.Name, UID: d.UID}, nil
}

// seedIPRanges seeds cache from the persisted GitHub IP ranges, then adds the GMC's
// Deployment as owner of that ConfigMap whether or not the copy was usable, so the
// owner does not wait on a fetch that a rate-limited /meta can withhold.
// Neither step's failure stops startup, and the adoption is tried once per start.
func seedIPRanges(ctx context.Context, store *controller.IPRangeStore, cache *controller.IPRangeCache) {
	if n, err := store.SeedCache(ctx, cache, time.Now()); err != nil {
		setupLog.Error(err, "not seeding GitHub IP ranges from the persisted copy; egress waits for the first fetch")
	} else if n > 0 {
		setupLog.Info("seeded GitHub IP ranges from the persisted copy", "cidrs", n)
	}
	if err := store.AdoptOwner(ctx); err != nil {
		setupLog.Error(err, "not adopting the persisted GitHub IP ranges; helm uninstall may leave the ConfigMap behind",
			"configMap", controller.IPRangeStoreName)
	}
}
