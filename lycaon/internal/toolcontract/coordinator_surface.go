package toolcontract

import "strings"

// Coordinator surfaces. Per-turn tool exposure and invoke authorization both
// derive from each surface's floor and loadable sets in coordinator-surfaces.yaml.
const (
	SurfaceImplementInvestigate = "implement_investigate"
	SurfaceImplementDispatch    = "implement_dispatch"
	// SurfaceAwaitHost serves the person's turns while the host holds the phase.
	SurfaceAwaitHost             = "await_host"
	CoordinatorProductWriteScope = "coordinator_product_write"
)

const CoordinatorProfileID = "coordinator"

// SurfaceAdmitsProductWrites reports whether a coordinator surface's write
// scope admits product paths. Refusals and the prompt both read it.
func SurfaceAdmitsProductWrites(surfaceID string) bool {
	return strings.TrimSpace(surfaceID) == SurfaceImplementInvestigate
}
