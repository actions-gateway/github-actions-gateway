//go:build integration

package integration_test

import (
	"context"
	"net"
	"testing"
	"time"

	v2 "github.com/actions-gateway/github-actions-gateway/api/v2"
	"github.com/actions-gateway/github-actions-gateway/gmc/internal/controller"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	autoscalingv2 "k8s.io/api/autoscaling/v2"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	policyv1 "k8s.io/api/policy/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/config"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
)

const managedByLabel = "app.kubernetes.io/managed-by"

// startScopedV2Reconcilers runs the gateway and EgressProxy reconcilers on the
// production cache scoping, and returns the manager's cache and a stop function that
// blocks until the manager has exited.
func startScopedV2Reconcilers(t *testing.T) (reader client.Reader, stop func()) {
	t.Helper()
	mgrCtx, mgrCancel := context.WithCancel(ctx)
	skipNameValidation := true
	mgr, err := ctrl.NewManager(testEnv.Config, ctrl.Options{
		Scheme:                 testScheme,
		Metrics:                metricsserver.Options{BindAddress: "0"},
		HealthProbeBindAddress: "0",
		Controller:             config.Controller{SkipNameValidation: &skipNameValidation},
		Cache:                  gmcCacheOptions(nil),
		NewClient:              controller.NewManagedChildClient,
	})
	require.NoError(t, err)

	_, cidr, _ := net.ParseCIDR("140.82.112.0/20")
	ipCache := &controller.IPRangeCache{}
	ipCache.Set([]net.IPNet{*cidr})
	ipCache.MarkRefreshed(time.Now())
	require.NoError(t, (&controller.ActionsGatewayV2Reconciler{
		Client:   mgr.GetClient(),
		Scheme:   mgr.GetScheme(),
		AGCImage: "agc:test",
		IPCache:  ipCache,
		Recorder: mgr.GetEventRecorder("actionsgateway-v2-controller"),
		Reader:   mgr.GetAPIReader(),
	}).SetupWithManager(mgr))
	require.NoError(t, (&controller.EgressProxyReconciler{
		Client:          mgr.GetClient(),
		APIReader:       mgr.GetAPIReader(),
		Scheme:          mgr.GetScheme(),
		IPCache:         ipCache,
		IPStore:         emptyIPStore(mgr),
		ProxyImage:      "proxy:test",
		EgressAllowlist: egressTestAllowlist,
		Recorder:        mgr.GetEventRecorder("egressproxy-controller"),
	}).SetupWithManager(mgr))

	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		_ = mgr.Start(mgrCtx)
	}()
	stop = func() {
		mgrCancel()
		<-stopped
	}
	t.Cleanup(stop)
	return mgr.GetCache(), stop
}

type managedChild struct {
	label string
	key   types.NamespacedName
	obj   client.Object
}

// provisionManagedChildren creates a proxied gateway in ns and returns one child of
// each kind the GMC's cache is limited to.
func provisionManagedChildren(t *testing.T, ns string) []managedChild {
	t.Helper()
	createNamespaceWithLabels(t, ns, map[string]string{v2.SecurityProfileLabel: v2.SecurityProfileRestricted})
	createGitHubAppSecret(t, ns, "github-app")
	ep := newV2EgressProxyObject(egressProxyName, ns)
	require.NoError(t, k8sClient.Create(ctx, ep))
	ag := newV2GatewayWired("gw", ns, "github-app", egressProxyName)
	require.NoError(t, k8sClient.Create(ctx, ag))
	crb := "agc-clusterrunnertemplate-reader." + ns + ".gw"
	t.Cleanup(func() {
		_ = k8sClient.Delete(context.Background(), ag)
		_ = k8sClient.Delete(context.Background(), ep)
		_ = k8sClient.Delete(context.Background(), &rbacv1.ClusterRoleBinding{ObjectMeta: metav1.ObjectMeta{Name: crb}})
	})
	in := func(name string) types.NamespacedName { return types.NamespacedName{Namespace: ns, Name: name} }
	proxy := in(proxyChildName(egressProxyName))
	return []managedChild{
		{"AGC Deployment", in("gw-agc"), &appsv1.Deployment{}},
		{"AGC Service", in("gw-agc"), &corev1.Service{}},
		{"AGC ServiceAccount", in("gw-agc"), &corev1.ServiceAccount{}},
		{"AGC RoleBinding", in("gw-agc"), &rbacv1.RoleBinding{}},
		{"AGC ClusterRoleBinding", types.NamespacedName{Name: crb}, &rbacv1.ClusterRoleBinding{}},
		{"AGC NetworkPolicy", in("gw-agc"), &networkingv1.NetworkPolicy{}},
		{"proxy Deployment", proxy, &appsv1.Deployment{}},
		{"proxy Service", proxy, &corev1.Service{}},
		{"proxy HPA", proxy, &autoscalingv2.HorizontalPodAutoscaler{}},
		{"proxy PDB", proxy, &policyv1.PodDisruptionBudget{}},
		{"proxy NetworkPolicy", proxy, &networkingv1.NetworkPolicy{}},
	}
}

