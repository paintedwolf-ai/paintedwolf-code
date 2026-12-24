package settings

import (
	"errors"
	"fmt"

	"github.com/lycaon/lycaon/internal/recordrelations"
)

// ErrCoordinationRecordsAskForbidden reports a records approval rule that sets
// ask on the coordination record kind. Coordination records may only be denied.
var ErrCoordinationRecordsAskForbidden = errors.New("records approval rule for coordination may only be deny, not ask")

// RecordsRuleConfigError is a typed configuration error for an invalid records approval rule.
type RecordsRuleConfigError struct {
	Kind   recordrelations.Kind
	Effect ApprovalEffect
	RuleID string
	Reason string
}

func (e *RecordsRuleConfigError) Error() string {
	if e.Reason == "coordination_ask_forbidden" {
		return fmt.Sprintf("records approval rule for %q may only be deny, not %q", e.Kind, e.Effect)
	}
	return fmt.Sprintf("invalid records approval rule for %q (%q)", e.Kind, e.Effect)
}

func (e *RecordsRuleConfigError) Unwrap() error {
	if e.Reason == "coordination_ask_forbidden" {
		return ErrCoordinationRecordsAskForbidden
	}
	return nil
}

// EvaluateRecordsRules returns the strictest effect declared by rules for kind:
// deny takes precedence over ask, and empty means allowed. The coordination
// kind may only be denied.
func EvaluateRecordsRules(rules []ApprovalRule, kind recordrelations.Kind) ApprovalEffect {
	effect := ApprovalEffect("")
	for _, r := range rules {
		if r.Category != ApprovalCategoryRecords || r.Pattern != string(kind) {
			continue
		}
		if r.Effect == ApprovalEffectDeny {
			return ApprovalEffectDeny
		}
		if r.Effect == ApprovalEffectAsk && kind != recordrelations.CoordinationKind {
			effect = ApprovalEffectAsk
		}
	}
	return effect
}
