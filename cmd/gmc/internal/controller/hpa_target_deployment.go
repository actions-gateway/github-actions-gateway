package controller

import (
	appsv1 "k8s.io/api/apps/v1"
)

// assignHPATargetDeploymentSpec writes the controller-managed fields of an
// HPA-targeted Deployment's spec onto live, leaving `.spec.replicas` to the
// HorizontalPodAutoscaler that names this Deployment in its scaleTargetRef. The
// reconciler owns the replica floor and the HPA everything above it
// (docs/design/02-architecture.md § Design choice: reconciler writes use
// `CreateOrPatch`, not Server-Side Apply):
//
//   - Create (live.Replicas == nil): the floor is the initial replica count.
//   - live.Replicas == 0: restore the floor, because an HPA refuses to act on a
//     target at zero replicas (HPAScaleToZero is alpha and off by default).
//   - Any other live count: left untouched.
//
// Every field the builders set is assigned individually, so the server-defaulted
// spec fields stay as the apiserver stored them. A new builder-set DeploymentSpec
// field must be added here, or it will silently never be reconciled. The pod
// template goes through assignManagedPodTemplate so a tolerated operator
// annotation survives.
func assignHPATargetDeploymentSpec(live *appsv1.DeploymentSpec, desired appsv1.DeploymentSpec) {
	live.Selector = desired.Selector
	assignManagedPodTemplate(&live.Template, desired.Template)
	if live.Replicas == nil || *live.Replicas == 0 {
		live.Replicas = desired.Replicas
	}
}

// assignExternallyScaledDeploymentSpec is the managedAutoscaling=false variant:
// the operator's own autoscaler owns `.spec.replicas` outright. Only a
// create (live.Replicas == nil) seeds the count from the desired spec. Unlike the
// HPA-target variant, a live count of zero is left alone — an external scaler
// (e.g. KEDA) may scale the pool to zero deliberately, and restoring the floor
// would fight it.
func assignExternallyScaledDeploymentSpec(live *appsv1.DeploymentSpec, desired appsv1.DeploymentSpec) {
	live.Selector = desired.Selector
	assignManagedPodTemplate(&live.Template, desired.Template)
	if live.Replicas == nil {
		live.Replicas = desired.Replicas
	}
}
