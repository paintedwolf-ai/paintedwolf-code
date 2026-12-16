package promptcachesim_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/bedrockruntime"
	brtypes "github.com/aws/aws-sdk-go-v2/service/bedrockruntime/types"
	"github.com/lycaon/lycaon/internal/llm/providerprofile"
	"github.com/lycaon/lycaon/internal/testutil"
	sim "github.com/lycaon/lycaon/test/promptcachesim"
)

// Each row is a provider behaviour the cited documentation states; the
// simulator must reproduce it.
func TestDocumentedProviderExamples(t *testing.T) {
	for _, example := range []struct {
		name, source string
		check        func(t *testing.T)
	}{
		{"a cache hit is looked up at most 20 blocks before a marker", "https://platform.claude.com/docs/en/build-with-claude/prompt-caching", anthropicLookbackTwentyBlocks},
		{"the lookback counts content blocks, so consecutive tool results collapse differently from alternating turns", "https://platform.claude.com/docs/en/build-with-claude/prompt-caching", anthropicToolRunsCountAsBlocks},
		{"each Claude model has a documented minimum cacheable prefix", "https://platform.claude.com/docs/en/build-with-claude/prompt-caching", claudeMinimumCacheableTokens},
		{"at most four markers, none on thinking blocks, lifetimes never increasing", "https://platform.claude.com/docs/en/build-with-claude/prompt-caching", anthropicMarkerGrammar},
		{"Nova takes bare cachePoints outside toolConfig; Claude 3.7 takes only the 5m lifetime", "https://docs.aws.amazon.com/bedrock/latest/userguide/prompt-caching.html", bedrockCheckpointGrammar},
		{"Nova reads only at a checkpoint, with no lookback, within its token bounds", "https://docs.aws.amazon.com/bedrock/latest/userguide/prompt-caching.html", bedrockNovaExactCheckpoints},
		{"explicit breakpoints are limited to three; a request-level marker covers the volatile tail", "https://developers.openai.com/api/docs/guides/prompt-caching", openAIBreakpointGrammar},
		{"automatic caching reuses whole blocks of the longest resident prefix", "https://developers.openai.com/api/docs/guides/prompt-caching", automaticPrefixBlocks},
	} {
		t.Run(example.name, example.check)
	}
}

func anthropicLookbackTwentyBlocks(t *testing.T) {
	clock := sim.NewFakeClock(time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC))
	engine := sim.NewSimulator(clock)
	prof := anthropicProfile()
	prof.PriceSchedule = syntheticTariff(t)
	counter := fixedCounter(1000)
	ns := sim.Namespace{RouteID: "anthropic", Endpoint: "https://api.anthropic.com", Model: "claude-sonnet-4-5", WorkspaceScope: "ws-1"}

	// Seed cache at position 0 (system = 2000 tokens -> 2 blocks, checkpoint at index 1).
	sys := []map[string]any{
		{"type": "text", "text": "standing-0"},
		{"type": "text", "text": "standing-1", "cache_control": map[string]any{"type": "ephemeral", "ttl": "5m"}},
	}
	p0, err := sim.ParseAnthropicRequest(buildAnthropicJSON(t, prof.Model, sys, nil), prof, counter, sim.ParseOptions{})
	testutil.FailErr(t, "parse seed", err)
	r0, err := engine.Simulate(sim.SimRequest{Namespace: ns, Profile: prof, Counter: counter, Parsed: p0})
	testutil.FailErr(t, "simulate seed", err)
	if r0.Bins.WriteByTTL[5*time.Minute] != 2000 || r0.Bins.Read != 0 {
		t.Fatalf("seed bins = %+v, want write[5m]=2000 read=0", r0.Bins)
	}

	// Unmark standing-1; add 19 trailing text blocks with marker on the 19th (distance 19 -> HIT).
	sysUnmarked := []map[string]any{
		{"type": "text", "text": "standing-0"},
		{"type": "text", "text": "standing-1"},
	}
	makeTrailing := func(count int) []map[string]any {
		msgs := make([]map[string]any, 0, count)
		for i := 1; i <= count; i++ {
			role := "user"
			if i%2 == 0 {
				role = "assistant"
			}
			blk := map[string]any{"type": "text", "text": fmt.Sprintf("turn-%d", i)}
			if i == count {
				blk["cache_control"] = map[string]any{"type": "ephemeral", "ttl": "5m"}
			}
			msgs = append(msgs, map[string]any{"role": role, "content": []map[string]any{blk}})
		}
		return msgs
	}

	p19, err := sim.ParseAnthropicRequest(buildAnthropicJSON(t, prof.Model, sysUnmarked, makeTrailing(19)), prof, counter, sim.ParseOptions{})
	testutil.FailErr(t, "parse dist 19", err)
	r19, err := engine.Simulate(sim.SimRequest{Namespace: ns, Profile: prof, Counter: counter, Parsed: p19})
	testutil.FailErr(t, "simulate dist 19", err)
	if r19.Bins.Read != 2000 || r19.Bins.WriteByTTL[5*time.Minute] != 19000 {
		t.Fatalf("distance 19 bins = %+v, want read=2000 write[5m]=19000", r19.Bins)
	}

	// Fresh simulator for distance 20 test so the dist-19 write doesn't satisfy it.
	engine2 := sim.NewSimulator(clock)
	_, err = engine2.Simulate(sim.SimRequest{Namespace: ns, Profile: prof, Counter: counter, Parsed: p0})
	testutil.FailErr(t, "seed engine2", err)

	p20, err := sim.ParseAnthropicRequest(buildAnthropicJSON(t, prof.Model, sysUnmarked, makeTrailing(20)), prof, counter, sim.ParseOptions{})
	testutil.FailErr(t, "parse dist 20", err)
	r20, err := engine2.Simulate(sim.SimRequest{Namespace: ns, Profile: prof, Counter: counter, Parsed: p20})
	testutil.FailErr(t, "simulate dist 20", err)
	if r20.Bins.Read != 0 || r20.Bins.WriteByTTL[5*time.Minute] != 22000 {
		t.Fatalf("distance 20 bins = %+v, want read=0 write[5m]=22000", r20.Bins)
	}
	if len(r20.Intervals) == 0 || r20.Intervals[0].PrimaryCause != sim.CauseLookbackExceeded {
		t.Fatalf("distance 20 intervals = %+v, want CauseLookbackExceeded", r20.Intervals)
	}
}

