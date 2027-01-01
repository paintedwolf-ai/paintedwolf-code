package promptloop

import (
	"fmt"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/pkg/api"
)

// ProseTurnToolCallError ends a final, tool-less turn the model answered with
// tool calls instead of a summary. The calls did not run; the provider answered.
type ProseTurnToolCallError struct {
	ProviderID string
	Model      string
	Tools      []string
	// CloseoutReason is why the turn had become its final one.
	CloseoutReason string
}

func (e *ProseTurnToolCallError) Error() string {
	return fmt.Sprintf("final turn answered with %s instead of a summary; the call was not run", strings.Join(e.Tools, ", "))
}

// NoticeCode routes the turn failure to its own notice.
func (e *ProseTurnToolCallError) NoticeCode() api.NoticeCode {
	return api.NoticeCodeTurnCloseoutToolCall
}

// NoticeProseTurnToolCalls supplies the notice's facts.
func (e *ProseTurnToolCallError) NoticeProseTurnToolCalls() (tools []string, closeoutReason string) {
	return append([]string(nil), e.Tools...), e.CloseoutReason
}

func proseTurnToolNames(calls []api.ToolCall) []string {
	names := make([]string, 0, len(calls))
	for _, call := range calls {
		if name := strings.TrimSpace(call.Name); name != "" {
			names = append(names, name)
		}
	}
	return names
}

// onlyCommandCalls reports an answer that is nothing but commands, such as one
// that closes plan items.
func onlyCommandCalls(calls []api.ToolCall) bool {
	return len(calls) > 0 && !slices.ContainsFunc(calls, func(call api.ToolCall) bool {
		return strings.TrimSpace(call.Name) != toolcontract.ToolCommand
	})
}

func proseRetryRequest(req modelcall.CompletionRequest) modelcall.CompletionRequest {
	retryReq := req
	retryReq.ToolUse = modelcall.ToolUseForbidden
	retryReq.Tools = nil
	msgs := make([]api.Message, 0, len(req.Messages)+1)
	msgs = append(msgs, req.Messages...)
	msgs = append(msgs, api.Message{
		Role:       api.MessageRoleUser,
		Origin:     api.MessageOriginHost,
		Visibility: api.MessageVisibilityInternal,
		Content:    "[host:coordinator-closeout]\n\nTool calls are disabled on this final turn, and open checklist items may remain unchecked. Write only the final Markdown report and citations fence now.",
	})
	retryReq.Messages = msgs
	return retryReq
}

// finishProseResponse requests at most one replacement for bookkeeping alone.
// An unoffered call without prose otherwise remains a model miss.
func finishProseResponse(sess *api.Session, st *promptLoopTurnState, completion *modelcall.Completion, providerID, model string, retry bool) (bool, error) {
	kept := retainOfferedToolCalls(nil, "", completion.ToolCalls, workerProseOfferedTools(sess))
	if len(kept) == 0 && len(completion.ToolCalls) > 0 && strings.TrimSpace(completion.Content) == "" {
		if !retry && onlyCommandCalls(completion.ToolCalls) {
			return true, nil
		}
		return false, &ProseTurnToolCallError{ProviderID: providerID, Model: model, Tools: proseTurnToolNames(completion.ToolCalls), CloseoutReason: st.closeoutCauseTextOrEmpty()}
	}
	completion.ToolCalls = kept
	return false, nil
}
