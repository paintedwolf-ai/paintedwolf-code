package verification

import "github.com/lycaon/lycaon/pkg/api"

// The summary reads host-written verification values. A value outside its
// declared vocabulary is refused rather than recast, so the switches below
// list every member and the exhaustive lint flags a new one.

func knownDecision(d api.VerificationDecision) bool {
	switch d {
	case api.VerificationDecisionVerified, api.VerificationDecisionFailed, api.VerificationDecisionUnverified, api.VerificationDecisionSkipped:
		return true
	}
	return false
}

func knownRunDisposition(d api.VerificationRunDisposition) bool {
	switch d {
	case api.VerificationRunDispositionExact, api.VerificationRunDispositionRelated, api.VerificationRunDispositionConfiguredProjectCheck, api.VerificationRunDispositionObservation:
		return true
	}
	return false
}

func knownExecutionState(s api.VerificationExecutionState) bool {
	switch s {
	case api.VerificationExecutionStateUnstarted, api.VerificationExecutionStateRunning, api.VerificationExecutionStateExecuted, api.VerificationExecutionStateUnknown:
		return true
	}
	return false
}

func knownObservedVerdict(v api.VerificationObservedVerdict) bool {
	switch v {
	case api.VerificationObservedVerdictPassed, api.VerificationObservedVerdictFailed, api.VerificationObservedVerdictUnverifiable, api.VerificationObservedVerdictSkipped:
		return true
	}
	return false
}

// objectivePriority orders objectives failed > unverified > verified > skipped.
func objectivePriority(d api.VerificationDecision) int {
	switch d {
	case api.VerificationDecisionFailed:
		return 0
	case api.VerificationDecisionUnverified:
		return 1
	case api.VerificationDecisionVerified:
		return 2
	case api.VerificationDecisionSkipped:
		return 3
	}
	return 1
}

func coverageForDisposition(d api.VerificationRunDisposition) api.VerificationCoverage {
	switch d {
	case api.VerificationRunDispositionExact:
		return api.VerificationCoverageDeclaredObjective
	case api.VerificationRunDispositionRelated:
		return api.VerificationCoverageRelatedAttempt
	case api.VerificationRunDispositionConfiguredProjectCheck:
		return api.VerificationCoverageProjectCheck
	case api.VerificationRunDispositionObservation:
		return api.VerificationCoverageUndeclared
	}
	return api.VerificationCoverageUndeclared
}

func verdictFromDecision(d api.VerificationDecision) api.VerificationObservedVerdict {
	switch d {
	case api.VerificationDecisionVerified:
		return api.VerificationObservedVerdictPassed
	case api.VerificationDecisionFailed:
		return api.VerificationObservedVerdictFailed
	case api.VerificationDecisionSkipped:
		return api.VerificationObservedVerdictSkipped
	case api.VerificationDecisionUnverified:
		return api.VerificationObservedVerdictUnverifiable
	}
	return api.VerificationObservedVerdictUnverifiable
}
