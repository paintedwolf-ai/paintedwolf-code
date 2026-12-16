package llm

import (
	"github.com/lycaon/lycaon/internal/llm/modelinfo"
	"github.com/lycaon/lycaon/pkg/api"
)

// Exclude an unsupported rule as a unit. Device edits retain the source for repair.
func supportedDeviceRules[T interface {
	ModelIDs() modelinfo.ModelIDRuleSpec
}](warnings *[]api.ModelRuleWarning, table api.ModelRuleTable, rules []T) []T {
	kept := make([]T, 0, len(rules))
	for i, rule := range rules {
		if rule.ModelIDs().LegacyMatch != nil {
			*warnings = append(*warnings, api.ModelRuleWarning{Table: table, Index: i, Reason: api.ModelRuleWarningReasonUnsupportedSubstring})
			continue
		}
		kept = append(kept, rule)
	}
	return kept
}
