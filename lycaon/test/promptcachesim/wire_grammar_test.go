package promptcachesim_test

import (
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/bedrockruntime"
	brtypes "github.com/aws/aws-sdk-go-v2/service/bedrockruntime/types"
	"gopkg.in/yaml.v3"

	"github.com/lycaon/lycaon/config"
	"github.com/lycaon/lycaon/internal/llm/providerprofile"
	"github.com/lycaon/lycaon/internal/testutil"
	sim "github.com/lycaon/lycaon/test/promptcachesim"
)

func hasViolation(parsed *sim.ParsedRequest, code string) bool {
	for _, v := range parsed.Violations {
		if v.Code == code {
			return true
		}
	}
	return false
}

func fixedCounter(perBlock int) sim.UnitCounter {
	return sim.NewFixtureCounter("fixture:fixed", func(s string) int {
		if s == "" {
			return 0
		}
		return perBlock
	})
}

func anthropicProfile() sim.ResolvedProfile {
	policy := providerprofile.PromptCachePolicy{
		Profile: "anthropic",
		Mode:    providerprofile.PromptCacheExplicitBreakpoints,
		Lifetime: providerprofile.PromptCacheLifetime{
			Standing: providerprofile.CacheDuration(time.Hour),
			History:  providerprofile.CacheDuration(5 * time.Minute),
		},
	}
	return sim.ResolveProfile(policy, sim.GrammarAnthropicMessages, "claude-sonnet-4-5")
}

func TestAnthropicWireGrammarValidations(t *testing.T) {
	prof := anthropicProfile()
	counter := fixedCounter(1000)

	t.Run("thinking block marker rejected", func(t *testing.T) {
		body := `{
			"model": "claude-sonnet-4-5",
			"messages": [{
				"role": "assistant",
				"content": [
					{"type": "thinking", "thinking": "step 1", "signature": "sig", "cache_control": {"type": "ephemeral", "ttl": "5m"}}
				]
			}]
		}`
		parsed, err := sim.ParseAnthropicRequest([]byte(body), prof, counter, sim.ParseOptions{})
		testutil.FailErr(t, "parse thinking marker", err)
		if !hasViolation(parsed, "illegal_marker_position") || !parsed.HasBlockingViolation() {
			t.Fatalf("violations = %+v, want blocking illegal_marker_position", parsed.Violations)
		}
	})

	t.Run("fifth marker rejected", func(t *testing.T) {
		body := `{
			"model": "claude-sonnet-4-5",
			"system": [{"type": "text", "text": "sys", "cache_control": {"type": "ephemeral", "ttl": "1h"}}],
			"messages": [
				{"role": "user", "content": [{"type": "text", "text": "m1", "cache_control": {"type": "ephemeral", "ttl": "5m"}}]},
				{"role": "assistant", "content": [{"type": "text", "text": "m2", "cache_control": {"type": "ephemeral", "ttl": "5m"}}]},
				{"role": "user", "content": [{"type": "text", "text": "m3", "cache_control": {"type": "ephemeral", "ttl": "5m"}}]},
				{"role": "assistant", "content": [{"type": "text", "text": "m4", "cache_control": {"type": "ephemeral", "ttl": "5m"}}]}
			]
		}`
		parsed, err := sim.ParseAnthropicRequest([]byte(body), prof, counter, sim.ParseOptions{})
		testutil.FailErr(t, "parse 5th marker", err)
		if !hasViolation(parsed, "slot_limit_exceeded") {
			t.Fatalf("violations = %+v, want slot_limit_exceeded", parsed.Violations)
		}
	})

	t.Run("non-monotonic TTL rejected while equal TTLs pass", func(t *testing.T) {
		bad := `{
			"model": "claude-sonnet-4-5",
			"system": [{"type": "text", "text": "sys", "cache_control": {"type": "ephemeral", "ttl": "5m"}}],
			"messages": [{"role": "user", "content": [{"type": "text", "text": "u1", "cache_control": {"type": "ephemeral", "ttl": "1h"}}]}]
		}`
		parsedBad, err := sim.ParseAnthropicRequest([]byte(bad), prof, counter, sim.ParseOptions{})
		testutil.FailErr(t, "parse non-monotonic", err)
		if !hasViolation(parsedBad, "non_monotonic_ttl") {
			t.Fatalf("violations = %+v, want non_monotonic_ttl", parsedBad.Violations)
		}

		good := `{
			"model": "claude-sonnet-4-5",
			"system": [{"type": "text", "text": "sys", "cache_control": {"type": "ephemeral", "ttl": "5m"}}],
			"messages": [{"role": "user", "content": [{"type": "text", "text": "u1", "cache_control": {"type": "ephemeral", "ttl": "5m"}}]}]
		}`
		parsedGood, err := sim.ParseAnthropicRequest([]byte(good), prof, counter, sim.ParseOptions{})
		testutil.FailErr(t, "parse equal TTLs", err)
		if len(parsedGood.Violations) != 0 {
			t.Fatalf("unexpected violations for equal TTLs: %+v", parsedGood.Violations)
		}
	})

	t.Run("top-level cache_control covering volatile tail flagged and duplicate detected", func(t *testing.T) {
		body := `{
			"model": "claude-sonnet-4-5",
			"cache_control": {"type": "ephemeral", "ttl": "5m"},
			"messages": [{"role": "user", "content": [{"type": "text", "text": "tail", "cache_control": {"type": "ephemeral", "ttl": "5m"}}]}]
		}`
		parsed, err := sim.ParseAnthropicRequest([]byte(body), prof, counter, sim.ParseOptions{HasVolatileTail: true})
		testutil.FailErr(t, "parse top-level volatile tail", err)
		if !hasViolation(parsed, "duplicate_marker") {
			t.Fatalf("violations = %+v, want duplicate_marker", parsed.Violations)
		}
		if !hasViolation(parsed, "top_level_marker_covers_volatile_tail") {
			t.Fatalf("violations = %+v, want top_level_marker_covers_volatile_tail", parsed.Violations)
		}
	})
}

