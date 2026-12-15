package batch

// ToWirePhase maps a host scaffold phase to the Den / OpenAPI wire enum value.
// Returns empty when the phase should not surface on the wire (pre_dispatch or unknown).
func ToWirePhase(hostPhase string) string {
	rank := phaseRank(hostPhase)
	if rank == 0 || !lifecycle[rank-1].published {
		return ""
	}
	return lifecycle[rank-1].phase
}
