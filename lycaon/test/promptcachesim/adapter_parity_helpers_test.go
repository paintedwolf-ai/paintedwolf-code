package promptcachesim_test

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"

	"github.com/lycaon/lycaon/config"
	"github.com/lycaon/lycaon/internal/llm"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/llm/modelinfo"
	"github.com/lycaon/lycaon/internal/llm/providerkind"
	"github.com/lycaon/lycaon/internal/llm/providerprofile"
	anthropicprovider "github.com/lycaon/lycaon/internal/llm/providers/anthropic"
	bedrockprovider "github.com/lycaon/lycaon/internal/llm/providers/bedrock"
	ollamaprovider "github.com/lycaon/lycaon/internal/llm/providers/ollama"
	"github.com/lycaon/lycaon/internal/llm/providers/openaicompat"
	vertexexpressprovider "github.com/lycaon/lycaon/internal/llm/providers/vertexexpress"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/pkg/literaljson"
	sim "github.com/lycaon/lycaon/test/promptcachesim"
)

type shippedProviderCatalog struct {
	Profiles  map[string]providerprofile.PromptCachePolicy `yaml:"prompt_cache_profiles"`
	Rules     []providerprofile.PromptCacheRule            `yaml:"model_prompt_cache"`
	Providers []struct {
		ID                 string `yaml:"id"`
		Kind               string `yaml:"kind"`
		PromptCacheProfile string `yaml:"prompt_cache_profile"`
	} `yaml:"providers"`
}

func loadShippedCatalog(t *testing.T) shippedProviderCatalog {
	t.Helper()
	data, err := config.Read(config.Providers)
	testutil.FailErr(t, "read providers catalog", err)
	var cat shippedProviderCatalog
	testutil.FailErr(t, "parse providers catalog", yaml.Unmarshal(data, &cat))
	testutil.FailErr(t, "validate shipped prompt cache catalog", providerprofile.ValidatePromptCache(cat.Profiles, cat.Rules))
	prev := providerprofile.ActiveCatalogRules()
	kinds, err := providerkind.Load()
	testutil.FailErr(t, "load provider kinds", err)
	cfg, err := llm.LoadProviderConfig()
	testutil.FailErr(t, "load provider config", err)
	providerprofile.PublishCatalogRules(kinds.ModelIDNamespaces(), cfg.ModelThinking, cfg.ModelCutoff, cfg.ModelPromptCache)
	t.Cleanup(func() { providerprofile.PublishCatalogSnapshot(prev) })
	return cat
}

type modelCase struct {
	label string
	model string
	caps  modelinfo.ModelCapabilities
}

func catalogModelCases(profileName string, rules []providerprofile.PromptCacheRule) []modelCase {
	cases := []modelCase{{label: "fallback", model: "unmatched-fallback-model"}}
	if profileName == "litellm" {
		cases = []modelCase{
			{label: "catalog-supported", model: "proxy/cached-model", caps: modelinfo.ModelCapabilities{PromptCaching: modelinfo.CapabilityEvidence{State: modelinfo.CapabilitySupported}}},
			{label: "catalog-unsupported", model: "proxy/plain-model", caps: modelinfo.ModelCapabilities{PromptCaching: modelinfo.CapabilityEvidence{State: modelinfo.CapabilityUnsupported}}},
		}
	}
	for i, rule := range rules {
		if !slices.Contains(rule.Profiles, profileName) {
			continue
		}
		for _, exact := range rule.Exact {
			cases = append(cases, modelCase{label: "exact:" + exact, model: exact})
		}
		for _, sub := range slices.Concat(rule.Models, rule.Prefixes) {
			cases = append(cases, modelCase{
				label: fmt.Sprintf("rule[%d]:%s", i, sub),
				model: representativeModelForMatch(sub),
			})
		}
	}
	return cases
}

func representativeModelForMatch(sub string) string {
	switch {
	case sub == "anthropic.claude-":
		return "anthropic.claude-sonnet-4-20250514-v1:0"
	case strings.HasSuffix(sub, "/"):
		return sub + "fixture-model-v1"
	case strings.HasSuffix(sub, "-"):
		return sub + "fixture-v1:0"
	default:
		return sub + "-fixture"
	}
}