func TestBedrockWireGrammarClaudeAndNova(t *testing.T) {
	counter := fixedCounter(2000)

	t.Run("Nova requires bare cachePoint and rejects toolConfig checkpoint", func(t *testing.T) {
		novaPolicy := providerprofile.PromptCachePolicy{
			Profile:   "bedrock",
			Mode:      providerprofile.PromptCacheExplicitBreakpoints,
			ColdAfter: providerprofile.CacheDuration(5 * time.Minute),
		}
		prof := sim.ResolveProfile(novaPolicy, sim.GrammarBedrockConverse, "amazon.nova-lite-v1:0")
		if prof.Lookup != sim.LookupExplicitExact || !prof.TTL.BareCheckpointOnly {
			t.Fatalf("nova profile = %+v, want ExplicitExact + BareCheckpointOnly", prof)
		}

		// Explicit TTL on Nova must be rejected.
		badTTL := &bedrockruntime.ConverseInput{
			ModelId: aws.String("amazon.nova-lite-v1:0"),
			System: []brtypes.SystemContentBlock{
				&brtypes.SystemContentBlockMemberText{Value: "standing"},
				&brtypes.SystemContentBlockMemberCachePoint{Value: brtypes.CachePointBlock{
					Type: brtypes.CachePointTypeDefault,
					Ttl:  brtypes.CacheTTLFiveMinutes,
				}},
			},
		}
		parsedBad, err := sim.ParseBedrockConverseInput(badTTL, prof, counter, sim.ParseOptions{})
		testutil.FailErr(t, "parse nova bad ttl", err)
		if !hasViolation(parsedBad, "explicit_ttl_rejected") {
			t.Fatalf("violations = %+v, want explicit_ttl_rejected", parsedBad.Violations)
		}

		// ToolConfig cachePoint on Nova must be rejected.
		badTool := &bedrockruntime.ConverseInput{
			ModelId: aws.String("amazon.nova-lite-v1:0"),
			ToolConfig: &brtypes.ToolConfiguration{
				Tools: []brtypes.Tool{
					&brtypes.ToolMemberToolSpec{Value: brtypes.ToolSpecification{Name: aws.String("read")}},
					&brtypes.ToolMemberCachePoint{Value: brtypes.CachePointBlock{Type: brtypes.CachePointTypeDefault}},
				},
			},
		}
		parsedTool, err := sim.ParseBedrockConverseInput(badTool, prof, counter, sim.ParseOptions{})
		testutil.FailErr(t, "parse nova tool checkpoint", err)
		if !hasViolation(parsedTool, "illegal_marker_location") {
			t.Fatalf("violations = %+v, want illegal_marker_location", parsedTool.Violations)
		}

		// Bare cachePoint on system + message succeeds with fixed 5m TTL.
		good := &bedrockruntime.ConverseInput{
			ModelId: aws.String("amazon.nova-lite-v1:0"),
			System: []brtypes.SystemContentBlock{
				&brtypes.SystemContentBlockMemberText{Value: "standing"},
				&brtypes.SystemContentBlockMemberCachePoint{Value: brtypes.CachePointBlock{Type: brtypes.CachePointTypeDefault}},
			},
		}
		parsedGood, err := sim.ParseBedrockConverseInput(good, prof, counter, sim.ParseOptions{})
		testutil.FailErr(t, "parse nova bare checkpoint", err)
		if len(parsedGood.Violations) != 0 || len(parsedGood.Markers) != 1 || parsedGood.Markers[0].TTL != 5*time.Minute {
			t.Fatalf("parsedGood markers=%+v violations=%+v, want 1 marker with 5m fixed TTL", parsedGood.Markers, parsedGood.Violations)
		}
	})

	t.Run("Bedrock Claude 3.7 rejects 1h TTL while Claude 4 accepts 1h then 5m", func(t *testing.T) {
		pol5m := providerprofile.PromptCachePolicy{
			Profile: "bedrock",
			Mode:    providerprofile.PromptCacheExplicitBreakpoints,
			Lifetime: providerprofile.PromptCacheLifetime{
				Standing: providerprofile.CacheDuration(5 * time.Minute),
				History:  providerprofile.CacheDuration(5 * time.Minute),
			},
		}
		prof37 := sim.ResolveProfile(pol5m, sim.GrammarBedrockConverse, "anthropic.claude-3-7-sonnet-20250219-v1:0")
		input1h := &bedrockruntime.ConverseInput{
			ModelId: aws.String("anthropic.claude-3-7-sonnet-20250219-v1:0"),
			System: []brtypes.SystemContentBlock{
				&brtypes.SystemContentBlockMemberText{Value: "standing"},
				&brtypes.SystemContentBlockMemberCachePoint{Value: brtypes.CachePointBlock{
					Type: brtypes.CachePointTypeDefault,
					Ttl:  brtypes.CacheTTLOneHour,
				}},
			},
		}
		parsed37, err := sim.ParseBedrockConverseInput(input1h, prof37, counter, sim.ParseOptions{})
		testutil.FailErr(t, "parse bedrock 3.7 1h", err)
		if !hasViolation(parsed37, "invalid_ttl") {
			t.Fatalf("violations = %+v, want invalid_ttl for 3.7 1h", parsed37.Violations)
		}

		pol4 := providerprofile.PromptCachePolicy{
			Profile: "bedrock",
			Mode:    providerprofile.PromptCacheExplicitBreakpoints,
			Lifetime: providerprofile.PromptCacheLifetime{
				Standing: providerprofile.CacheDuration(time.Hour),
				History:  providerprofile.CacheDuration(5 * time.Minute),
			},
		}
		prof4 := sim.ResolveProfile(pol4, sim.GrammarBedrockConverse, "anthropic.claude-sonnet-4-20250514-v1:0")
		input1h.ModelId = aws.String("anthropic.claude-sonnet-4-20250514-v1:0")
		parsed4, err := sim.ParseBedrockConverseInput(input1h, prof4, counter, sim.ParseOptions{})
		testutil.FailErr(t, "parse bedrock 4 1h", err)
		if len(parsed4.Violations) != 0 {
			t.Fatalf("unexpected violations on Bedrock Claude 4: %+v", parsed4.Violations)
		}
	})
}

