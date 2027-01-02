package feedback

import (
	"strings"

	"github.com/lycaon/lycaon/internal/conditions"
)

// WithReviewAgents stamps the verdict-owed reviewer roster into gate-feedback
// extras as `review_agents` (backtick-quoted, comma-joined) so evidence-gate
// satisfy copy can name the reviewers a terminal verdict requires.
func WithReviewAgents(extras map[string]any, agents []string) map[string]any {
	if extras == nil {
		extras = map[string]any{}
	}
	parts := make([]string, 0, len(agents))
	for _, a := range agents {
		a = strings.TrimSpace(a)
		if a == "" {
			continue
		}
		parts = append(parts, "`"+a+"`")
	}
	if len(parts) > 0 {
		extras["review_agents"] = strings.Join(parts, ", ")
	}
	return extras
}

// WithRequireThreatModel records whether the current phase requires a threat model in fanout_plan.
func WithRequireThreatModel(extras map[string]any, required bool) map[string]any {
	if extras == nil {
		extras = map[string]any{}
	}
	if required {
		extras["require_threat_model"] = true
	}
	return extras
}

// readerFactsKey carries the turn reader's facts in a gate feedback context;
// signal templates read them as top-level variables beside `context`.
const readerFactsKey = "reader_facts"

// WithReaderFacts adds the turn reader's facts so a gate leaf can guard a tool
// mention on the fact that makes it true.
func WithReaderFacts(extras, facts map[string]any) map[string]any {
	if extras == nil {
		extras = map[string]any{}
	}
	if len(facts) > 0 {
		extras[readerFactsKey] = facts
	}
	return extras
}

// PlanStubGateExtras builds gate-feedback context extras for plan_stub_valid diagnostics.
// Empty content yields stub_sections_missing=true with the full required list.
func PlanStubGateExtras(planContent string) map[string]any {
	// The full required set is headings plus structured frontmatter fields; the
	// agent has to write both to satisfy the gate.
	required := conditions.PlanStubRequiredLabels()
	missing := conditions.PlanStubMissingRequired(planContent)
	present := conditions.MarkdownH2Headings(planContent)
	return map[string]any{
		"stub_sections_missing":   len(missing) > 0,
		"missing_stub_required":   missing,
		"present_h2":              present,
		"missing_stub_required_s": strings.Join(missing, ", "),
		"present_h2_s":            strings.Join(present, ", "),
		"required_stub_labels":    required,
		"required_stub_labels_s":  strings.Join(required, ", "),
	}
}
