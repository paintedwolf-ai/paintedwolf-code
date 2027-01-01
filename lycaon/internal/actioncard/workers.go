package actioncard

import (
	"strings"

	"github.com/lycaon/lycaon/internal/workercompletionxml"
	"github.com/lycaon/lycaon/pkg/api"
)

const (
	maxPreviewLines         = 4
	maxPreviewLineGraphemes = 240
	maxPreviewLineBytes     = maxPreviewLineGraphemes * 4
)

func init() {
	register(taskResult, "task")
	register(instructWorkerResult, "instruct_worker")
	register(workerCancelResult, "worker_cancel")
	register(answerDecisionResult, "answer_decision")
}

// workerArgs is the row target, ran text and noun a worker tool's arguments
// state. Running and settled cards share it; a settled card passes the worker
// summary's name for calls whose arguments name no worker.
type workerArgs struct{ target, ran, noun string }

func workerArgParts(tool string, args map[string]any, summaryName string) (workerArgs, bool) {
	switch tool {
	case "task":
		stated := firstNonEmpty(trimmedArg(args, "name"), summaryName)
		return workerArgs{target: firstNonEmpty(stated, "Worker"), ran: firstNonEmpty(briefGoal(args), stated), noun: "brief"}, true
	case "instruct_worker":
		worker := firstNonEmpty(trimmedArg(args, "worker"), summaryName)
		return workerArgs{target: worker, ran: firstNonEmpty(trimmedArg(args, "instructions"), worker), noun: "message"}, true
	case "worker_cancel":
		worker := firstNonEmpty(trimmedArg(args, "worker"), summaryName)
		if reason := trimmedArg(args, "reason"); reason != "" {
			return workerArgs{target: worker, ran: reason, noun: "message"}, true
		}
		return workerArgs{target: worker, ran: worker, noun: "target"}, true
	case "answer_decision":
		worker := firstNonEmpty(trimmedArg(args, "worker"), summaryName)
		return workerArgs{target: worker, ran: firstNonEmpty(trimmedArg(args, "answer"), worker), noun: "message"}, true
	default:
		return workerArgs{}, false
	}
}

// workerResultParts starts a settled worker card from its arguments.
func workerResultParts(in ResultInput) Parts {
	stated, _ := workerArgParts(in.Result.Tool, in.Result.ToolArgs, workerSummaryName(in.WorkerSummary))
	return Parts{
		RowTarget: stated.target,
		Ran:       stated.ran,
		Noun:      stated.noun,
		Row:       []api.ActionFactKind{api.ActionFactWorker, api.ActionFactResult},
		OmitTook:  true,
	}
}

func taskResult(in ResultInput) Parts {
	result := in.Result
	ws := in.WorkerSummary
	isHostPair := in.CallOrigin == api.MessageOriginHost

	parts := workerResultParts(in)
	if isHostPair {
		parts.Label = "Worker finished"
		if ws != nil && ws.Status == api.WorkerSummaryStatusHeld {
			parts.Label = "Worker paused"
		}
		// A host-written completion names the worker it reports on.
		parts.RowTarget = firstNonEmpty(workerSummaryName(ws), parts.RowTarget)
		parts.Ran = firstNonEmpty(workerSummaryName(ws), briefGoal(result.ToolArgs), "Worker")
		parts.Noun = "target"
	}

	if resultStatus(result) == statusError {
		return parts
	}

	role := firstNonEmpty(
		dispatchAgentType(result.Dispatch),
		workerSummaryAgentType(ws),
		trimmedArg(result.ToolArgs, "agent_type"),
		trimmedArg(result.ToolArgs, "subagent_type"),
	)
	if ws != nil && ws.Status != "" {
		parts.Facts = append(parts.Facts, api.ActionFact{
			Kind:  api.ActionFactWorker,
			Role:  role,
			State: string(ws.Status),
		})
		if ws.Status == api.WorkerSummaryStatusFailed {
			parts.Status = statusError
		}
		parts.Preview, parts.HostNote = workerSummaryText(ws)
	} else if result.Dispatch != nil && strings.TrimSpace(result.Dispatch.WorkerID) != "" {
		parts.Facts = append(parts.Facts, api.ActionFact{
			Kind:  api.ActionFactWorker,
			Role:  role,
			State: "started",
		})
	}
	return parts
}