func TestOpenAIAndProxyWireGrammar(t *testing.T) {
	counter := fixedCounter(1000)

	t.Run("OpenRouter top-level cache_control over volatile tail flagged", func(t *testing.T) {
		pol := providerprofile.PromptCachePolicy{
			Profile:        "openrouter",
			Mode:           providerprofile.PromptCacheAutomaticPrefix,
			SessionKey:     true,
			AffinityHeader: "x-session-id",
			Marker:         providerprofile.PromptCacheMarkerCacheControl,
			RequestMarker:  true,
		}
		prof := sim.ResolveProfile(pol, sim.GrammarOpenAIChat, "anthropic/claude-sonnet-4-5")
		body := `{
			"model": "anthropic/claude-sonnet-4-5",
			"prompt_cache_key": "sess-1",
			"cache_control": {"type": "ephemeral"},
			"messages": [
				{"role": "system", "content": [{"type": "text", "text": "sys", "cache_control": {"type": "ephemeral"}}]},
				{"role": "user", "content": "volatile tail"}
			]
		}`
		hdr := http.Header{"X-Session-Id": []string{"sess-1"}}
		parsed, err := sim.ParseOpenAIRequest([]byte(body), hdr, prof, counter, sim.ParseOptions{HasVolatileTail: true})
		testutil.FailErr(t, "parse openrouter request", err)
		if parsed.AffinityValue != "sess-1" || parsed.PromptCacheKey != "sess-1" {
			t.Fatalf("affinity=%q key=%q, want sess-1", parsed.AffinityValue, parsed.PromptCacheKey)
		}
		if !hasViolation(parsed, "top_level_marker_covers_volatile_tail") {
			t.Fatalf("violations = %+v, want top_level_marker_covers_volatile_tail", parsed.Violations)
		}
	})

	t.Run("OpenAI gpt-5.6 explicit breakpoint slot limit of 3", func(t *testing.T) {
		pol := providerprofile.PromptCachePolicy{
			Profile:    "openai",
			Mode:       providerprofile.PromptCacheAutomaticPrefix,
			SessionKey: true,
			Marker:     providerprofile.PromptCacheMarkerBreakpoint,
		}
		prof := sim.ResolveProfile(pol, sim.GrammarOpenAIChat, "gpt-5.6")
		req := map[string]any{
			"model":            "gpt-5.6",
			"prompt_cache_key": "sess-2",
			"messages": []map[string]any{
				{"role": "system", "content": []map[string]any{{"type": "text", "text": "s1", "prompt_cache_breakpoint": map[string]any{"mode": "explicit"}}}},
				{"role": "user", "content": []map[string]any{{"type": "text", "text": "u1", "prompt_cache_breakpoint": map[string]any{"mode": "explicit"}}}},
				{"role": "assistant", "content": []map[string]any{{"type": "text", "text": "a1", "prompt_cache_breakpoint": map[string]any{"mode": "explicit"}}}},
				{"role": "user", "content": []map[string]any{{"type": "text", "text": "u2", "prompt_cache_breakpoint": map[string]any{"mode": "explicit"}}}},
			},
		}
		raw, err := json.Marshal(req)
		testutil.FailErr(t, "marshal openai 4 breakpoints", err)
		parsed, err := sim.ParseOpenAIRequest(raw, nil, prof, counter, sim.ParseOptions{})
		testutil.FailErr(t, "parse openai 4 breakpoints", err)
		if !hasViolation(parsed, "slot_limit_exceeded") {
			t.Fatalf("violations = %+v, want slot_limit_exceeded", parsed.Violations)
		}
	})
}

