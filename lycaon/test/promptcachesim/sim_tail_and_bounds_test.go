package promptcachesim_test

import (
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/bedrockruntime"
	brtypes "github.com/aws/aws-sdk-go-v2/service/bedrockruntime/types"
	"github.com/lycaon/lycaon/internal/llm/providerprofile"
	"github.com/lycaon/lycaon/internal/testutil"
	sim "github.com/lycaon/lycaon/test/promptcachesim"
)

func TestVolatileTailExplicitMarkerViolationsAcrossGrammars(t *testing.T) {
	counter := sim.NewFixtureCounter("fixture-tokens", func(string) int { return 1500 })

	t.Run("claude marked tail vs legal marker before multi-position tail", func(t *testing.T) {
		prof := anthropicProfile()
		// Explicit cache_control on last position with 2-position volatile tail -> violation surfaced.
		markedTail := `{"model":"claude-sonnet-4-5","system":[{"type":"text","text":"sys","cache_control":{"type":"ephemeral","ttl":"1h"}}],"messages":[{"role":"user","content":[{"type":"text","text":"hist"},{"type":"text","text":"tail1"},{"type":"text","text":"tail2","cache_control":{"type":"ephemeral","ttl":"5m"}}]}]}`
		pBad, err := sim.ParseAnthropicRequest([]byte(markedTail), prof, counter, sim.ParseOptions{VolatileTrailingPositions: 2})
		testutil.FailErr(t, "parse marked tail", err)
		if !hasViolationCode(pBad.Violations, "marker_covers_volatile_tail") {
			t.Fatalf("expected marker_covers_volatile_tail violation on explicit tail marker, got %+v", pBad.Violations)
		}

		// Legal marker immediately before the 2-position volatile tail -> zero violations, tail charged as uncached.
		legal := `{"model":"claude-sonnet-4-5","system":[{"type":"text","text":"sys","cache_control":{"type":"ephemeral","ttl":"1h"}}],"messages":[{"role":"user","content":[{"type":"text","text":"hist","cache_control":{"type":"ephemeral","ttl":"5m"}},{"type":"text","text":"tail1"},{"type":"text","text":"tail2"}]}]}`
		pGood, err := sim.ParseAnthropicRequest([]byte(legal), prof, counter, sim.ParseOptions{VolatileTrailingPositions: 2})
		testutil.FailErr(t, "parse legal marker before tail", err)
		if len(pGood.Violations) != 0 {
			t.Fatalf("unexpected violations on legal pre-tail marker: %+v", pGood.Violations)
		}
		eng := sim.NewSimulator(sim.NewFakeClock(time.Date(2026, 12, 13, 8, 0, 0, 0, time.UTC)))
		res, err := eng.Simulate(sim.SimRequest{
			Namespace: sim.Namespace{RouteID: "anthropic", Model: "claude-sonnet-4-5"},
			Profile:   prof,
			Counter:   counter,
			Parsed:    pGood,
		})
		testutil.FailErr(t, "simulate legal pre-tail", err)
		if res.Bins.Uncached != 3000 || res.Bins.WriteByTTL[time.Hour] != 1500 || res.Bins.WriteByTTL[5*time.Minute] != 1500 {
			t.Fatalf("bins = %+v, want uncached=3000 1h=1500 5m=1500", res.Bins)
		}
	})

	t.Run("bedrock cachePoint on volatile tail surfaced", func(t *testing.T) {
		pol := providerprofile.PromptCachePolicy{Profile: "bedrock", Mode: providerprofile.PromptCacheExplicitBreakpoints}
		prof := sim.ResolveProfile(pol, sim.GrammarBedrockConverse, "amazon.nova-pro-v1:0")
		input := &bedrockruntime.ConverseInput{
			ModelId: aws.String("amazon.nova-pro-v1:0"),
			Messages: []brtypes.Message{{
				Role: brtypes.ConversationRoleUser,
				Content: []brtypes.ContentBlock{
					&brtypes.ContentBlockMemberText{Value: "hist"},
					&brtypes.ContentBlockMemberText{Value: "volatile-tail"},
					&brtypes.ContentBlockMemberCachePoint{Value: brtypes.CachePointBlock{Type: brtypes.CachePointTypeDefault}},
				},
			}},
		}
		parsed, err := sim.ParseBedrockConverseInput(input, prof, counter, sim.ParseOptions{HasVolatileTail: true})
		testutil.FailErr(t, "parse bedrock marked tail", err)
		if !hasViolationCode(parsed.Violations, "marker_covers_volatile_tail") {
			t.Fatalf("expected marker_covers_volatile_tail on bedrock tail cachePoint, got %+v", parsed.Violations)
		}
	})

	t.Run("openai proxy explicit marker on volatile tail surfaced", func(t *testing.T) {
		pol := providerprofile.PromptCachePolicy{
			Profile: "openrouter",
			Mode:    providerprofile.PromptCacheAutomaticPrefix,
			Marker:  providerprofile.PromptCacheMarkerCacheControl,
		}
		prof := sim.ResolveProfile(pol, sim.GrammarOpenAIChat, "anthropic/claude-sonnet-4-5")
		body := `{"model":"anthropic/claude-sonnet-4-5","messages":[{"role":"user","content":[{"type":"text","text":"hist"},{"type":"text","text":"tail","cache_control":{"type":"ephemeral"}}]}]}`
		parsed, err := sim.ParseOpenAIRequest([]byte(body), nil, prof, counter, sim.ParseOptions{HasVolatileTail: true})
		testutil.FailErr(t, "parse proxy marked tail", err)
		if !hasViolationCode(parsed.Violations, "marker_covers_volatile_tail") {
			t.Fatalf("expected marker_covers_volatile_tail on proxy tail marker, got %+v", parsed.Violations)
		}
	})
}

func TestClaudeTokenBoundsAliasParityUnknownAndThresholds(t *testing.T) {
	pol := providerprofile.PromptCachePolicy{Profile: "anthropic", Mode: providerprofile.PromptCacheExplicitBreakpoints}

	// Alias parity: hyphen and dot spellings resolve identically.
	pHyphen := sim.ResolveProfile(pol, sim.GrammarAnthropicMessages, "claude-opus-4-6")
	pDot := sim.ResolveProfile(pol, sim.GrammarAnthropicMessages, "claude-opus-4.6")
	if !pHyphen.Bounds.Known || pHyphen.Bounds != pDot.Bounds || pHyphen.Bounds.MinEligible != 4096 {
		t.Fatalf("alias mismatch: hyphen=%+v dot=%+v, want MinEligible=4096", pHyphen.Bounds, pDot.Bounds)
	}

	// Unknown and near-match unsourced Claude models stay explicitly unknown rather than guessing 1024.
	for _, unknownModel := range []string{"claude-future-99", "claude-opus-4-7", "claude-opus-4-99", "claude-sonnet-4-7"} {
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

func hasViolationCode(vs []sim.WireViolation, code string) bool {
	for _, v := range vs {
		if v.Code == code {
			return true
		}
	}
	return false
}
