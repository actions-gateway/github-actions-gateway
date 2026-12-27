package apinames

// Kinds of object the GMC projects into a consumer namespace for an EgressProxy.
const (
	ProxyShare       = "proxy-share"
	ProxyAttribution = "proxy-attribution"
)

// Projection names the object of the given kind the GMC projects into a consumer
// namespace for the EgressProxy proxyName in proxyNamespace. No two pools share a
// name: a namespace cannot contain '.', so the parts are always recoverable. The
// result is an object name only, too long and dotted for a label value or a Service.
func Projection(kind, proxyNamespace, proxyName string) string {
	return kind + "." + proxyNamespace + "." + proxyName
}

// LegacyProjection is the name a GMC or AGC of v2.2 and earlier knows the same object
// by. It is ambiguous: ("a-b", "c") and ("a", "b-c") derive one name. It never equals
// a [Projection], whose kind is followed by '.' rather than '-'.
func LegacyProjection(kind, proxyNamespace, proxyName string) string {
	return Join(MaxLabelValue, kind, proxyNamespace, proxyName)
}
