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
	OutcomeExpired          Outcome = "expired"
	OutcomeCanceled         Outcome = "canceled"
	OutcomeKept             Outcome = "kept"
	OutcomeDismissed        Outcome = "dismissed"
	OutcomeRefused          Outcome = "refused"
	OutcomeRejected         Outcome = "rejected"
	OutcomeFailed           Outcome = "failed"
	OutcomeError            Outcome = "error"
	OutcomeSourceLost       Outcome = "source_lost"
)

// outcomeFailed declares, for every Outcome, whether it reports a failure.
var outcomeFailed = map[Outcome]bool{
	OutcomeSatisfied: false, OutcomeMatched: false, OutcomeNotice: false, OutcomeMessage: false,
	OutcomeRunning: false, OutcomeCompleted: false, OutcomeNeedsDecision: false,
	OutcomeCoverageExceeded: false, OutcomeResync: false, OutcomeRedacted: false,
	OutcomeRevoked: false, OutcomeUnavailable: false, OutcomeUnpublished: false,
	OutcomeDenied: false, OutcomeTimedOut: false, OutcomeInterrupted: false,
	OutcomeExpired: false, OutcomeCanceled: false, OutcomeKept: false, OutcomeDismissed: false,
	OutcomeRefused: true, OutcomeRejected: true, OutcomeFailed: true, OutcomeError: true,
	OutcomeSourceLost: true,
}

// AllOutcomes returns every declared Outcome.
func AllOutcomes() []Outcome {
	out := make([]Outcome, 0, len(outcomeFailed))
	for outcome := range outcomeFailed {
		out = append(out, outcome)
	}
	return out
}

// Failed reports an outcome that ended in failure. An undeclared outcome is
// reported as a failure.
func (o Outcome) Failed() bool {
	failed, declared := outcomeFailed[o]
	return failed || !declared
}