func anthropicToolRunsCountAsBlocks(t *testing.T) {
	clock := sim.NewFakeClock(time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC))
	prof := anthropicProfile()
	prof.PriceSchedule = syntheticTariff(t)
	counter := fixedCounter(2000) // above Claude's 1024-token minimum
	ns := sim.Namespace{RouteID: "anthropic", Model: prof.Model, WorkspaceScope: "ws-tools"}

	seedSys := []map[string]any{
		{"type": "text", "text": "standing", "cache_control": map[string]any{"type": "ephemeral", "ttl": "5m"}},
	}
	unmarkedSys := []map[string]any{{"type": "text", "text": "standing"}}
	seedParsed, err := sim.ParseAnthropicRequest(buildAnthropicJSON(t, prof.Model, seedSys, nil), prof, counter, sim.ParseOptions{})
	testutil.FailErr(t, "parse tool seed", err)

	// Case A: 30 parallel tool_use followed by 30 parallel tool_result -> collapses to 2 positions (distance 2 -> HIT).
	engineParallel := sim.NewSimulator(clock)
	_, err = engineParallel.Simulate(sim.SimRequest{Namespace: ns, Profile: prof, Counter: counter, Parsed: seedParsed})
	testutil.FailErr(t, "seed parallel", err)

	toolUses := make([]map[string]any, 30)
	toolResults := make([]map[string]any, 30)
	for i := 0; i < 30; i++ {
		toolUses[i] = map[string]any{"type": "tool_use", "id": fmt.Sprintf("tu-%d", i), "name": "read", "input": map[string]any{"i": i}}
		resBlk := map[string]any{"type": "tool_result", "tool_use_id": fmt.Sprintf("tu-%d", i), "content": fmt.Sprintf("res-%d", i)}
		if i == 29 {
			resBlk["cache_control"] = map[string]any{"type": "ephemeral", "ttl": "5m"}
		}
		toolResults[i] = resBlk
	}
	parallelMsgs := []map[string]any{
		{"role": "assistant", "content": toolUses},
		{"role": "user", "content": toolResults},
	}
	pPar, err := sim.ParseAnthropicRequest(buildAnthropicJSON(t, prof.Model, unmarkedSys, parallelMsgs), prof, counter, sim.ParseOptions{})
	testutil.FailErr(t, "parse parallel tool run", err)
	rPar, err := engineParallel.Simulate(sim.SimRequest{Namespace: ns, Profile: prof, Counter: counter, Parsed: pPar})
	testutil.FailErr(t, "simulate parallel tool run", err)
	if rPar.Bins.Read != 2000 || rPar.Bins.WriteByTTL[5*time.Minute] != 120000 {
		t.Fatalf("parallel tool run bins = %+v, want read=2000 write[5m]=120000", rPar.Bins)
	}

	// Case B: 30 alternating tool_use / tool_result turns -> 30 distinct positions (distance 30 >= 20 -> MISS).
	engineAlt := sim.NewSimulator(clock)
	_, err = engineAlt.Simulate(sim.SimRequest{Namespace: ns, Profile: prof, Counter: counter, Parsed: seedParsed})
	testutil.FailErr(t, "seed alternating", err)

	altMsgs := make([]map[string]any, 0, 30)
	for i := 0; i < 15; i++ {
		altMsgs = append(altMsgs, map[string]any{
			"role":    "assistant",
			"content": []map[string]any{{"type": "tool_use", "id": fmt.Sprintf("a-%d", i), "name": "read", "input": map[string]any{"i": i}}},
		})
		resBlk := map[string]any{"type": "tool_result", "tool_use_id": fmt.Sprintf("a-%d", i), "content": fmt.Sprintf("r-%d", i)}
		if i == 14 {
			resBlk["cache_control"] = map[string]any{"type": "ephemeral", "ttl": "5m"}
		}
		altMsgs = append(altMsgs, map[string]any{
			"role":    "user",
			"content": []map[string]any{resBlk},
		})
	}
	pAlt, err := sim.ParseAnthropicRequest(buildAnthropicJSON(t, prof.Model, unmarkedSys, altMsgs), prof, counter, sim.ParseOptions{})
	testutil.FailErr(t, "parse alternating tools", err)
	rAlt, err := engineAlt.Simulate(sim.SimRequest{Namespace: ns, Profile: prof, Counter: counter, Parsed: pAlt})
	testutil.FailErr(t, "simulate alternating tools", err)
	if rAlt.Bins.Read != 0 || rAlt.Bins.WriteByTTL[5*time.Minute] != 62000 {
		t.Fatalf("alternating tools bins = %+v, want read=0 write[5m]=62000", rAlt.Bins)
	}
	if rAlt.Intervals[0].PrimaryCause != sim.CauseLookbackExceeded {
		t.Fatalf("alternating tools cause = %q, want CauseLookbackExceeded", rAlt.Intervals[0].PrimaryCause)
	}
}

