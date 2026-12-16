package promptloop

// The executable-fact invariant reads these producers from the external test
// package, which can import the call parser without an import cycle.
var (
	SpillHintVars                 = spillHintVars
	CanonicalRecallRetirementCall = canonicalRecallRetirementCall
)
