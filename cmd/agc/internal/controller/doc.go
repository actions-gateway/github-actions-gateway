// Package controller implements the RunnerSet reconciler.
//
// Why each namespaced grant below is as narrow as it is: docs/design/05-security.md
// § What the AGC's namespaced grants are for; the cluster-scoped runtimeclasses read
// is § The AGC's cluster-scoped read surface.
//
// +kubebuilder:rbac:groups="",resources=secrets,verbs=get;list;create;update;patch;delete
// +kubebuilder:rbac:groups="",resources=serviceaccounts,verbs=get
// +kubebuilder:rbac:groups="",resources=configmaps,verbs=get;create;update
// +kubebuilder:rbac:groups="",resources=pods,verbs=get;list;watch;create;patch;delete
// +kubebuilder:rbac:groups="",resources=pods/status,verbs=get
// +kubebuilder:rbac:groups="",resources=events,verbs=get;list;create;patch
// +kubebuilder:rbac:groups=events.k8s.io,resources=events,verbs=create;patch
// +kubebuilder:rbac:groups="",resources=resourcequotas,verbs=get;list;watch
// +kubebuilder:rbac:groups=metrics.k8s.io,resources=pods,verbs=get;list
// +kubebuilder:rbac:groups=node.k8s.io,resources=runtimeclasses,verbs=get;list;watch
//
// The RunnerSet reconciler reads its references (gatewayRef → ActionsGateway,
// proxyRef/defaultProxyRef → EgressProxy, templateRef →
// RunnerTemplate/ClusterRunnerTemplate) at runtime. These markers mirror the chart's
// hand-maintained agc-tenant-role and agc-clusterrunnertemplate-reader grants
// (charts/actions-gateway/files/agc-*-rules.yaml), and rbac_chart_drift_test.go fails
// on a marker without its chart rule. See docs/development/code-generation.md § AGC
// ClusterRole rules.
// +kubebuilder:rbac:groups=actions-gateway.com,resources=runnersets,verbs=get;list;watch;update;patch
// +kubebuilder:rbac:groups=actions-gateway.com,resources=runnersets/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=actions-gateway.com,resources=runnersets/finalizers,verbs=get;update;patch
// +kubebuilder:rbac:groups=actions-gateway.com,resources=actionsgateways;egressproxies;runnertemplates,verbs=get;list;watch
// +kubebuilder:rbac:groups=actions-gateway.com,resources=clusterrunnertemplates,verbs=get;list;watch
package controller