func claudeMinimumCacheableTokens(t *testing.T) {
	pol := providerprofile.PromptCachePolicy{Profile: "anthropic", Mode: providerprofile.PromptCacheExplicitBreakpoints}

	// Alias parity: hyphen and dot spellings resolve identically.
	pHyphen := sim.ResolveProfile(pol, sim.GrammarAnthropicMessages, "claude-opus-4-6")
	pDot := sim.ResolveProfile(pol, sim.GrammarAnthropicMessages, "claude-opus-4.6")
	if !pHyphen.Bounds.Known || pHyphen.Bounds != pDot.Bounds || pHyphen.Bounds.MinEligible != 4096 {
		t.Fatalf("alias mismatch: hyphen=%+v dot=%+v, want MinEligible=4096", pHyphen.Bounds, pDot.Bounds)
	}

	// Unknown and near-match unsourced Claude models stay explicitly unknown rather than guessing 1024.
	for _, unknownModel := range []string{"claude-future-99", "claude-opus-4-9", "claude-opus-4-99", "claude-sonnet-4-7"} {
		pUnknown := sim.ResolveProfile(pol, sim.GrammarAnthropicMessages, unknownModel)
		if pUnknown.Bounds.Known || pUnknown.Bounds.MinEligible != 0 {
			t.Fatalf("unknown/near-match model %q should have Known=false MinEligible=0, got %+v", unknownModel, pUnknown.Bounds)
		}
	}

	// Threshold between 1024 and 4096 (2048 tokens): eligible on Sonnet 4 (1024 min), below-min on Opus 4.6 (4096 min).
	counter := sim.NewFixtureCounter("fixture-2048", func(string) int { return 2048 })
	eng := sim.NewSimulator(sim.NewFakeClock(time.Date(2026, 12, 13, 8, 0, 0, 0, time.UTC)))
	sonnetProf := sim.ResolveProfile(pol, sim.GrammarAnthropicMessages, "claude-sonnet-4-5")
	opusProf := sim.ResolveProfile(pol, sim.GrammarAnthropicMessages, "claude-opus-4.6")

	pSonnet, err := sim.ParseAnthropicRequest([]byte(`{"model":"claude-sonnet-4-5","system":[{"type":"text","text":"sys","cache_control":{"type":"ephemeral","ttl":"5m"}}],"messages":[]}`), sonnetProf, counter, sim.ParseOptions{})
	testutil.FailErr(t, "parse sonnet 2048", err)
	rSonnet, err := eng.Simulate(sim.SimRequest{Namespace: sim.Namespace{RouteID: "anthropic", Model: "claude-sonnet-4-5"}, Profile: sonnetProf, Counter: counter, Parsed: pSonnet})
	testutil.FailErr(t, "sim sonnet 2048", err)
	if rSonnet.Bins.WriteByTTL[5*time.Minute] != 2048 || rSonnet.Bins.Uncached != 0 {
		t.Fatalf("sonnet 2048 bins = %+v, want 5m write=2048", rSonnet.Bins)
	}

	pOpus, err := sim.ParseAnthropicRequest([]byte(`{"model":"claude-opus-4.6","system":[{"type":"text","text":"sys","cache_control":{"type":"ephemeral","ttl":"5m"}}],"messages":[]}`), opusProf, counter, sim.ParseOptions{})
	testutil.FailErr(t, "parse opus 2048", err)
	rOpus, err := eng.Simulate(sim.SimRequest{Namespace: sim.Namespace{RouteID: "anthropic", Model: "claude-opus-4.6"}, Profile: opusProf, Counter: counter, Parsed: pOpus})
	testutil.FailErr(t, "sim opus 2048", err)
	if rOpus.Bins.Uncached != 2048 || len(rOpus.Bins.WriteByTTL) != 0 {
		t.Fatalf("opus 4.6 2048 bins = %+v, want uncached=2048 (below 4096 min)", rOpus.Bins)
	}
}

