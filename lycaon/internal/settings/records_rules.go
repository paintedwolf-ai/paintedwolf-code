package settings

import (
	"github.com/lycaon/lycaon/internal/recordrelations"
)

// EvaluateRecordsRules returns the strictest effect declared by rules for kind:
// deny takes precedence over ask, and empty means allowed.
func EvaluateRecordsRules(rules []ApprovalRule, kind recordrelations.Kind) ApprovalEffect {
	effect := ApprovalEffect("")
	for _, r := range rules {
		if r.Category != ApprovalCategoryRecords || r.Pattern != string(kind) {
			continue
		}
		if r.Effect == ApprovalEffectDeny {
			return ApprovalEffectDeny
		}
		if r.Effect == ApprovalEffectAsk {
			effect = ApprovalEffectAsk
		}
	}
	return effect
}