func TestCounterIdentityAndShippedCatalogResolution(t *testing.T) {
	cKnown, err := sim.CounterForModel("gpt-4.1")
	testutil.FailErr(t, "counter for gpt-4.1", err)
	if cKnown.Identity != "tiktoken:o200k_base" || cKnown.Unit != sim.UnitTokens || cKnown.IsEstimate() {
		t.Fatalf("gpt-4.1 counter = %+v, want tiktoken:o200k_base tokens non-estimate", cKnown)
	}
	cUnknown, err := sim.CounterForModel("unlisted-local-model-v0")
	testutil.FailErr(t, "counter for unknown model", err)
	if cUnknown.Identity != sim.ProxyBytesDiv4Identity || cUnknown.Unit != sim.UnitEstimatedTokens || !cUnknown.IsEstimate() {
		t.Fatalf("unknown counter = %+v, want proxy:bytes_div_4 estimated_tokens", cUnknown)
	}
	n, err := cUnknown.Count("12345678")
	testutil.FailErr(t, "count proxy bytes", err)
	if n != 2 {
		t.Fatalf("proxy count for 8 bytes = %d, want 2", n)
	}

	// Verify shipped providers.yaml resolves Bedrock Claude 3.7, Claude 4, and Nova independently.
	data, err := config.Read(config.Providers)
	testutil.FailErr(t, "read providers catalog", err)
	var catalog struct {
		Profiles map[string]providerprofile.PromptCachePolicy `yaml:"prompt_cache_profiles"`
		Rules    []providerprofile.PromptCacheRule            `yaml:"model_prompt_cache"`
	}
	testutil.FailErr(t, "parse providers catalog", yaml.Unmarshal(data, &catalog))
	providerprofile.SetPromptCacheRules(catalog.Rules)
	t.Cleanup(func() { providerprofile.SetPromptCacheRules(nil) })

	bedrockPolicy := catalog.Profiles["bedrock"]
	bedrockPolicy.Profile = "bedrock"
	pNova := sim.ResolveProfile(bedrockPolicy, sim.GrammarBedrockConverse, "amazon.nova-2-lite-v1:0")
	pClaude37 := sim.ResolveProfile(bedrockPolicy, sim.GrammarBedrockConverse, "anthropic.claude-3-7-sonnet-20250219-v1:0")
	pClaude4 := sim.ResolveProfile(bedrockPolicy, sim.GrammarBedrockConverse, "anthropic.claude-sonnet-4-20250514-v1:0")
	if pNova.Lookup != sim.LookupExplicitExact || !pNova.TTL.BareCheckpointOnly {
		t.Fatalf("shipped Nova profile = %+v, want ExplicitExact + BareCheckpointOnly", pNova)
	}
	if pClaude37.AllowsTTL(time.Hour) || !pClaude37.AllowsTTL(5*time.Minute) {
		t.Fatalf("shipped Bedrock Claude 3.7 TTLs = %+v, want 5m only", pClaude37.TTL)
	}
	if !pClaude4.AllowsTTL(time.Hour) || !pClaude4.AllowsTTL(5*time.Minute) {
		t.Fatalf("shipped Bedrock Claude 4 TTLs = %+v, want 1h and 5m", pClaude4.TTL)
	}
}
