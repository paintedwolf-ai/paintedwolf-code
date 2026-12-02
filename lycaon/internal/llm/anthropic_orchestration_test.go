package llm

import (
	"encoding/json"
	"testing"

	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/llm/providerretry"
	"github.com/lycaon/lycaon/internal/llm/providers/anthropic"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
)

func TestAnthropicAdaptiveOrchestrationEffort(t *testing.T) {
	cfg, err := LoadProviderConfig()
	testutil.FailErr(t, "load provider catalog", err)
	withThinkingRules(t, cfg.ModelThinking)
	templates, err := assembleProviderTemplates(cfg.Providers)
	testutil.FailErr(t, "assemble provider templates", err)
	ship := preferredProviderTemplates(templates)
	for _, tc := range []struct {
		name  string
		local string
		req   modelcall.CompletionRequest
		want  string
	}{
		{name: "stock first attempt", want: "low"},
		{name: "instance policy", local: "high", want: "high"},
		{name: "explicit thinking", req: modelcall.CompletionRequest{Think: modelcall.ThinkMedium}, want: "medium"},
		{name: "fixed override", req: modelcall.CompletionRequest{ThinkingOverride: &modelcall.ThinkingOverride{Effort: "high"}}, want: "high"},
		{name: "tools forbidden", req: modelcall.CompletionRequest{ToolUse: modelcall.ToolUseForbidden}, want: "medium"},
		{name: "recovery", req: modelcall.CompletionRequest{ReasoningRecovery: true}, want: "low"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			entry, err := resolveLocalEntry(ProviderEntry{ID: "instance", Kind: "anthropic", AdaptiveOrchestrationEffort: tc.local}, ship)
			testutil.FailErr(t, "resolve instance", err)
			if entry.LocalAdaptiveOrchestrationEffort != tc.local {
				t.Fatalf("stored effort = %q, want %q", entry.LocalAdaptiveOrchestrationEffort, tc.local)
			}
			driver, err := newProviderForEntry(t.Context(), entry, "fixture", providerretry.ProviderHTTPRetry{}, nil, nil, nil)
			testutil.FailErr(t, "build driver", err)
			req := tc.req
			req.Model = "claude-opus-5-5"
			req.Tools = []tools.ToolMeta{{Name: "read"}}
			req.AttemptBudget = &modelcall.CompletionBudget{}
			body, err := json.Marshal(driver.(*anthropic.Provider).Prepare(req, true))
			testutil.FailErr(t, "serialize request", err)
			var wire struct {
				Thinking  struct{ Type string }   `json:"thinking"`
				Output    struct{ Effort string } `json:"output_config"`
				MaxTokens int                     `json:"max_tokens"`
			}
			testutil.FailErr(t, "read wire controls", json.Unmarshal(body, &wire))
			if wire.Thinking.Type != "adaptive" || wire.Output.Effort != tc.want {
				t.Fatalf("wire thinking = %q, effort = %q, want adaptive/%s", wire.Thinking.Type, wire.Output.Effort, tc.want)
			}
			if tc.name == "stock first attempt" && (wire.MaxTokens != modelcall.OrchestrationMaxTokens+8192 || req.AttemptBudget.CanReduceReasoning) {
				t.Fatalf("stock request max_tokens = %d, can reduce reasoning = %v", wire.MaxTokens, req.AttemptBudget.CanReduceReasoning)
			}
		})
	}
}

func TestInvalidAdaptiveOrchestrationEffort(t *testing.T) {
	for _, entry := range []ProviderEntry{{Kind: "anthropic", AdaptiveOrchestrationEffort: "typo"}, {Kind: "openai", AdaptiveOrchestrationEffort: "low"}} {
		if err := entry.validateThinkingControls(); err == nil {
			t.Fatalf("accepted effort %q for %s", entry.AdaptiveOrchestrationEffort, entry.Kind)
		}
	}
}
