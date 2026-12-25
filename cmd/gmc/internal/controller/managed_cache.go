package controller

import (
	"context"
	"fmt"
	"reflect"

	appsv1 "k8s.io/api/apps/v1"
	autoscalingv2 "k8s.io/api/autoscaling/v2"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	policyv1 "k8s.io/api/policy/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// ManagedChildCacheByObject limits the informer of every kind the GMC creates to
// objects carrying its managed-by label, so the cache does not hold the rest of the
// cluster's Deployments, Services and RoleBindings.
//
// A manager using it must also set NewManagedChildClient. A cached List of these kinds
// omits an unlabelled object, and stripping the label reaches a watch as a delete.
func ManagedChildCacheByObject() map[client.Object]cache.ByObject {
	managed := cache.ByObject{Label: labels.SelectorFromSet(labels.Set{labelManagedBy: labelManagerValue})}
	return map[client.Object]cache.ByObject{
		&appsv1.Deployment{}:                     managed,
		&autoscalingv2.HorizontalPodAutoscaler{}: managed,
		&corev1.Service{}:                        managed,
		&corev1.ServiceAccount{}:                 managed,
		&networkingv1.NetworkPolicy{}:            managed,
		&policyv1.PodDisruptionBudget{}:          managed,
		&rbacv1.ClusterRoleBinding{}:             managed,
		&rbacv1.RoleBinding{}:                    managed,
	}
}

// NewManagedChildClient is the client.NewClientFunc for a manager whose cache is
// limited by ManagedChildCacheByObject. Its Get repeats a cached NotFound for one of
// those kinds against the apiserver, so a child with no managed-by label is found and
// relabelled by the next apply instead of failing its create with AlreadyExists.
func NewManagedChildClient(cfg *rest.Config, opts client.Options) (client.Client, error) {
	cached, err := client.New(cfg, opts)
	if err != nil {
		return nil, fmt.Errorf("build cached client: %w", err)
	}
	opts.Cache = nil
	live, err := client.New(cfg, opts)
	if err != nil {
		return nil, fmt.Errorf("build live client: %w", err)
	}
	limited := map[reflect.Type]bool{}
	for obj := range ManagedChildCacheByObject() {
		limited[reflect.TypeOf(obj)] = true
	}
	return &managedChildClient{Client: cached, live: live, limited: limited}, nil
}

type managedChildClient struct {
	client.Client
	live    client.Reader
	limited map[reflect.Type]bool
}

func (c *managedChildClient) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	err := c.Client.Get(ctx, key, obj, opts...)
	if !apierrors.IsNotFound(err) || !c.limited[reflect.TypeOf(obj)] {
		return err
	}
	return c.live.Get(ctx, key, obj, opts...)
}
