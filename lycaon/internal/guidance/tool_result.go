package guidance

import (
	"strings"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/pkg/api"
)

// ComposeToolResult builds the wire ToolResult from stated facts.
// It does not interpret the body.
func ComposeToolResult(content string, facts ToolResultFacts) *api.ToolResult {
	content = strings.TrimSpace(content)
	if content == "" && facts.HostNote == "" {
		return nil
	}
	return &api.ToolResult{
		Content:      content,
		Outcome:      facts.Resolution(),
		Codes:        policycode.Strings(facts.Codes),
		Feedback:     feedbackForFacts(facts),
		UiVisibility: facts.PrimaryCode().UIVisibility(),
	}
}

func feedbackForFacts(facts ToolResultFacts) []api.ToolFeedback {
	out := make([]api.ToolFeedback, 0, len(facts.Feedback))
	seen := map[string]bool{}
	for _, item := range facts.Feedback {
		out = append(out, api.ToolFeedback{Code: item.Code, Details: cloneDetails(item.Details), Subject: cloneFeedbackSubject(item.Subject)})
		seen[item.Code] = true
	}
	for _, code := range facts.Codes {
		if !seen[code.String()] {
			out = append(out, api.ToolFeedback{Code: code.String()})
		}
	}
	return out
}

// StartsWorkerRound reports a tool whose result can start a worker round: a
// task dispatch, or an instruction that admits a new round. That result is
// where the round's completion lands.
func StartsWorkerRound(toolName string) bool {
	return toolcontract.IsClass(toolName, toolcontract.ClassStartsWorkerRound)
}

// ApplyTaskDispatchMetadata stamps producer-stated worker identity.
func ApplyTaskDispatchMetadata(toolName string, tr *api.ToolResult, dispatch *api.WorkerDispatch) {
	if tr == nil || !StartsWorkerRound(toolName) {
		return
	}
	normalizedTool := strings.TrimSpace(strings.ToLower(toolName))
	tr.Tool = normalizedTool
	if dispatch == nil || strings.TrimSpace(dispatch.WorkerID) == "" {
		return
	}
	copy := *dispatch
	tr.Dispatch = &copy
	// Worker dispatches remain visible in parent chat.
	tr.UiVisibility = api.ToolResultUiVisibilityNormal
}
