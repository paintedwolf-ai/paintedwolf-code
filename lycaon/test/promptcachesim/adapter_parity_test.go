package promptcachesim_test

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/lycaon/lycaon/config"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/llm/modelinfo"
	"github.com/lycaon/lycaon/internal/llm/providerprofile"
	anthropicprovider "github.com/lycaon/lycaon/internal/llm/providers/anthropic"
	bedrockprovider "github.com/lycaon/lycaon/internal/llm/providers/bedrock"
	ollamaprovider "github.com/lycaon/lycaon/internal/llm/providers/ollama"
	"github.com/lycaon/lycaon/internal/llm/providers/openaicompat"
	vertexexpressprovider "github.com/lycaon/lycaon/internal/llm/providers/vertexexpress"
	"github.com/lycaon/lycaon/internal/llm/providerwire"
	"github.com/lycaon/lycaon/internal/testutil"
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
	providerprofile.SetPromptCacheRules(cat.Rules)
	t.Cleanup(func() { providerprofile.SetPromptCacheRules(nil) })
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
		for _, sub := range rule.Match {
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

func standardParityRequest(model, sessionID string) modelcall.CompletionRequest {
	return modelcall.CompletionRequest{
		Model: model,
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

func parseCatalogAdapterRequest(t *testing.T, kind, id string, basePolicy providerprofile.PromptCachePolicy, mc modelCase, req modelcall.CompletionRequest) (*sim.ParsedRequest, sim.ResolvedProfile, http.Header) {
	t.Helper()
	counter := fixedCounter(1000)
	entry := modelinfo.Entry{ID: mc.model, ContextLength: 128000, Capabilities: mc.caps}
	switch kind {
	case "anthropic":
		p := anthropicprovider.New(id, "https://api.anthropic.com/v1", "k", []modelinfo.Entry{entry}).WithPromptCache(basePolicy)
		raw, err := literaljson.Marshal(p.Prepare(req, false))
		testutil.FailErr(t, "marshal anthropic", err)
		prof := sim.ResolveProfile(basePolicy, sim.GrammarAnthropicMessages, mc.model)
		parsed, err := sim.ParseAnthropicRequest(raw, prof, counter, sim.ParseOptions{})
		testutil.FailErr(t, "parse anthropic", err)
		return parsed, prof, nil
	case "bedrock":
		p := bedrockprovider.New(id, "us-east-1", "k", []modelinfo.Entry{entry}).WithPromptCache(basePolicy)
		prof := sim.ResolveProfile(basePolicy, sim.GrammarBedrockConverse, mc.model)
		parsed, err := sim.ParseBedrockConverseInput(p.Prepare(req), prof, counter, sim.ParseOptions{})
		testutil.FailErr(t, "parse bedrock", err)
		return parsed, prof, nil
	case "vertex-express":
		p := vertexexpressprovider.New(id, "https://aiplatform.googleapis.com/v1", "k", []modelinfo.Entry{entry}).WithPromptCache(basePolicy)
		raw, err := literaljson.Marshal(p.Prepare(req))
		testutil.FailErr(t, "marshal vertex-express", err)
		prof := sim.ResolveProfile(basePolicy, sim.GrammarVertexGenerateContent, mc.model)
		parsed, err := sim.ParseVertexExpressRequest(raw, prof, counter, sim.ParseOptions{})
		testutil.FailErr(t, "parse vertex-express", err)
		return parsed, prof, nil
	case "ollama":
		p := ollamaprovider.New(id, "http://127.0.0.1:11434/v1", "", []modelinfo.Entry{entry}).WithPromptCache(basePolicy)
		raw, err := p.RenderRequest(t.Context(), req)
		testutil.FailErr(t, "render ollama", err)
		prof := sim.ResolveProfile(basePolicy, sim.GrammarOllamaChat, mc.model)
		parsed, err := sim.ParseOllamaRequest(raw, prof, counter, sim.ParseOptions{})
		testutil.FailErr(t, "parse ollama", err)
		return parsed, prof, nil
	default:
		raw, hdr := captureOpenAICompatWire(t, kind, id, basePolicy, mc, req)
		prof := sim.ResolveProfile(basePolicy, sim.GrammarOpenAIChat, mc.model)
		parsed, err := sim.ParseOpenAIRequest(raw, hdr, prof, counter, sim.ParseOptions{})
		testutil.FailErr(t, "parse openai-compat "+kind, err)
		return parsed, prof, hdr
	}
}

func TestCatalogAdapterWireGrammarParity(t *testing.T) {
	cat := loadShippedCatalog(t)
	if len(cat.Providers) == 0 {
		t.Fatal("shipped provider catalog is empty")
	}
	const sessionID = "sess-pc09-parity"
	for _, entry := range cat.Providers {
		basePolicy, ok := cat.Profiles[entry.PromptCacheProfile]
		if !ok {
			t.Fatalf("provider %q references unknown prompt_cache_profile %q", entry.ID, entry.PromptCacheProfile)
		}
		basePolicy.Profile = entry.PromptCacheProfile
		for _, mc := range catalogModelCases(entry.PromptCacheProfile, cat.Rules) {
			t.Run(entry.ID+"/"+mc.label, func(t *testing.T) {
				req := standardParityRequest(mc.model, sessionID)
				parsed, prof, hdr := parseCatalogAdapterRequest(t, entry.Kind, entry.ID, basePolicy, mc, req)
				if len(parsed.Violations) != 0 {
					t.Fatalf("wire violations for %s/%s: %+v", entry.ID, mc.model, parsed.Violations)
				}
				assertResolvedWireContracts(t, entry.Kind, mc, sessionID, prof, parsed, hdr)
			})
		}
	}
}

func assertResolvedWireContracts(t *testing.T, kind string, mc modelCase, sessionID string, prof sim.ResolvedProfile, parsed *sim.ParsedRequest, hdr http.Header) {
	t.Helper()
	eff := prof.Policy

	// Token bounds: Nova documents a 20,000-token maximum; undocumented families never infer one.
	if strings.Contains(strings.ToLower(mc.model), "amazon.nova-") && kind == "bedrock" {
		if !prof.Bounds.Known || prof.Bounds.MinEligible != 1000 || prof.Bounds.MaxEligible != 20000 {
			t.Fatalf("nova token bounds = %+v, want MinEligible=1000 MaxEligible=20000", prof.Bounds)
		}
	} else if prof.Bounds.MaxEligible != 0 {
		t.Fatalf("inferred upper token cap %d for undocumented family %s/%s", prof.Bounds.MaxEligible, kind, mc.model)
	}

	// Session key, affinity header, retention, and keep_alive.
	wantKey := ""
	if eff.Mode == providerprofile.PromptCacheAutomaticPrefix && eff.SessionKey {
		wantKey = sessionID
	}
	if parsed.PromptCacheKey != wantKey {
		t.Fatalf("prompt_cache_key = %q, want %q", parsed.PromptCacheKey, wantKey)
	}
	if eff.AffinityHeader != "" {
		if parsed.AffinityValue != sessionID {
			t.Fatalf("affinity header %q = %q, want %q", eff.AffinityHeader, parsed.AffinityValue, sessionID)
		}
	} else if hdr != nil && (hdr.Get("x-session-affinity") != "" || hdr.Get("x-session-id") != "") {
		t.Fatalf("unexpected affinity header on %s/%s: %+v", kind, mc.model, hdr)
	}
	if parsed.PromptCacheRetention != eff.Retention {
		t.Fatalf("prompt_cache_retention = %q, want %q", parsed.PromptCacheRetention, eff.Retention)
	}
	if parsed.KeepAlive != eff.KeepAlive {
		t.Fatalf("keep_alive = %q, want %q", parsed.KeepAlive, eff.KeepAlive)
	}

	// Marker presence, kind, and TTL rules.
	expectExplicit := eff.Mode == providerprofile.PromptCacheExplicitBreakpoints
	expectAutoMarker := eff.Mode == providerprofile.PromptCacheAutomaticPrefix &&
		(eff.Marker == providerprofile.PromptCacheMarkerBreakpoint ||
			eff.Marker == providerprofile.PromptCacheMarkerCacheControl ||
			(eff.Marker == providerprofile.PromptCacheMarkerCatalog && modelinfo.Supported(mc.caps.PromptCaching)))

	switch {
	case expectExplicit:
		if len(parsed.Markers) != 2 {
			t.Fatalf("explicit markers = %+v, want 2 (standing + history)", parsed.Markers)
		}
		if prof.TTL.BareCheckpointOnly {
			for _, m := range parsed.Markers {
				if m.ExplicitTTL || m.TTL != 5*time.Minute {
					t.Fatalf("fixed-lifetime marker = %+v, want omitted TTL with 5m fixed lifetime", m)
				}
			}
		} else {
			if parsed.Markers[0].TTL != eff.Lifetime.Standing.Duration() || parsed.Markers[1].TTL != eff.Lifetime.History.Duration() {
				t.Fatalf("marker TTLs = [%s, %s], want [%s, %s]",
					parsed.Markers[0].TTL, parsed.Markers[1].TTL, eff.Lifetime.Standing.Duration(), eff.Lifetime.History.Duration())
			}
		}
	case expectAutoMarker:
		if len(parsed.Markers) != 2 {
			t.Fatalf("automatic-route explicit markers = %+v, want 2", parsed.Markers)
		}
		wantKind := "cache_control"
		if eff.Marker == providerprofile.PromptCacheMarkerBreakpoint {
			wantKind = "prompt_cache_breakpoint"
		}
		for _, m := range parsed.Markers {
			if m.Kind != wantKind {
				t.Fatalf("marker kind = %q, want %q", m.Kind, wantKind)
			}
		}
	default:
		if len(parsed.Markers) != 0 || parsed.TopLevelMarker != nil {
			t.Fatalf("marker-free route emitted markers=%+v top=%+v", parsed.Markers, parsed.TopLevelMarker)
		}
	}
}

func TestAdapterSlotLimitsAndNovaBounds(t *testing.T) {
	cat := loadShippedCatalog(t)

	// Five marked boundaries + trailing unmarked user message.
	manyBreakpoints := modelcall.CompletionRequest{
		Messages: []api.Message{
			{Role: api.MessageRoleSystem, Content: "Standing", PromptCacheBreakpoint: api.PromptCacheTierStanding},
			{Role: api.MessageRoleUser, Content: "u1", PromptCacheBreakpoint: api.PromptCacheTierHistory},
			{Role: api.MessageRoleAssistant, Content: "a1", PromptCacheBreakpoint: api.PromptCacheTierHistory},
			{Role: api.MessageRoleUser, Content: "u2", PromptCacheBreakpoint: api.PromptCacheTierHistory},
			{Role: api.MessageRoleAssistant, Content: "a2", PromptCacheBreakpoint: api.PromptCacheTierHistory},
			{Role: api.MessageRoleUser, Content: "u3"},
		},
		Debug: modelcall.RequestDebug{SessionID: "sess-slots"},
	}

	t.Run("anthropic caps explicit breakpoints at 3", func(t *testing.T) {
		pol := cat.Profiles["anthropic"]
		pol.Profile = "anthropic"
		req := manyBreakpoints
		req.Model = "claude-sonnet-4-5"
		parsed, _, _ := parseCatalogAdapterRequest(t, "anthropic", "anthropic", pol, modelCase{model: req.Model}, req)
		if len(parsed.Violations) != 0 || len(parsed.Markers) != providerwire.AnthropicExplicitBreakpointLimit {
			t.Fatalf("markers=%d violations=%+v, want %d markers and 0 violations", len(parsed.Markers), parsed.Violations, providerwire.AnthropicExplicitBreakpointLimit)
		}
	})

	t.Run("bedrock caps Claude and Nova checkpoints at 4", func(t *testing.T) {
		pol := cat.Profiles["bedrock"]
		pol.Profile = "bedrock"
		for _, model := range []string{"anthropic.claude-sonnet-4-20250514-v1:0", "amazon.nova-2-lite-v1:0"} {
			req := manyBreakpoints
			req.Model = model
			parsed, _, _ := parseCatalogAdapterRequest(t, "bedrock", "bedrock", pol, modelCase{model: model}, req)
			if len(parsed.Violations) != 0 || len(parsed.Markers) != providerwire.BedrockCacheCheckpointLimit {
				t.Fatalf("%s markers=%d violations=%+v, want %d markers and 0 violations", model, len(parsed.Markers), parsed.Violations, providerwire.BedrockCacheCheckpointLimit)
			}
		}
	})

	t.Run("openai gpt-5.6 and openrouter cap explicit markers at 3", func(t *testing.T) {
		for _, tc := range []struct {
			kind, profile, model string
		}{
			{"openai", "openai", "gpt-5.6"},
			{"openrouter", "openrouter", "anthropic/claude-sonnet-4-5"},
		} {
			pol := cat.Profiles[tc.profile]
			pol.Profile = tc.profile
			req := manyBreakpoints
			req.Model = tc.model
			parsed, _, _ := parseCatalogAdapterRequest(t, tc.kind, tc.kind, pol, modelCase{model: tc.model}, req)
			if len(parsed.Violations) != 0 || len(parsed.Markers) != providerwire.OpenAIExplicitBreakpointLimit {
				t.Fatalf("%s/%s markers=%d violations=%+v, want %d markers and 0 violations", tc.kind, tc.model, len(parsed.Markers), parsed.Violations, providerwire.OpenAIExplicitBreakpointLimit)
			}
		}
	})

	t.Run("Nova enforces documented 20000-token maximum while Claude does not infer one", func(t *testing.T) {
		pol := cat.Profiles["bedrock"]
		pol.Profile = "bedrock"
		bigCounter := fixedCounter(25000)
		clock := sim.NewFakeClock(time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC))
		s := sim.NewSimulator(clock)

		novaProf := sim.ResolveProfile(pol, sim.GrammarBedrockConverse, "amazon.nova-2-lite-v1:0")
		novaProv := bedrockprovider.New("bedrock", "us-east-1", "k", []modelinfo.Entry{{ID: "amazon.nova-2-lite-v1:0"}}).WithPromptCache(pol)
		novaReq := standardParityRequest("amazon.nova-2-lite-v1:0", "sess-nova-cap")
		novaParsed, err := sim.ParseBedrockConverseInput(novaProv.Prepare(novaReq), novaProf, bigCounter, sim.ParseOptions{})
		testutil.FailErr(t, "parse oversized nova", err)
		res, err := s.Simulate(sim.SimRequest{Profile: novaProf, Namespace: sim.Namespace{RouteID: "bedrock", Model: "amazon.nova-2-lite-v1:0"}, Parsed: novaParsed})
		testutil.FailErr(t, "simulate oversized nova", err)
		if res.Bins.TotalWrites() != 0 {
			t.Fatalf("nova wrote %d tokens above 20000 cap, want 0", res.Bins.TotalWrites())
		}

		claudeProf := sim.ResolveProfile(pol, sim.GrammarBedrockConverse, "anthropic.claude-sonnet-4-20250514-v1:0")
		claudeProv := bedrockprovider.New("bedrock", "us-east-1", "k", []modelinfo.Entry{{ID: "anthropic.claude-sonnet-4-20250514-v1:0"}}).WithPromptCache(pol)
		claudeReq := standardParityRequest("anthropic.claude-sonnet-4-20250514-v1:0", "sess-claude-cap")
		claudeParsed, err := sim.ParseBedrockConverseInput(claudeProv.Prepare(claudeReq), claudeProf, bigCounter, sim.ParseOptions{})
		testutil.FailErr(t, "parse large claude", err)
		resC, err := s.Simulate(sim.SimRequest{Profile: claudeProf, Namespace: sim.Namespace{RouteID: "bedrock", Model: "anthropic.claude-sonnet-4-20250514-v1:0"}, Parsed: claudeParsed})
		testutil.FailErr(t, "simulate large claude", err)
		if resC.Bins.TotalWrites() == 0 {
			t.Fatalf("claude inferred an upper token cap; writes=0, want >0 (intervals=%+v)", resC.Intervals)
		}
	})
}
