package messageview

import (
	"strconv"
	"strings"

	"github.com/lycaon/lycaon/internal/actioncard"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/pkg/api"
)

// TranscriptMessage hides tool-step prose without changing recorded history.
func TranscriptMessage(msg api.Message) api.Message {
	return TranscriptMessageWithCallOrigin(msg, "")
}

// TranscriptMessageWithCallOrigin projects one message using the owning
// assistant message's origin for tool-result action cards.
func TranscriptMessageWithCallOrigin(msg api.Message, callOrigin api.MessageOrigin) api.Message {
	return projectMessage(msg, callOrigin, referencedBodies)
}

func projectMessage(msg api.Message, callOrigin api.MessageOrigin, bodies contentBodies) api.Message {
	screened := RedactMessage(ProjectLegacyTruncation(msg))
	out := projectFileEdits(screened)
	if out.Role == api.MessageRoleAssistant && len(out.ToolCalls) > 0 {
		out.Content = ""
		out.ContentParts = nil
		out.Grounding = nil
		out.NavigationRefs = nil
		out.SourceContext = nil
	}
	view := describeActions(projectContent(out, bodies), callOrigin)
	if bodies == wholeBodies {
		return withFileEdits(view, screened)
	}
	return view
}

// describeActions attaches each action's card. It runs on every projection,
// so stored rows never carry descriptors.
func describeActions(projected projectedContent, callOrigin api.MessageOrigin) api.Message {
	msg := projected.msg
	if len(msg.ToolCalls) > 0 {
		calls := append([]api.ToolCall(nil), msg.ToolCalls...)
		for i := range calls {
			if calls[i].ArgsRef != nil && calls[i].Action != nil {
				continue
			}
			call := calls[i]
			if i < len(projected.callArgs) && projected.callArgs[i] != nil {
				call.Args = projected.callArgs[i]
			}
			var purposeMarks []api.RedactedSpan
			if toolcontract.IsClass(call.Name, toolcontract.ClassPythonExecution) {
				purposeMarks = fieldMarks(msg.HostSecretRedaction, "tool_calls."+strconv.Itoa(i)+".args.purpose")
			}
			calls[i].Action = actioncard.ForCall(call, purposeMarks...)
		}
		msg.ToolCalls = calls
	}
	if msg.ToolResult == nil {
		return msg
	}
	result := *msg.ToolResult
	presenterResult := result
	if projected.resultArgs != nil {
		presenterResult.ToolArgs = projected.resultArgs
	}
	marks := fieldMarks(msg.HostSecretRedaction, "tool_result.tool_args.command")
	if program := result.CommandProgram; program != nil {
		described := *program
		described.Activities = append([]api.CommandActivity(nil), program.Activities...)
		for i := range described.Activities {
			action := actioncard.ForActivity(described, described.Activities[i], presenterResult, marks)
			described.Activities[i].Action = &action
		}
		result.CommandProgram = &described
	}
	if result.ToolArgsRef == nil || result.Action == nil {
		resultMarks := marks
		if toolcontract.IsClass(presenterResult.Tool, toolcontract.ClassPythonExecution) {
			resultMarks = fieldMarks(msg.HostSecretRedaction, "tool_result.tool_args.purpose")
		}
		result.Action = actioncard.ForResult(actioncard.ResultInput{
			Result:        presenterResult,
			Marks:         resultMarks,
			WorkerSummary: msg.WorkerSummary,
			CallOrigin:    callOrigin,
		})
	}
	msg.ToolResult = &result
	return msg
}

func fieldMarks(meta *api.HostSecretRedactionMeta, field string) []api.RedactedSpan {
	if meta == nil {
		return nil
	}
	var out []api.RedactedSpan
	for _, span := range meta.Spans {
		if span.Field == field {
			out = append(out, span)
		}
	}
	return out
}

// WorkerSummaryProjection carries the latest durable WorkerSummary and its
// paired SourceContext for a worker job across transcript page boundaries.
// Ord records the durable transcript ordinal of the summary row (0 when
// unavailable in-memory) so older in-page summaries never overwrite a newer
// durable projection.
type WorkerSummaryProjection struct {
	Summary       *api.WorkerSummaryMeta
	SourceContext *api.SourceContext
	Ord           int64
}

// TranscriptMessagesWithContext projects a slice of messages, resolving each
// tool result's call_origin and worker completion summary across page edges.
func TranscriptMessagesWithContext(
	msgs []api.Message,
	extraAssistantOrigins map[string]api.MessageOrigin,
	extraWorkerSummaries map[string]WorkerSummaryProjection,
) []api.Message {
	return projectMessages(msgs, extraAssistantOrigins, extraWorkerSummaries, referencedBodies)
}

