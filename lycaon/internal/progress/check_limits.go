package progress

// Longest texts of a check, in characters. The plan_checks relation states them.
const (
	maxCheckArtifactIdentity        = 512
	maxCheckArtifactVersion         = 128
	maxCheckPredicateActionSelector = 512
	maxCheckPredicateChecker        = 512
	maxCheckPredicateExpected       = 512
	maxCheckPredicateSelector       = 512
)