func parityTools() []tools.ToolMeta {
	return []tools.ToolMeta{{
		Name:        "read",
		Description: "Read a workspace file by path.",
		ArgsSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"path": map[string]any{"type": "string", "description": "Relative file path"},
			},
			"required": []string{"path"},
		},
	}}
}

func standardParityRequest(model, sessionID string) modelcall.CompletionRequest {
	return modelcall.CompletionRequest{
		Model: model,
		Tools: parityTools(),
		Messages: []api.Message{
			{Role: api.MessageRoleSystem, Content: "Standing instructions.", PromptCacheBreakpoint: api.PromptCacheTierStanding},
			{Role: api.MessageRoleUser, Content: "Inspect main.go"},
			{Role: api.MessageRoleAssistant, ToolCalls: []api.ToolCall{{ID: "call-1", WireID: "tooluse_1", Name: "read", Args: map[string]any{"path": "main.go"}}}},
			{Role: api.MessageRoleTool, Content: "package main", ToolResult: &api.ToolResult{ToolCallID: "call-1", Tool: "read", Content: "package main"}, PromptCacheBreakpoint: api.PromptCacheTierHistory},
			{Role: api.MessageRoleUser, Content: "Summarize what you found."},
		},
		Debug: modelcall.RequestDebug{SessionID: sessionID},
	}
}

func openAICompatProfileForKind(t *testing.T, kind string) (providerprofile.Profile, bool) {
	t.Helper()
	switch kind {
	case "openai":
		return providerprofile.OpenAIVendor(), true
	case "openai-compatible":
		return providerprofile.LocalInference(providerprofile.OpenAI()), false
	case "azure":
		return providerprofile.Azure(), false
	case "vertex":
		return providerprofile.Vertex(), false
	case "fireworks":
		return providerprofile.Fireworks(), false
	case "deepinfra":
		return providerprofile.DeepInfra(), false
	case "together":
		return providerprofile.Together(), false
	case "gemini":
		return providerprofile.Gemini(), false
	case "openrouter":
		return providerprofile.Openrouter(), false
	case "lmstudio":
		return providerprofile.Lmstudio(), false
	case "omlx":
		return providerprofile.Omlx(), false
	case "litellm-proxy":
		return providerprofile.Litellm(), false
	case "cloudflare-workers-ai":
		return providerprofile.CloudflareWorkersAI(), false
	case "cerebras":
		return providerprofile.Cerebras(), false
	case "scaleway":
		return providerprofile.Scaleway(), false
	case "mistral":
		return providerprofile.Mistral(), false
	case "doubleword":
		return providerprofile.Doubleword(), false
	default:
		t.Fatalf("unmapped openai-compatible provider kind %q", kind)
		return providerprofile.Profile{}, false
	}
}

func captureOpenAICompatWire(t *testing.T, kind, id string, basePolicy providerprofile.PromptCachePolicy, mc modelCase, req modelcall.CompletionRequest) ([]byte, http.Header) {
	t.Helper()
	var gotBody []byte
	var gotHeaders http.Header
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var err error
		gotBody, err = io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		gotHeaders = r.Header.Clone()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}]}`))
	}))
	defer srv.Close()

	entry := modelinfo.Entry{ID: mc.model, Capabilities: mc.caps}
	var provider modelcall.Provider
	if kind == "cloudflare-workers-ai" {
		cf := openaicompat.NewCloudflare(id, srv.URL, []modelinfo.Entry{entry}, "k", nil, srv.Client())
		provider = cf.(*openaicompat.CloudflareProvider).WithPromptCache(basePolicy)
	} else {
		prof, isOpenAI := openAICompatProfileForKind(t, kind)
		p := openaicompat.New(id, srv.URL, "k", []modelinfo.Entry{entry}).WithProfile(prof).WithPromptCache(basePolicy)
		if isOpenAI {
			p = p.WithHTTPProfile(openaicompat.OpenAIHTTPProfile())
		} else if kind == "azure" {
			p = p.WithHTTPProfile(openaicompat.AzureHTTPProfile())
		}
		provider = p
	}
	_, err := provider.Complete(t.Context(), req)
	testutil.FailErr(t, "complete "+kind+"/"+mc.model, err)
	return gotBody, gotHeaders
}

func captureBedrockHTTPWire(t *testing.T, id string, basePolicy providerprofile.PromptCachePolicy, mc modelCase, req modelcall.CompletionRequest) []byte {
	t.Helper()
	var gotBody []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var err error
		gotBody, err = io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"output":{"message":{"role":"assistant","content":[{"text":"ok"}]}},"stopReason":"end_turn","usage":{"inputTokens":10,"outputTokens":2,"totalTokens":12}}`))
	}))
	defer srv.Close()

	entry := modelinfo.Entry{ID: mc.model, ContextLength: 128000, Capabilities: mc.caps}
	p := bedrockprovider.New(id, "us-east-1", "", []modelinfo.Entry{entry}).
		WithPromptCache(basePolicy).
		WithEndpoint(srv.URL)
	_, err := p.Complete(t.Context(), req)
	testutil.FailErr(t, "complete bedrock/"+mc.model, err)
	return gotBody
}

