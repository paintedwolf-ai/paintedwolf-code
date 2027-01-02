package ollama

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/llm/modelinfo"
	"github.com/lycaon/lycaon/internal/llm/providerprofile"
	"github.com/lycaon/lycaon/internal/llm/providerprofile/providerprofiletest"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestOllamaRequestBudgetAdmissionUsesBoundCatalogRules(t *testing.T) {
	thinkingDefs := []modelinfo.ThinkingRule{{
		Models:   []string{"qwen-test"},
		Style:    string(modelinfo.ThinkStyleBooleanThink),
		AlwaysOn: true,
	}}
	plainDefs := []modelinfo.ThinkingRule{{
		Models: []string{"qwen-test"},
		Style:  string(modelinfo.ThinkStyleNone),
	}}

	thinkingRules := providerprofile.NewCatalogRules(nil, thinkingDefs, nil, nil)
	plainRules := providerprofile.NewCatalogRules(nil, plainDefs, nil, nil)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.NotFound(w, r)
	}))
	defer srv.Close()

	p := New("ollama-test", srv.URL, "", []modelinfo.Entry{{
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
	providerprofiletest.Publish(t, nil, thinkingDefs, nil, nil)
	reqBoundThinking := baseReq
	reqBoundThinking.CatalogRules = thinkingRules
	wantThinkingBudget := p.RequestBudget(t.Context(), reqBoundThinking)

	// Switch active rules to plain (no thinking) and verify bound request still
	// admits identically to its bound rules.
	providerprofiletest.Publish(t, nil, plainDefs, nil, nil)
	gotBoundThinking := p.RequestBudget(t.Context(), reqBoundThinking)
	if gotBoundThinking.Output != wantThinkingBudget.Output {
		t.Fatalf("bound thinking request output reserve = %d, want %d (active plain rules leaked into budget)", gotBoundThinking.Output, wantThinkingBudget.Output)
	}

	reqBoundPlain := baseReq
	reqBoundPlain.CatalogRules = plainRules
	providerprofiletest.Publish(t, nil, thinkingDefs, nil, nil)
	gotBoundPlain := p.RequestBudget(t.Context(), reqBoundPlain)
	if gotBoundPlain.Output == wantThinkingBudget.Output {
		t.Fatalf("bound plain request output reserve = %d matched thinking reserve %d (active thinking rules leaked into budget)", gotBoundPlain.Output, wantThinkingBudget.Output)
	}
}