// WholeTranscriptMessagesWithContext is TranscriptMessagesWithContext for a copy
// that leaves the host: tool arguments, results and file edits are carried in full.
func WholeTranscriptMessagesWithContext(
	msgs []api.Message,
	extraAssistantOrigins map[string]api.MessageOrigin,
	extraWorkerSummaries map[string]WorkerSummaryProjection,
) []api.Message {
	return projectMessages(msgs, extraAssistantOrigins, extraWorkerSummaries, wholeBodies)
}

func projectMessages(
	msgs []api.Message,
	extraAssistantOrigins map[string]api.MessageOrigin,
	extraWorkerSummaries map[string]WorkerSummaryProjection,
	bodies contentBodies,
) []api.Message {
	originByMsgID := make(map[string]api.MessageOrigin, len(extraAssistantOrigins))
	for id, origin := range extraAssistantOrigins {
		if id != "" && origin != "" {
			originByMsgID[id] = origin
		}
	}
	originByCallID := make(map[string]api.MessageOrigin)
	summaryByJobID := make(map[string]WorkerSummaryProjection, len(extraWorkerSummaries))
	for jobID, proj := range extraWorkerSummaries {
		jobID = strings.TrimSpace(jobID)
		if jobID == "" || proj.Summary == nil {
			continue
		}
		summaryByJobID[jobID] = proj
	}
	for _, msg := range msgs {
		if msg.WorkerSummary != nil {
			if jobID := strings.TrimSpace(msg.WorkerSummary.WorkerID); jobID != "" {
				existing, hasExisting := summaryByJobID[jobID]
				// Never let an older in-page summary overwrite a newer durable projection.
				if !hasExisting || existing.Ord == 0 || msg.Ord >= existing.Ord {
					srcCtx := msg.SourceContext
					if srcCtx == nil {
						srcCtx = msg.WorkerSummary.SourceContext
					}
					summaryByJobID[jobID] = WorkerSummaryProjection{
						Summary:       msg.WorkerSummary,
						SourceContext: srcCtx,
						Ord:           msg.Ord,
					}
				}
			}
		}
		if msg.Role != api.MessageRoleAssistant || msg.Origin == "" {
			continue
		}
		if msg.ID != "" {
			originByMsgID[msg.ID] = msg.Origin
		}
		for _, call := range msg.ToolCalls {
			if call.ID != "" {
				originByCallID[call.ID] = msg.Origin
			}
		}
	}
	out := make([]api.Message, len(msgs))
	for i, msg := range msgs {
		var callOrigin api.MessageOrigin
		if msg.ToolResult != nil {
			if origin := originByCallID[msg.ToolResult.ToolCallID]; origin != "" {
				callOrigin = origin
			} else if origin := originByMsgID[msg.ToolResult.AssistantMessageID]; origin != "" {
				callOrigin = origin
			}
			if msg.WorkerSummary == nil && msg.ToolResult.Dispatch != nil {
				if jobID := strings.TrimSpace(msg.ToolResult.Dispatch.WorkerID); jobID != "" {
					if proj, ok := summaryByJobID[jobID]; ok && proj.Summary != nil {
						msg.WorkerSummary = proj.Summary
						msg.SourceContext = proj.SourceContext
					}
				}
			}
		}
		out[i] = projectMessage(msg, callOrigin, bodies)
	}
	return out
}

// ProjectLegacyTruncation presents historical host diagnostics as an uncertain
// result because those records do not prove whether an invocation completed.
func ProjectLegacyTruncation(msg api.Message) api.Message {
	if msg.Role != api.MessageRoleAssistant || msg.Origin != api.MessageOriginHost || msg.Visibility != api.MessageVisibilityTranscript {
		return msg
	}
	for _, part := range msg.ContentParts {
		if part.Source == api.ContentSourceOutputTruncated && part.Origin == api.MessageOriginHost && part.Authority.Effective() == api.ContentAuthorityNone && part.TrustTier.Effective() == api.ContentTrustTierTrusted {
			msg.Content = api.UnconfirmedStepNotice
			msg.ContentParts = []api.MessageContentPart{{Content: msg.Content, Origin: api.MessageOriginHost, Authority: api.ContentAuthoritySystem, TrustTier: api.ContentTrustTierTrusted}}
			return msg
		}
	}
	return msg
}