// parseCatalogAdapterRequest parses one adapter's wire under the host's tail
// contract: the final position is volatile, so a marker over it is a
// violation.
func parseCatalogAdapterRequest(t *testing.T, kind, id string, basePolicy providerprofile.PromptCachePolicy, mc modelCase, req modelcall.CompletionRequest) (*sim.ParsedRequest, sim.ResolvedProfile, http.Header) {
	t.Helper()
	counter := fixedCounter(1000)
	tail := sim.ParseOptions{HasVolatileTail: true}
	entry := modelinfo.Entry{ID: mc.model, ContextLength: 128000, Capabilities: mc.caps}
	switch kind {
	case "anthropic":
		p := anthropicprovider.New(id, "https://api.anthropic.com/v1", "k", []modelinfo.Entry{entry}).WithPromptCache(basePolicy)
		raw, err := literaljson.Marshal(p.Prepare(req, false))
		testutil.FailErr(t, "marshal anthropic", err)
		prof := sim.ResolveProfile(basePolicy, sim.GrammarAnthropicMessages, mc.model)
		parsed, err := sim.ParseAnthropicRequest(raw, prof, counter, tail)
		testutil.FailErr(t, "parse anthropic", err)
		return parsed, prof, nil
	case "bedrock":
		raw := captureBedrockHTTPWire(t, id, basePolicy, mc, req)
		prof := sim.ResolveProfile(basePolicy, sim.GrammarBedrockConverse, mc.model)
		parsed, err := sim.ParseBedrockConverseJSON(raw, prof, counter, tail)
		testutil.FailErr(t, "parse bedrock HTTP wire", err)
		return parsed, prof, nil
	case "vertex-express":
		p := vertexexpressprovider.New(id, "https://aiplatform.googleapis.com/v1", "k", []modelinfo.Entry{entry}).WithPromptCache(basePolicy)
		raw, err := literaljson.Marshal(p.Prepare(req))
		testutil.FailErr(t, "marshal vertex-express", err)
		prof := sim.ResolveProfile(basePolicy, sim.GrammarVertexGenerateContent, mc.model)
		parsed, err := sim.ParseVertexExpressRequest(raw, prof, counter, tail)
		testutil.FailErr(t, "parse vertex-express", err)
		return parsed, prof, nil
	case "ollama":
		p := ollamaprovider.New(id, "http://127.0.0.1:11434/v1", "", []modelinfo.Entry{entry}).WithPromptCache(basePolicy)
		raw, err := p.RenderRequest(t.Context(), req)
		testutil.FailErr(t, "render ollama", err)
		prof := sim.ResolveProfile(basePolicy, sim.GrammarOllamaChat, mc.model)
		parsed, err := sim.ParseOllamaRequest(raw, prof, counter, tail)
		testutil.FailErr(t, "parse ollama", err)
		return parsed, prof, nil
	default:
		raw, hdr := captureOpenAICompatWire(t, kind, id, basePolicy, mc, req)
		prof := sim.ResolveProfile(basePolicy, sim.GrammarOpenAIChat, mc.model)
		parsed, err := sim.ParseOpenAIRequest(raw, hdr, prof, counter, tail)
		testutil.FailErr(t, "parse openai-compat "+kind, err)
		return parsed, prof, hdr
	}
}
