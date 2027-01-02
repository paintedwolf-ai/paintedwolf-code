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

// UpgradeAskRefusalCause updates ask_mode causes in data to cause (typically
// started_in_ask_mode) without overwriting posture, step, or profile causes.
func UpgradeAskRefusalCause(data map[string]any, cause RefusalCause) {
	if data == nil {
		return
	}
	if cur, _ := data["refusal_cause"].(string); cur == string(RefusalCauseAskMode) {
		data["refusal_cause"] = string(cause)
	}
	if mixed, _ := data["refusal_cause_mixed"].(bool); mixed {
		for _, key := range []string{"denied_mutation_cause", "denied_external_exec_cause", "denied_network_egress_cause"} {
			if cur, _ := data[key].(string); cur == string(RefusalCauseAskMode) {
				data[key] = string(cause)
			}
		}
	}
}
