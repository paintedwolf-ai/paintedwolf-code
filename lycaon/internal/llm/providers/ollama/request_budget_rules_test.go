package ollama

import (
	"testing"

	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/llm/modelinfo"
	"github.com/lycaon/lycaon/internal/llm/providerprofile"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestOllamaRequestBudgetAdmissionUsesBoundCatalogRules(t *testing.T) {
	thinkingRules := providerprofile.NewCatalogRules(
		nil,
		[]modelinfo.ThinkingRule{{
			Models:   []string{"qwen-test"},
			Style:    string(modelinfo.ThinkStyleBooleanThink),
			AlwaysOn: true,
		}},
		nil,
		nil,
	)
	plainRules := providerprofile.NewCatalogRules(
		nil,
		[]modelinfo.ThinkingRule{{
			Models: []string{"qwen-test"},
			Style:  string(modelinfo.ThinkStyleNone),
		}},
		nil,
		nil,
	)

	prev := providerprofile.ActiveCatalogRules()
	t.Cleanup(func() { providerprofile.PublishCatalogSnapshot(prev) })

	p := New("ollama-test", "http://127.0.0.1:11434", "", []modelinfo.Entry{{
		ID:        "qwen-test",
		MaxTokens: 65536,
	}})

	baseReq := modelcall.CompletionRequest{
		Model:    "qwen-test",
		Think:    modelcall.ThinkHigh,
		Messages: []api.Message{{Role: api.MessageRoleUser, Content: "summarize"}},
		Tools:    []tools.ToolMeta{{Name: "lookup", Description: "Look up data"}},
	}

	// Compute budget under thinking rules as baseline.
	providerprofile.PublishCatalogSnapshot(thinkingRules)
	reqBoundThinking := baseReq
	reqBoundThinking.CatalogRules = thinkingRules
	wantThinkingBudget := p.RequestBudget(t.Context(), reqBoundThinking)

	// Switch active rules to plain (no thinking) and verify bound request still
	// admits identically to its bound rules.
	providerprofile.PublishCatalogSnapshot(plainRules)
	gotBoundThinking := p.RequestBudget(t.Context(), reqBoundThinking)
	if gotBoundThinking.Output != wantThinkingBudget.Output {
		t.Fatalf("bound thinking request output reserve = %d, want %d (active plain rules leaked into budget)", gotBoundThinking.Output, wantThinkingBudget.Output)
	}

	reqBoundPlain := baseReq
	reqBoundPlain.CatalogRules = plainRules
	providerprofile.PublishCatalogSnapshot(thinkingRules)
	gotBoundPlain := p.RequestBudget(t.Context(), reqBoundPlain)
	if gotBoundPlain.Output == wantThinkingBudget.Output {
		t.Fatalf("bound plain request output reserve = %d matched thinking reserve %d (active thinking rules leaked into budget)", gotBoundPlain.Output, wantThinkingBudget.Output)
	}
}
