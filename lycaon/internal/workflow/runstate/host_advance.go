package runstate

// HostAutoAdvancedFromKey names the phase that the host left by itself. It stays
// until the coordinator acts in the phase that followed.
const HostAutoAdvancedFromKey = "host_auto_advanced_from"

// SeenHostAdvance forgets that the host left a phase, because the coordinator has
// acted in the one that followed.
func SeenHostAdvance(vars map[string]any) map[string]any {
	vars = CloneVars(vars)
	delete(vars, HostAutoAdvancedFromKey)
	return vars
}