func requireManaged(t *testing.T, c managedChild) {
	t.Helper()
	require.Eventually(t, func() bool {
		return k8sClient.Get(ctx, c.key, c.obj) == nil && c.obj.GetLabels()[managedByLabel] == "actions-gateway-gmc"
	}, 30*time.Second, 100*time.Millisecond, "%s should carry the managed-by label", c.label)
}

func stripManagedBy(t *testing.T, obj client.Object) {
	t.Helper()
	strip := client.RawPatch(types.MergePatchType, []byte(`{"metadata":{"labels":{"`+managedByLabel+`":null}}}`))
	require.NoError(t, k8sClient.Patch(ctx, obj, strip))
	require.NotContains(t, obj.GetLabels(), managedByLabel)
}

// A child whose managed-by label is missing when the GMC starts is outside the cache's
// selector, so this fails with AlreadyExists if Get does not fall back to the apiserver.
func TestManagedCache_AdoptsUnlabelledChildAfterRestart(t *testing.T) {
	const ns = "v2-cache-adopt"
	children := provisionManagedChildren(t, ns)
	_, stop := startScopedV2Reconcilers(t)
	for _, c := range children {
		requireManaged(t, c)
	}
	stop()

	uids := make(map[string]types.UID, len(children))
	for _, c := range children {
		uids[c.label] = c.obj.GetUID()
		stripManagedBy(t, c.obj)
	}

	startScopedV2Reconcilers(t)
	for _, c := range children {
		requireManaged(t, c)
		assert.Equal(t, uids[c.label], c.obj.GetUID(), "%s must be adopted in place, not recreated", c.label)
	}
}

// A not-ready pool also requeues itself every 15s, so this pins the re-adoption and
// not the watch event that prompts it.
func TestManagedCache_RestoresLabelStrippedWhileRunning(t *testing.T) {
	const ns = "v2-cache-strip"
	children := provisionManagedChildren(t, ns)
	startScopedV2Reconcilers(t)
	for _, c := range children {
		requireManaged(t, c)
	}
	for _, c := range children {
		if c.label != "proxy NetworkPolicy" {
			continue
		}
		uid := c.obj.GetUID()
		stripManagedBy(t, c.obj)
		requireManaged(t, c)
		assert.Equal(t, uid, c.obj.GetUID())
	}
}

func TestManagedCache_HoldsOnlyGMCChildren(t *testing.T) {
	const ns = "v2-cache-scope"
	children := provisionManagedChildren(t, ns)
	bystander := metav1.ObjectMeta{Name: "bystander", Namespace: ns, Labels: map[string]string{managedByLabel: "Helm"}}
	podLabels := map[string]string{"app": "bystander"}
	for _, o := range []client.Object{
		&corev1.ServiceAccount{ObjectMeta: bystander},
		&corev1.Service{ObjectMeta: bystander, Spec: corev1.ServiceSpec{ClusterIP: corev1.ClusterIPNone}},
		&networkingv1.NetworkPolicy{ObjectMeta: bystander},
		&policyv1.PodDisruptionBudget{ObjectMeta: bystander},
		&rbacv1.RoleBinding{ObjectMeta: bystander, RoleRef: rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "Role", Name: "r"}},
		&appsv1.Deployment{ObjectMeta: bystander, Spec: appsv1.DeploymentSpec{
			Selector: &metav1.LabelSelector{MatchLabels: podLabels},
			Template: corev1.PodTemplateSpec{ObjectMeta: metav1.ObjectMeta{Labels: podLabels},
				Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "c", Image: "c"}}}},
		}},
	} {
		require.NoError(t, k8sClient.Create(ctx, o))
	}

	cached, _ := startScopedV2Reconcilers(t)
	for _, c := range children {
		requireManaged(t, c)
	}

	names := func(r client.Reader, list client.ObjectList) []string {
		if err := r.List(ctx, list, client.InNamespace(ns)); err != nil {
			return []string{err.Error()}
		}
		var out []string
		_ = meta.EachListItem(list, func(o runtime.Object) error {
			if n := o.(client.Object).GetName(); n != "bystander" || r == cached {
				out = append(out, n)
			}
			return nil
		})
		return out
	}
	// The live side drops only the bystander, so an unlabelled GMC child fails too.
	for _, newList := range []func() client.ObjectList{
		func() client.ObjectList { return &appsv1.DeploymentList{} },
		func() client.ObjectList { return &corev1.ServiceList{} },
		func() client.ObjectList { return &corev1.ServiceAccountList{} },
		func() client.ObjectList { return &rbacv1.RoleBindingList{} },
		func() client.ObjectList { return &networkingv1.NetworkPolicyList{} },
		func() client.ObjectList { return &autoscalingv2.HorizontalPodAutoscalerList{} },
		func() client.ObjectList { return &policyv1.PodDisruptionBudgetList{} },
	} {
		assert.EventuallyWithT(t, func(ct *assert.CollectT) {
			live := names(k8sClient, newList())
			assert.NotEmpty(ct, live)
			assert.ElementsMatch(ct, live, names(cached, newList()), "%T", newList())
		}, 20*time.Second, 100*time.Millisecond)
	}
}
