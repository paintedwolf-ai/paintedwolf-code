package await

// Outcome is how one wait condition or watch match ended.
type Outcome string

const (
	OutcomeSatisfied        Outcome = "satisfied"
	OutcomeMatched          Outcome = "matched"
	OutcomeNotice           Outcome = "notice"
	OutcomeMessage          Outcome = "message"
	OutcomeRunning          Outcome = "running"
	OutcomeCompleted        Outcome = "completed"
	OutcomeNeedsDecision    Outcome = "needs_decision"
	OutcomeCoverageExceeded Outcome = "coverage_exceeded"
	OutcomeResync           Outcome = "resync"
	OutcomeRedacted         Outcome = "redacted"
	OutcomeRevoked          Outcome = "revoked"
	OutcomeUnavailable      Outcome = "unavailable"
	OutcomeUnpublished      Outcome = "unpublished"
	OutcomeDenied           Outcome = "denied"
	OutcomeTimedOut         Outcome = "timed_out"
	OutcomeInterrupted      Outcome = "interrupted"
	OutcomePhaseAdvanced    Outcome = "phase_advanced"
	OutcomeExpired          Outcome = "expired"
	OutcomeCanceled         Outcome = "canceled"
	OutcomeKept             Outcome = "kept"
	OutcomeDismissed        Outcome = "dismissed"
	OutcomeStopped          Outcome = "stopped"
	OutcomeRejected         Outcome = "rejected"
	OutcomeFailed           Outcome = "failed"
	OutcomeError            Outcome = "error"
	OutcomeSourceLost       Outcome = "source_lost"
)

// Failed reports an outcome that ended in failure. An undeclared outcome is
// reported as a failure.
func (o Outcome) Failed() bool {
	switch o {
	case OutcomeSatisfied, OutcomeMatched, OutcomeNotice, OutcomeMessage,
		OutcomeRunning, OutcomeCompleted, OutcomeNeedsDecision,
		OutcomeCoverageExceeded, OutcomeResync, OutcomeRedacted,
		OutcomeRevoked, OutcomeUnavailable, OutcomeUnpublished,
		OutcomeDenied, OutcomeTimedOut, OutcomeInterrupted, OutcomePhaseAdvanced,
		OutcomeExpired, OutcomeCanceled, OutcomeKept, OutcomeDismissed, OutcomeStopped:
		return false
	case OutcomeRejected, OutcomeFailed, OutcomeError, OutcomeSourceLost:
		return true
	}
	return true
}
