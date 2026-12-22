package inject

import (
	"strings"

	"github.com/lycaon/lycaon/internal/pongoplain"
	"github.com/lycaon/lycaon/pkg/api"
)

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

// Closed-set list keys for worker-task-assignment and worker-round elisions.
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
	List       string
	Subject    string
	Supplement bool
	Shown      int
	Omitted    int
}

// bound truncates items to budget and reports how many it dropped.
func bound[T any](items []T, budget int) ([]T, int) {
	if budget <= 0 || len(items) <= budget {
		return items, 0
	}
	return items[:budget], len(items) - budget
}

// boundWorkerCharter trims and bounds every list on a charter and its optional
// coordinator supplement, returning the bounded charter and one CutList fact
// per shortened list.
func boundWorkerCharter(c api.WorkerTaskCharter) (api.WorkerTaskCharter, []CutList) {
	var elisions []CutList
	boundList := func(list string, supplement bool, items []string) []string {
		kept, elided := bound(trimWorkerCharterItems(items), MaxCharterItems)
		if elided > 0 {
			elisions = append(elisions, CutList{List: list, Supplement: supplement, Shown: len(kept), Omitted: elided})
		}
		return kept
	}
	out := api.WorkerTaskCharter{
		Goal:          strings.TrimSpace(c.Goal),
		SharedContext: c.SharedContext,
		KnownFacts:    boundList(CutListKnownFacts, false, c.KnownFacts),
		Constraints:   boundList(CutListConstraints, false, c.Constraints),
		DoneWhen:      boundList(CutListDoneWhen, false, c.DoneWhen),
		ContextRefs:   boundList(CutListContextRefs, false, c.ContextRefs),
	}
	if c.Supplement != nil {
		supp := api.WorkerTaskCharter{
			Goal:          strings.TrimSpace(c.Supplement.Goal),
			SharedContext: c.Supplement.SharedContext,
			KnownFacts:    boundList(CutListKnownFacts, true, c.Supplement.KnownFacts),
			Constraints:   boundList(CutListConstraints, true, c.Supplement.Constraints),
			DoneWhen:      boundList(CutListDoneWhen, true, c.Supplement.DoneWhen),
			ContextRefs:   boundList(CutListContextRefs, true, c.Supplement.ContextRefs),
		}
		out.Supplement = &supp
	}
	return out, elisions
}

func cutListRows(items []CutList) []map[string]any {
	if len(items) == 0 {
		return nil
	}
	rows := make([]map[string]any, len(items))
	for i, item := range items {
		row := map[string]any{
			"list":       item.List,
			"supplement": item.Supplement,
			"shown":      item.Shown,
			"omitted":    item.Omitted,
			"total":      item.Shown + item.Omitted,
		}
		if item.Subject != "" {
			row["subject"] = item.Subject
		}
		rows[i] = row
	}
	return rows
}
