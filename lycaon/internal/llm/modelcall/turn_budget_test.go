package modelcall

import (
	"encoding/json"
	"testing"

	"github.com/lycaon/lycaon/internal/llm/modelinfo"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestNoteCompletionTurnBudget(t *testing.T) {
	for _, tc := range []struct {
		name                string
		cap, total, visible int
		strict              bool
	}{
		{"empty at limit", 16384, 16384, 0, true},
		{"mostly reasoning", 32768, 27000, 1000, true},
		{"normal reasoning", 24576, 9000, 1000, false},
		{"visible output", 16384, 16384, 16384, false},
		{"unknown cap", 0, 16384, 0, false},
		{"unknown usage", 16384, 0, 0, false},
	} {
		sessionID := t.Name() + "/" + tc.name
		t.Cleanup(func() { ClearSessionReasoningRecovery(sessionID) })
		NoteCompletionTurnBudget(sessionID, tc.cap, tc.total, tc.visible)
		if SessionReasoningRecovery(sessionID) != tc.strict {
			t.Errorf("%s: strict=%v", tc.name, SessionReasoningRecovery(sessionID))
		}
	}
}

func TestEstimateRequestInputAndCatalogRequestBudget(t *testing.T) {
	budgetTokens := 256
	req := CompletionRequest{
		Model:            "m",
		ThinkingOverride: &ThinkingOverride{BudgetTokens: &budgetTokens},
		Messages: []api.Message{
			{Role: api.MessageRoleUser, Content: "Describe", ArtifactIDs: []string{"img-1", "img-2"}},
			{Role: api.MessageRoleAssistant, ModelReasoning: &api.ModelReasoning{Text: "plan", Details: []json.RawMessage{json.RawMessage(`"step"`)}}, ToolCalls: []api.ToolCall{{Name: "read"}}},
			{Role: api.MessageRoleTool, ToolResult: &api.ToolResult{Visual: &api.VisualArtifact{Perceive: true}}},
		},
		Tools: []tools.ToolMeta{{Name: "read", Description: "Read file", ArgsSchema: map[string]any{"type": "object"}}},
	}
	cat := NewCatalog("fixture", []modelinfo.Entry{{ID: "m", ContextLength: 16384, MaxTokens: 4096}})
	budget := cat.RequestBudget(t.Context(), req)
	if budget.Window != 16384 || budget.Output != 4096 || budget.MinimumOutput != 257 || budget.Input < 3*1600 || budget.Headroom != 1024 {
		t.Fatalf("unexpected catalog request budget: %+v", budget)
	}

	base := CompletionRequest{
		Model:    "m",
		Messages: []api.Message{{Role: api.MessageRoleUser, Content: "Describe"}},
	}
	baseInput := EstimateRequestInput(base)
	for _, tc := range []struct {
		name   string
		mutate func(*CompletionRequest)
	}{
		{"artifacts", func(r *CompletionRequest) {
			r.Messages[0].ArtifactIDs = []string{"img-1", "img-2"}
		}},
		{"reasoning and details", func(r *CompletionRequest) {
			r.Messages = append(r.Messages, api.Message{
				Role:           api.MessageRoleAssistant,
				ModelReasoning: &api.ModelReasoning{Text: "detailed step-by-step plan", Details: []json.RawMessage{json.RawMessage(`{"type":"thinking","thinking":"deep analysis"}`)}},
			})
		}},
		{"tool calls", func(r *CompletionRequest) {
			r.Messages = append(r.Messages, api.Message{
				Role:      api.MessageRoleAssistant,
				ToolCalls: []api.ToolCall{{Name: "read", Args: map[string]any{"path": "lycaon/internal/llm/modelcall/request_budget.go"}}},
			})
		}},
		{"perceived visual", func(r *CompletionRequest) {
			r.Messages = append(r.Messages, api.Message{
				Role:       api.MessageRoleTool,
				ToolResult: &api.ToolResult{Visual: &api.VisualArtifact{Perceive: true}},
			})
		}},
		{"tools", func(r *CompletionRequest) {
			r.Tools = []tools.ToolMeta{{Name: "read", Description: "Read file contents from disk", ArgsSchema: map[string]any{"type": "object", "properties": map[string]any{"path": map[string]any{"type": "string"}}}}}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			varied := base
			varied.Messages = append([]api.Message(nil), base.Messages...)
			tc.mutate(&varied)
			if got := EstimateRequestInput(varied); got <= baseInput {
				t.Fatalf("%s did not increase EstimateRequestInput: got=%d base=%d", tc.name, got, baseInput)
			}
		})
	}
}

func TestContextInputTokensSeparatesRetryBilling(t *testing.T) {
	for _, tc := range []struct {
		name       string
		completion *Completion
		want       int
	}{
		{"absent", nil, 0},
		{"single attempt", &Completion{Usage: TokenUsage{PromptTokens: 7000}}, 7000},
		{"retried", &Completion{Usage: TokenUsage{PromptTokens: 14000}, AttemptUsage: &TokenUsage{PromptTokens: 7000}}, 7000},
		{"unreported final attempt", &Completion{Usage: TokenUsage{PromptTokens: 7000}, AttemptUsage: &TokenUsage{}}, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.completion.ContextInputTokens(); got != tc.want {
				t.Fatalf("context input = %d, want %d", got, tc.want)
			}
		})
	}
}
