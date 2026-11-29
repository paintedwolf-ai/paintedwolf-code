package confine

// RouteSupport is one observation of the process boundary and its local routes.
type RouteSupport struct {
	ProcessSandbox   bool
	UnixSocketGrants bool
	UnixDatagrams    bool
	DirectIP         bool
}
