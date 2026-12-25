package controller

import corev1 "k8s.io/api/core/v1"

// applyLoopLivenessCheck tells the AGC to run without its loop liveness check when
// disabled. The AGC reads an absent variable as on, so the default adds nothing and a
// GMC upgrade does not roll every AGC.
func applyLoopLivenessCheck(spec *corev1.PodSpec, disabled bool) {
	if !disabled {
		return
	}
	for i := range spec.Containers {
		c := &spec.Containers[i]
		c.Env = append(c.Env, corev1.EnvVar{Name: "AGC_LOOP_LIVENESS_CHECK", Value: "false"})
	}
}
