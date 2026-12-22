package inject

import "github.com/lycaon/lycaon/internal/pongoplain"

// Render budgets bound every injected collection.
const (
	// MaxScopeOutlineSymbols bounds one scoped file's structural outline.
	MaxScopeOutlineSymbols = 40
	// MaxScopeFileOrientations bounds how many scoped files carry an outline.
	MaxScopeFileOrientations = 24
	// MaxScopePaths bounds the suggested paths restated to the worker.
	MaxScopePaths = 64
	// MaxCharterItems bounds one model-authored charter list.
	MaxCharterItems = 24
	// MaxForwardedAttachments bounds the attachments restated to the worker.
	MaxForwardedAttachments = 24
	// MaxRecordedVerdicts bounds the run's stamped review_loop verdicts carried
	// into one assignment.
	MaxRecordedVerdicts = 8
	// MaxRecordedVerdictFields bounds one carried verdict's members.
	MaxRecordedVerdictFields = 16
)

// renderCeiling is the hard limit every budget above must stay under.
const renderCeiling = pongoplain.MaxCollectionItems

// Closed-set list keys for worker-task-assignment elisions.
const (
	CutListKnownFacts       = "known_facts"
	CutListConstraints      = "constraints"
	CutListDoneWhen         = "done_when"
	CutListContextRefs      = "context_refs"
	CutListScopePaths       = "scope_paths"
	CutListAttachments      = "attachments"
	CutListRecordedVerdicts = "recorded_verdicts"
	CutListVerdictFields    = "verdict_fields"
	CutListOutlineSymbols   = "outline_symbols"
)

// Closed-set list keys for worker-leg partial_collections.
const (
	CutListChecklist          = "checklist"
	CutListSiblingNotes       = "sibling_notes"
	CutListReservedPaths      = "reserved_paths"
	CutListFailedLeaves       = "failed_leaves"
	CutListCompletionCriteria = "completion_criteria"
	CutListAllowedTools       = "allowed_tools"
	CutListScanDigest         = "scan_digest"
	CutListLayoutTopLevel     = "layout_top_level"
)

// CutList names one shortened list and how much of it the reader sees.
type CutList struct {
	List    string
	Subject string
	Shown   int
	Omitted int
}

// bound truncates items to budget and reports how many it dropped.
func bound[T any](items []T, budget int) ([]T, int) {
	if budget <= 0 || len(items) <= budget {
		return items, 0
	}
	return items[:budget], len(items) - budget
}

func cutListRows(items []CutList) []map[string]any {
	if len(items) == 0 {
		return nil
	}
	rows := make([]map[string]any, len(items))
	for i, item := range items {
		row := map[string]any{
			"list":    item.List,
			"shown":   item.Shown,
			"omitted": item.Omitted,
			"total":   item.Shown + item.Omitted,
		}
		if item.Subject != "" {
			row["subject"] = item.Subject
		}
		rows[i] = row
	}
	return rows
}
