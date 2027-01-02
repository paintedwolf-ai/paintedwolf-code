package toolrejection

// RefusalCause names the single authority layer that withheld an operation.
type RefusalCause string

const (
	RefusalCauseAskMode          RefusalCause = "ask_mode"
	RefusalCauseStartedInAskMode RefusalCause = "started_in_ask_mode"
	RefusalCausePosture          RefusalCause = "posture"
	RefusalCauseStep             RefusalCause = "step"
	RefusalCauseProfile          RefusalCause = "profile"
)

// AllRefusalCauses returns the closed vocabulary of refusal causes.
func AllRefusalCauses() []RefusalCause {
	return []RefusalCause{
		RefusalCauseAskMode,
		RefusalCauseStartedInAskMode,
		RefusalCausePosture,
		RefusalCauseStep,
		RefusalCauseProfile,
	}
}

// Valid reports whether c is one of the declared refusal causes.
func (c RefusalCause) Valid() bool {
	switch c {
	case RefusalCauseAskMode, RefusalCauseStartedInAskMode, RefusalCausePosture, RefusalCauseStep, RefusalCauseProfile:
		return true
	default:
		return false
	}
}
