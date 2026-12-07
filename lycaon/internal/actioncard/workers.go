package actioncard

import (
	"strings"

	"github.com/lycaon/lycaon/internal/workercompletionxml"
	"github.com/lycaon/lycaon/pkg/api"
)

const (
	maxWorkerPreviewLines     = 4
	maxWorkerPreviewLineRunes = 240
)

func init() {
	register(taskResult, "task", "delegate_dispatch")
	register(instructWorkerResult, "instruct_worker")
	register(workerCancelResult, "worker_cancel")
	register(answerDecisionResult, "answer_decision")
}

// workerCallParts sets the running row target and ran text for worker calls.
func workerCallParts(call api.ToolCall) (rowTarget, ran, noun string, ok bool) {
	switch call.Name {
	case "task", "delegate_dispatch":
		name := firstNonEmpty(trimmedArg(call.Args, "name"), "Worker")
		goal := firstNonEmpty(briefGoal(call.Args), name)
		return name, goal, "brief", true
	case "instruct_worker":
		worker := trimmedArg(call.Args, "worker")
		return worker, firstNonEmpty(trimmedArg(call.Args, "instructions"), worker), "message", true
	case "worker_cancel":
		worker := trimmedArg(call.Args, "worker")
		if reason := trimmedArg(call.Args, "reason"); reason != "" {
			return worker, reason, "message", true
		}
		return worker, worker, "target", true
	case "answer_decision":
		worker := trimmedArg(call.Args, "worker")
		return worker, firstNonEmpty(trimmedArg(call.Args, "answer"), worker), "message", true
	default:
		return "", "", "", false
	}
}

func taskResult(in ResultInput) Parts {
	result := in.Result
	ws := in.WorkerSummary
	isHostPair := in.CallOrigin == api.MessageOriginHost

	parts := Parts{
		Row:      []api.ActionFactKind{api.ActionFactWorker, api.ActionFactResult},
		OmitTook: true,
	}
	if isHostPair {
		parts.Label = "Worker finished"
		if ws != nil && ws.Status == api.WorkerSummaryStatusHeld {
			parts.Label = "Worker paused"
		}
		workerName := firstNonEmpty(workerSummaryName(ws), trimmedArg(result.ToolArgs, "name"), "Worker")
		parts.RowTarget = workerName
		parts.Ran = firstNonEmpty(workerSummaryName(ws), briefGoal(result.ToolArgs), "Worker")
		parts.Noun = "target"
	} else {
		name := firstNonEmpty(trimmedArg(result.ToolArgs, "name"), workerSummaryName(ws), "Worker")
		parts.RowTarget = name
		parts.Ran = firstNonEmpty(briefGoal(result.ToolArgs), trimmedArg(result.ToolArgs, "name"))
		parts.Noun = "brief"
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
		parts.Preview = workerSummaryPreview(ws)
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
	worker := firstNonEmpty(trimmedArg(result.ToolArgs, "worker"), workerSummaryName(ws))

	parts := Parts{
		RowTarget: worker,
		Ran:       firstNonEmpty(trimmedArg(result.ToolArgs, "instructions"), worker),
		Noun:      "message",
		Row:       []api.ActionFactKind{api.ActionFactWorker, api.ActionFactResult},
		OmitTook:  true,
	}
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
		parts.Preview = workerSummaryPreview(ws)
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
	worker := trimmedArg(result.ToolArgs, "worker")
	parts := Parts{
		RowTarget: worker,
		Row:       []api.ActionFactKind{api.ActionFactWorker, api.ActionFactResult},
		OmitTook:  true,
	}
	if reason := trimmedArg(result.ToolArgs, "reason"); reason != "" {
		parts.Ran = reason
		parts.Noun = "message"
	} else {
		parts.Ran = worker
		parts.Noun = "target"
	}
	if resultStatus(result) == statusError {
		return parts
	}
	if stated, ok := factOf(result.CardFacts, api.ActionFactResult); ok && stated.Outcome != "" {
		parts.Facts = append(parts.Facts, stated)
	} else {
		parts.Facts = append(parts.Facts, resultFact("canceled"))
	}
	return parts
}

func answerDecisionResult(in ResultInput) Parts {
	result := in.Result
	worker := trimmedArg(result.ToolArgs, "worker")
	parts := Parts{
		RowTarget: worker,
		Ran:       firstNonEmpty(trimmedArg(result.ToolArgs, "answer"), worker),
		Noun:      "message",
		Row:       []api.ActionFactKind{api.ActionFactWorker, api.ActionFactResult},
		OmitTook:  true,
	}
	if resultStatus(result) == statusError {
		return parts
	}
	parts.Facts = append(parts.Facts, resultFact("answered"))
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

func workerSummaryPreview(ws *api.WorkerSummaryMeta) *api.ActionPreview {
	if ws == nil || strings.TrimSpace(ws.Envelope) == "" {
		return nil
	}
	doc, ok := workercompletionxml.Unmarshal(ws.Envelope)
	if !ok || (strings.TrimSpace(doc.State) == "" && strings.TrimSpace(doc.AgentType) == "") || strings.TrimSpace(doc.Summary) == "" {
		return nil
	}
	rawLines := strings.Split(strings.ReplaceAll(strings.TrimSpace(doc.Summary), "\r\n", "\n"), "\n")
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
	shownCount := min(len(nonEmpty), maxWorkerPreviewLines)
	lines := make([]api.ActionPreviewLine, shownCount)
	for i := range shownCount {
		lines[i] = api.ActionPreviewLine{Text: boundPreviewLine(nonEmpty[i], maxWorkerPreviewLineRunes)}
	}
	preview := &api.ActionPreview{
		Kind:  "output",
		Lines: lines,
	}
	if len(nonEmpty) > maxWorkerPreviewLines {
		preview.LinesOmitted = len(nonEmpty) - maxWorkerPreviewLines
	}
	return preview
}

func boundPreviewLine(text string, limit int) string {
	runes := []rune(text)
	if len(runes) <= limit {
		return text
	}
	return string(runes[:limit-1]) + "…"
}
