package spawn

const (
	// SurfaceImplementRouting is the coordinator capability surface for scout chaining.
	SurfaceImplementRouting = "implement_routing"
	// SurfaceImplementDispatch is write/verify dispatch after read scouts (per-job wake).
	SurfaceImplementDispatch = "implement_dispatch"
	// SurfaceImplementSynthesis is the coordinator capability surface for Lane S + write dispatch.
	SurfaceImplementSynthesis = "implement_synthesis"
)
