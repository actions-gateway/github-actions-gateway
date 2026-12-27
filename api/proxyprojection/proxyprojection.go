// Package proxyprojection finds the ConfigMap the GMC projects into a consumer
// namespace for one EgressProxy. The GMC and the AGC both read it, and must settle on
// the same object while each projection is written under two names.
package proxyprojection

import "github.com/actions-gateway/github-actions-gateway/api/apinames"

// Keys every projected ConfigMap carries.
const (
	// NamespaceKey and NameKey name the EgressProxy the projection is for.
	NamespaceKey = "proxy-namespace"
	NameKey      = "proxy-name"
	// LegacyNameKey is set on a projection the GMC also wrote under its legacy name.
	// A GMC of v2.2 or earlier withdraws only the legacy one, so a projection carrying
	// this key is void once its legacy twin is gone.
	LegacyNameKey = "legacy-name"
)

// Get reads the ConfigMap called name in the consumer namespace. ok is false, with a
// nil error, when there is none.
type Get func(name string) (data map[string]string, ok bool, err error)

// Found is a projection that names the pool asked for.
type Found struct {
	Name string
	Data map[string]string
}

// Find returns the projection of the given apinames kind for the EgressProxy proxyName
// in proxyNamespace, or nil when it has none. A legacy name another pool holds is not
// this pool's.
//
// The legacy name is read first: a v2.2 GMC refreshes that one alone, so the other
// can be stale beside it.
func Find(get Get, kind, proxyNamespace, proxyName string) (*Found, error) {
	names := func(data map[string]string) bool {
		return data[NamespaceKey] == proxyNamespace && data[NameKey] == proxyName
	}

	// TODO(Q1522): drop the legacy read once no supported GMC writes only that name.
	legacy := apinames.LegacyProjection(kind, proxyNamespace, proxyName)
	data, ok, err := get(legacy)
	if err != nil {
		return nil, err
	}
	if ok && names(data) {
		return &Found{Name: legacy, Data: data}, nil
	}

	current := apinames.Projection(kind, proxyNamespace, proxyName)
	data, ok, err = get(current)
	if err != nil {
		return nil, err
	}
	if ok && names(data) && data[LegacyNameKey] == "" {
		return &Found{Name: current, Data: data}, nil
	}
	return nil, nil
}
