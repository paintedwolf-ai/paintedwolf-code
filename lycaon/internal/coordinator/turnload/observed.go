package turnload

import (
	"slices"

	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/pkg/api"
)

// Observed is what the calls of a turn did, as their results record it.
type Observed struct{ ChangedFiles, DirectedWorker bool }

// Note adds what one call did.
func (o *Observed) Note(result *api.ToolResult) {
	o.ChangedFiles = o.ChangedFiles || result.ChangedFiles()
	o.DirectedWorker = o.DirectedWorker || len(result.StartedWorkers()) > 0 ||
		result != nil && slices.Contains(result.RecordsChanged, string(recordrelations.Instructions))
}

// ObservedKind is the kind a turn had, read from the tools it called and from
// what the calls did, never from what the agent said.
func ObservedKind(called []string, did Observed) string {
	if len(called) == 0 {
		return KindAnswerOnly
	}
	set := make(map[string]bool, len(called))
	for _, name := range called {
		set[name] = true
	}
	switch {
	case did.DirectedWorker || slices.ContainsFunc(called, startedWorkerInOlderChats):
		return KindDelegate
	case did.ChangedFiles || set["write"] || set["edit"] || set["replace_lines"] || set["code_rewrite"] || set["jq_edit"] || set["delete"] || set["move"] || set["copy"]:
		return KindChange
	case set["command"] || set["terminal_open"]:
		return KindRun
	default:
		return KindInspect
	}
}

// startedWorkerInOlderChats names the released tools that started workers before
// their results recorded it.
func startedWorkerInOlderChats(tool string) bool {
	return toolcontract.IsClass(tool, toolcontract.ClassStartsWorkerRound)
}