func instructWorkerResult(in ResultInput) Parts {
	result := in.Result
	ws := in.WorkerSummary
	parts := workerResultParts(in)
	if resultStatus(result) == statusError {
		return parts
	}

	role := firstNonEmpty(
		dispatchAgentType(result.Dispatch),
		workerSummaryAgentType(ws),
		statedWorkerRole(result.CardFacts),
	)
	if ws != nil && ws.Status != "" {
		parts.Facts = append(parts.Facts, api.ActionFact{
			Kind:  api.ActionFactWorker,
			Role:  role,
			State: string(ws.Status),
		})
		if ws.Status == api.WorkerSummaryStatusFailed {
			parts.Status = statusError
		}
		parts.Preview, parts.HostNote = workerSummaryText(ws)
	} else if result.Dispatch != nil && strings.TrimSpace(result.Dispatch.WorkerID) != "" {
		parts.Facts = append(parts.Facts, api.ActionFact{
			Kind:  api.ActionFactWorker,
			Role:  role,
			State: "started",
		})
	}
	return parts
}

func workerCancelResult(in ResultInput) Parts {
	result := in.Result
	parts := workerResultParts(in)
	if resultStatus(result) == statusError {
		return parts
	}
	if stated, ok := factOf(result.CardFacts, api.ActionFactResult); ok && stated.Outcome != "" {
		parts.Facts = append(parts.Facts, stated)
	} else {
		parts.Facts = append(parts.Facts, resultFact(api.ActionResultOutcomeCanceled))
	}
	return parts
}

func answerDecisionResult(in ResultInput) Parts {
	result := in.Result
	parts := workerResultParts(in)
	if resultStatus(result) == statusError {
		return parts
	}
	parts.Facts = append(parts.Facts, resultFact(api.ActionResultOutcomeAnswered))
	return parts
}

func trimmedArg(args map[string]any, key string) string {
	raw, _ := args[key].(string)
	return strings.TrimSpace(raw)
}

func briefGoal(args map[string]any) string {
	if brief, ok := args["brief"].(map[string]any); ok {
		if goal := trimmedArg(brief, "goal"); goal != "" {
			return goal
		}
	}
	for _, key := range []string{"description", "task", "prompt"} {
		if goal := trimmedArg(args, key); goal != "" {
			return goal
		}
	}
	return ""
}

func dispatchAgentType(dispatch *api.WorkerDispatch) string {
	if dispatch == nil {
		return ""
	}
	return strings.TrimSpace(dispatch.AgentType)
}

func workerSummaryName(ws *api.WorkerSummaryMeta) string {
	if ws == nil {
		return ""
	}
	return strings.TrimSpace(ws.WorkerName)
}

func workerSummaryAgentType(ws *api.WorkerSummaryMeta) string {
	if ws == nil {
		return ""
	}
	return strings.TrimSpace(ws.AgentType)
}

func statedWorkerRole(facts []api.ActionFact) string {
	if fact, ok := factOf(facts, api.ActionFactWorker); ok {
		return strings.TrimSpace(fact.Role)
	}
	return ""
}

// workerSummaryText is the worker's own words and, apart from them, what the
// host says about its report.
func workerSummaryText(ws *api.WorkerSummaryMeta) (*api.ActionPreview, string) {
	if ws == nil || strings.TrimSpace(ws.Envelope) == "" {
		return nil, ""
	}
	doc, ok := workercompletionxml.Unmarshal(ws.Envelope)
	if !ok || (strings.TrimSpace(doc.State) == "" && strings.TrimSpace(doc.AgentType) == "") {
		return nil, ""
	}
	return textPreview(string(doc.Summary)), strings.TrimSpace(string(doc.PolicyNotice))
}

func textPreview(said string) *api.ActionPreview {
	rawLines := strings.Split(strings.ReplaceAll(said, "\r\n", "\n"), "\n")
	var nonEmpty []string
	for _, line := range rawLines {
		trimmed := strings.TrimSpace(line)
		if trimmed != "" {
			nonEmpty = append(nonEmpty, trimmed)
		}
	}
	if len(nonEmpty) == 0 {
		return nil
	}
	shownCount := min(len(nonEmpty), maxPreviewLines)
	lines := make([]api.ActionPreviewLine, shownCount)
	for i := range shownCount {
		lines[i] = api.ActionPreviewLine{Text: boundGraphemes(nonEmpty[i], maxPreviewLineGraphemes, maxPreviewLineBytes)}
	}
	preview := &api.ActionPreview{
		Kind:  "output",
		Lines: lines,
	}
	if len(nonEmpty) > maxPreviewLines {
		preview.LinesOmitted = len(nonEmpty) - maxPreviewLines
	}
	return preview
}