func anthropicMarkerGrammar(t *testing.T) {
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

func bedrockCheckpointGrammar(t *testing.T) {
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

func bedrockNovaExactCheckpoints(t *testing.T) {
	t0 := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	clock := sim.NewFakeClock(t0)
	eng := sim.NewSimulator(clock)

	novaPolicy := providerprofile.PromptCachePolicy{
		Profile:   "bedrock",
		Mode:      providerprofile.PromptCacheExplicitBreakpoints,
		ColdAfter: providerprofile.CacheDuration(5 * time.Minute),
	}
	prof := sim.ResolveProfile(novaPolicy, sim.GrammarBedrockConverse, "amazon.nova-lite-v1:0")
	tokMap := map[string]int{"SMALL": 500, "MEDIUM": 5000, "EXTRA": 1000, "HUGE": 25000}
	counter := sim.NewFixtureCounter("fixture:nova", func(s string) int { return tokMap[s] })
	ns := sim.Namespace{RouteID: "bedrock", Model: prof.Model, WorkspaceScope: "ws-nova"}

	// 1. Below minimum (500 < 1000) -> uncached, CauseBelowMinimum.
	below := &bedrockruntime.ConverseInput{
		ModelId: aws.String(prof.Model),
		System: []brtypes.SystemContentBlock{
			&brtypes.SystemContentBlockMemberText{Value: "SMALL"},
			&brtypes.SystemContentBlockMemberCachePoint{Value: brtypes.CachePointBlock{Type: brtypes.CachePointTypeDefault}},
		},
	}
	pBelow, err := sim.ParseBedrockConverseInput(below, prof, counter, sim.ParseOptions{})
	testutil.FailErr(t, "parse nova below min", err)
	rBelow, err := eng.Simulate(sim.SimRequest{Namespace: ns, Profile: prof, Counter: counter, Parsed: pBelow})
	testutil.FailErr(t, "sim nova below min", err)
	if rBelow.Bins.Uncached != 500 || rBelow.Intervals[0].PrimaryCause != sim.CauseBelowMinimum {
		t.Fatalf("nova below min = %+v, want uncached=500 CauseBelowMinimum", rBelow)
	}

	// 2. Above maximum (25000 > 20000) -> uncached, CauseAboveMaximum.
	above := &bedrockruntime.ConverseInput{
		ModelId: aws.String(prof.Model),
		System: []brtypes.SystemContentBlock{
			&brtypes.SystemContentBlockMemberText{Value: "HUGE"},
			&brtypes.SystemContentBlockMemberCachePoint{Value: brtypes.CachePointBlock{Type: brtypes.CachePointTypeDefault}},
		},
	}
	pAbove, err := sim.ParseBedrockConverseInput(above, prof, counter, sim.ParseOptions{})
	testutil.FailErr(t, "parse nova above max", err)
	rAbove, err := eng.Simulate(sim.SimRequest{Namespace: ns, Profile: prof, Counter: counter, Parsed: pAbove})
	testutil.FailErr(t, "sim nova above max", err)
	if rAbove.Bins.Uncached != 25000 || rAbove.Intervals[0].PrimaryCause != sim.CauseAboveMaximum {
		t.Fatalf("nova above max = %+v, want uncached=25000 CauseAboveMaximum", rAbove)
	}

	// 3. Eligible 5000-token prefix writes; exact match hits; 1-block-later marker misses (NO lookback).
	seed := &bedrockruntime.ConverseInput{
		ModelId: aws.String(prof.Model),
		System: []brtypes.SystemContentBlock{
			&brtypes.SystemContentBlockMemberText{Value: "MEDIUM"},
			&brtypes.SystemContentBlockMemberCachePoint{Value: brtypes.CachePointBlock{Type: brtypes.CachePointTypeDefault}},
		},
	}
	pSeed, err := sim.ParseBedrockConverseInput(seed, prof, counter, sim.ParseOptions{})
	testutil.FailErr(t, "parse nova seed", err)
	rSeed, err := eng.Simulate(sim.SimRequest{Namespace: ns, Profile: prof, Counter: counter, Parsed: pSeed})
	testutil.FailErr(t, "sim nova seed", err)
	if rSeed.Bins.WriteByTTL[5*time.Minute] != 5000 {
		t.Fatalf("nova seed bins = %+v, want write[5m]=5000", rSeed.Bins)
	}

	// Exact match hits.
	rHit, err := eng.Simulate(sim.SimRequest{Namespace: ns, Profile: prof, Counter: counter, Parsed: pSeed})
	testutil.FailErr(t, "sim nova exact hit", err)
	if rHit.Bins.Read != 5000 {
		t.Fatalf("nova exact hit bins = %+v, want read=5000", rHit.Bins)
	}

	// Checkpoint moved 1 block forward without keeping prior checkpoint -> MISS (no lookback!).
	shifted := &bedrockruntime.ConverseInput{
		ModelId: aws.String(prof.Model),
		System:  []brtypes.SystemContentBlock{&brtypes.SystemContentBlockMemberText{Value: "MEDIUM"}},
		Messages: []brtypes.Message{{
			Role: brtypes.ConversationRoleUser,
			Content: []brtypes.ContentBlock{
				&brtypes.ContentBlockMemberText{Value: "EXTRA"},
				&brtypes.ContentBlockMemberCachePoint{Value: brtypes.CachePointBlock{Type: brtypes.CachePointTypeDefault}},
			},
		}},
	}
	pShifted, err := sim.ParseBedrockConverseInput(shifted, prof, counter, sim.ParseOptions{})
	testutil.FailErr(t, "parse nova shifted", err)
	rShifted, err := eng.Simulate(sim.SimRequest{Namespace: ns, Profile: prof, Counter: counter, Parsed: pShifted})
	testutil.FailErr(t, "sim nova shifted", err)
	if rShifted.Bins.Read != 0 || rShifted.Bins.WriteByTTL[5*time.Minute] != 6000 {
		t.Fatalf("nova shifted bins = %+v, want read=0 write[5m]=6000 (no lookback)", rShifted.Bins)
	}
}

func openAIBreakpointGrammar(t *testing.T) {
	counter := fixedCounter(1000)

	t.Run("OpenRouter top-level cache_control over volatile tail flagged", func(t *testing.T) {
		pol := providerprofile.PromptCachePolicy{
			Profile:        "openrouter",
			Mode:           providerprofile.PromptCacheAutomaticPrefix,
			SessionKey:     true,
			AffinityHeader: "x-session-id",
			Marker:         providerprofile.PromptCacheMarkerCacheControl,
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

func automaticPrefixBlocks(t *testing.T) {
	eng := sim.NewSimulator(nil)
	pol := providerprofile.PromptCachePolicy{
		Profile: "openai", Mode: providerprofile.PromptCacheAutomaticPrefix, SessionKey: true,
	}
	counter := sim.NewProxyCounter() // 4 bytes = 1 estimated_token

	// 1. Intra-position common-block reuse: single 512-token message (2048 bytes) with BlockSizeTokens=128.
	// Mutating bytes after the first 256 tokens (1024 bytes) must still read 256 tokens!
	profBlock := sim.ResolveProfile(pol, sim.GrammarOpenAIChat, "gpt-4.1",
		sim.WithTokenBounds(sim.TokenBounds{MinEligible: 128, Known: true}),
		sim.WithResidency(sim.ResidencyScenario{Name: "openai-128-blocks", ColdAfter: 10 * time.Minute, BlockSizeTokens: 128}))
	ns := sim.Namespace{RouteID: "openai", Model: "gpt-4.1", WorkspaceScope: "ws-blocks"}

	commonPrefix := strings.Repeat("AAAA", 256) // 1024 bytes = 256 estimated tokens = 2 full 128-token blocks
	msg1 := `{"model":"gpt-4.1","messages":[{"role":"system","content":"` + commonPrefix + strings.Repeat("BBBB", 256) + `"}]}`
	msg2 := `{"model":"gpt-4.1","messages":[{"role":"system","content":"` + commonPrefix + strings.Repeat("CCCC", 256) + `"}]}`

	p1, err := sim.ParseOpenAIRequest([]byte(msg1), nil, profBlock, counter, sim.ParseOptions{})
	testutil.FailErr(t, "parse block msg1", err)
	_, err = eng.Simulate(sim.SimRequest{Namespace: ns, Profile: profBlock, Counter: counter, Parsed: p1})
	testutil.FailErr(t, "seed block msg1", err)

	p2, err := sim.ParseOpenAIRequest([]byte(msg2), nil, profBlock, counter, sim.ParseOptions{})
	testutil.FailErr(t, "parse block msg2", err)
	r2, err := eng.Simulate(sim.SimRequest{Namespace: ns, Profile: profBlock, Counter: counter, Parsed: p2})
	testutil.FailErr(t, "sim block msg2", err)
	if r2.Bins.Read != 256 || r2.Bins.Uncached != 256 {
		t.Fatalf("intra-position block reuse bins = %+v, want read=256 uncached=256", r2.Bins)
	}

	// 2. MaxEligible enforcement caps automatic-prefix read/cache at MaxEligible (256 of 512 tokens).
	engCap := sim.NewSimulator(nil)
	profCap := sim.ResolveProfile(pol, sim.GrammarOpenAIChat, "gpt-4.1",
		sim.WithTokenBounds(sim.TokenBounds{MinEligible: 128, MaxEligible: 256, Known: true}),
		sim.WithResidency(sim.ResidencyScenario{Name: "openai-capped-256", ColdAfter: 10 * time.Minute, BlockSizeTokens: 128}))
	_, err = engCap.Simulate(sim.SimRequest{Namespace: ns, Profile: profCap, Counter: counter, Parsed: p1})
	testutil.FailErr(t, "seed capped", err)
	rCap, err := engCap.Simulate(sim.SimRequest{Namespace: ns, Profile: profCap, Counter: counter, Parsed: p1})
	testutil.FailErr(t, "hit capped", err)
	if rCap.Bins.Read != 256 || rCap.Bins.Uncached != 256 {
		t.Fatalf("MaxEligible capped bins = %+v, want read=256 uncached=256", rCap.Bins)
	}
}

func syntheticTariff(t *testing.T) sim.PriceSchedule {
	t.Helper()
	sched, err := sim.SyntheticTariff("architecture-calibration", "0.05", "1.25", "2")
	testutil.FailErr(t, "synthetic tariff", err)
	return sched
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

func buildAnthropicJSON(t *testing.T, model string, system []map[string]any, msgs []map[string]any) []byte {
	t.Helper()
	raw, err := json.Marshal(map[string]any{
		"model":    model,
		"system":   system,
		"messages": msgs,
	})
	testutil.FailErr(t, "marshal anthropic request", err)
	return raw
}

func fixedCounter(perBlock int) sim.UnitCounter {
	return sim.NewFixtureCounter("fixture:fixed", func(s string) int {
		if s == "" {
			return 0
		}
		return perBlock
	})
}

func hasViolation(parsed *sim.ParsedRequest, code string) bool {
	for _, v := range parsed.Violations {
		if v.Code == code {
			return true
		}
	}
	return false
}
