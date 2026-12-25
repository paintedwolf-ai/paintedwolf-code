package promptloop

import (
	"context"
	"encoding/json"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/hostmarker"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/pkg/api"
)

// keepRetainedForObservers retires a pinned report before any call with effects can
// produce an outcome and keeps it through calls that only observe, which a repair may
// need. A command states its effects only once it has run, so the returned settle
// retires the pin then if it reports any.
func (l *turnCloseout) keepRetainedForObservers(ctx context.Context, sessionID string, st *promptLoopTurnState, calls []api.ToolCall) func([]api.Message, string) {
	var commands []string
	for _, call := range calls {
		// Admission rejects this unoffered call on a citation-only request.
		// A refused user interaction cannot consume the pinned answer.
		if st != nil && st.citationRepair && call.Name == toolcontract.ToolAskUser {
			continue
		}

		contract, known := registryContract(l.Context.Deps.Tools, call.Name)
		switch {
		case known && (contract.Lifecycle == toolcontract.LifecycleReadOnly || contract.SurveyNeutral):
		case known && call.Name == toolcontract.ToolCommand:
			commands = append(commands, call.ID)
		default:
			l.resumeWork(ctx, sessionID, st)
			return func([]api.Message, string) {}
		}
	}
	return func(history []api.Message, assistantMessageID string) {
		if commandsHadEffects(history, assistantMessageID, commands) {
			l.resumeWork(ctx, sessionID, st)
		}
	}
}

// commandsHadEffects reports whether any of the batch's named commands had effects.
func commandsHadEffects(history []api.Message, assistantMessageID string, commands []string) bool {
	settled := 0
	for _, msg := range history {
		result := msg.ToolResult
		if msg.Role != api.MessageRoleTool || result == nil || strings.TrimSpace(result.AssistantMessageID) != assistantMessageID || !slices.Contains(commands, result.ToolCallID) {
			continue
		}
		if commandHadEffects(result) {
			return true
		}
		settled++
	}
	return settled != len(commands)
}

// commandHadEffects reads the host's own program outcome. A command that did not
// settle, or whose outcome cannot be read, may have had effects.
func commandHadEffects(result *api.ToolResult) bool {
	var outcome struct {
		State            api.CommandProgramState `json:"state"`
		CompletedEffects *int                    `json:"completed_effects"`
		UncertainEffects *int                    `json:"uncertain_effects"`
	}
	_, body, _, parsed := hostmarker.SplitToolJSONBody(result.Content)
	return !parsed || json.Unmarshal([]byte(body), &outcome) != nil || outcome.State != api.CommandProgramStateCompleted ||
		outcome.CompletedEffects == nil || outcome.UncertainEffects == nil || *outcome.CompletedEffects != 0 || *outcome.UncertainEffects != 0
}
