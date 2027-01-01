package promptloop

import (
	"context"
	"encoding/json"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/hostmarker"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/pkg/api"
)

// retireBeforeEffects retires a pinned report before the batch is recorded as started, if
// it holds a call with effects: a restart must not find the old report beside them. Calls
// that only observe keep it, since a repair may need them. A command states its effects
// only once it has run: see retireAfterCommands.
func (l *turnCloseout) retireBeforeEffects(ctx context.Context, sessionID string, st *promptLoopTurnState, calls []api.ToolCall) {
	if st == nil {
		return
	}
	for _, call := range calls {
		// Admission refuses a question while only citations are corrected.
		if st.citationRepair && call.Name == toolcontract.ToolAskUser {
			continue
		}
		contract, known := registryContract(l.Context.Deps.Tools, call.Name)
		observes := contract.Lifecycle == toolcontract.LifecycleReadOnly || contract.SurveyNeutral || call.Name == toolcontract.ToolCommand
		if !known || !observes {
			l.resumeWork(ctx, sessionID, st)
			return
		}
	}
}

// retireAfterCommands retires a pinned report if a command of the settled batch had
// effects.
func (l *turnCloseout) retireAfterCommands(ctx context.Context, sessionID string, st *promptLoopTurnState, calls []api.ToolCall, history []api.Message, assistantMessageID string) {
	var commands []string
	for _, call := range calls {
		if call.Name == toolcontract.ToolCommand {
			commands = append(commands, call.ID)
		}
	}
	if st != nil && commandsHadEffects(history, assistantMessageID, commands) {
		l.resumeWork(ctx, sessionID, st)
	}
}

// leftUnstarted reports a call the host settled without starting it.
func leftUnstarted(result *api.ToolResult) bool {
	return slices.Contains(result.Codes, policycode.ToolBatchNotRun.String())
}

// batchNeverStarted reports a batch that the host settled before its first call.
func batchNeverStarted(history []api.Message, assistantMessageID string) bool {
	unstarted := false
	for _, msg := range history {
		if result := msg.ToolResult; result != nil && strings.TrimSpace(result.AssistantMessageID) == assistantMessageID {
			if !leftUnstarted(result) {
				return false
			}
			unstarted = true
		}
	}
	return unstarted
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

// commandHadEffects reads the host's own record. A command the host never started had
// none; one that did not settle, or whose outcome cannot be read, may have had some.
func commandHadEffects(result *api.ToolResult) bool {
	if refused := result.Invocation; leftUnstarted(result) || refused != nil && refused.Status == api.InvocationStatusRejected && !refused.Invoked {
		return false
	}
	var outcome struct {
		State            api.CommandProgramState `json:"state"`
		CompletedEffects *int                    `json:"completed_effects"`
		UncertainEffects *int                    `json:"uncertain_effects"`
	}
	_, body, _, parsed := hostmarker.SplitToolJSONBody(result.Content)
	return !parsed || json.Unmarshal([]byte(body), &outcome) != nil || outcome.State != api.CommandProgramStateCompleted ||
		outcome.CompletedEffects == nil || outcome.UncertainEffects == nil || *outcome.CompletedEffects != 0 || *outcome.UncertainEffects != 0
}
