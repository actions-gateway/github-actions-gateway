package controller

import (
	"fmt"

	"k8s.io/apimachinery/pkg/api/meta"

	agcv2 "github.com/actions-gateway/github-actions-gateway/api/v2"
)

// RunnerSetInstalled reports whether the actions-gateway.com/v2 RunnerSet CRD is
// installed and served by the apiserver. The AGC calls it once at startup to decide
// whether to register the v2 RunnerSetReconciler: the v2 kinds ship in the opt-in
// actions-gateway-crds-v2 Helm chart, and on a v1-only install registering the
// reconciler makes its informer cache never sync, so mgr.Start exits after the
// cache-sync deadline (~2m) and the AGC crash-loops. Detecting RunnerSet is
// sufficient: it shares the group and chart with the reconciler's other watched kinds.
//
// A NoMatch (the kind is absent) returns (false, nil), the expected v1-only state.
// Any other discovery error is returned so the caller fails fast instead of disabling
// the v2 reconciler on a transient apiserver error. Installing the v2 CRDs later
// requires an AGC restart.
func RunnerSetInstalled(mapper meta.RESTMapper) (bool, error) {
	gvk := agcv2.GroupVersion.WithKind("RunnerSet")
	if _, err := mapper.RESTMapping(gvk.GroupKind(), gvk.Version); err != nil {
		if meta.IsNoMatchError(err) {
			return false, nil
		}
		return false, fmt.Errorf("checking REST mapping for %s: %w", gvk, err)
	}
	return true, nil
}
