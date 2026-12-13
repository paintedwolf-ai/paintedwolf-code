package history

// CutoffTransitionReasons returns every cutoff change reason emitted by the
// stable cutoff tracker in canonical order.
func CutoffTransitionReasons() []string {
	return []string{
		cutoffRebuilt,
		cutoffViewChanged,
		cutoffConfigChanged,
		cutoffLineageChanged,
		cutoffTailAdvanced,
		cutoffWorkAdvanced,
		cutoffFitAdvanced,
	}
}
