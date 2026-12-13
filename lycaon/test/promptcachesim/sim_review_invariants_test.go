package promptcachesim_test

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/bedrockruntime"
	"github.com/aws/aws-sdk-go-v2/service/bedrockruntime/document"
	brtypes "github.com/aws/aws-sdk-go-v2/service/bedrockruntime/types"

	"github.com/lycaon/lycaon/internal/llm/providerprofile"
	"github.com/lycaon/lycaon/internal/testutil"
	sim "github.com/lycaon/lycaon/test/promptcachesim"
)

func TestEventTimeRenewalsAndResidentOnlyEviction(t *testing.T) {
	t0 := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	clock := sim.NewFakeClock(t0)
	eng := sim.NewSimulator(clock)
	prof := anthropicProfile()
	prof.PriceSchedule = syntheticTariff(t)
	counter := fixedCounter(2000)
	ns := sim.Namespace{RouteID: "anthropic", Model: prof.Model, WorkspaceScope: "ws-event"}

	sys := []map[string]any{
		{"type": "text", "text": "standing", "cache_control": map[string]any{"type": "ephemeral", "ttl": "5m"}},
	}
	parsed, err := sim.ParseAnthropicRequest(buildAnthropicJSON(t, prof.Model, sys, nil), prof, counter, sim.ParseOptions{})
	testutil.FailErr(t, "parse", err)

	// 1. Seed published at 0s (TTL 300s -> expires at 300s).
	_, err = eng.Simulate(sim.SimRequest{
		Namespace: ns, Profile: prof, Counter: counter, Parsed: parsed,
		Timing: sim.RequestTiming{Start: t0, Publish: t0},
	})
	testutil.FailErr(t, "seed at 0s", err)

	// 2. Call A starts at 299s (hits!) with renewal access at 305s.
	resA, err := eng.Simulate(sim.SimRequest{
		Namespace: ns, Profile: prof, Counter: counter, Parsed: parsed,
		Timing: sim.RequestTiming{Start: t0.Add(299 * time.Second), Publish: t0.Add(305 * time.Second), Access: t0.Add(305 * time.Second)},
	})
	testutil.FailErr(t, "call A at 299s", err)
	if resA.Bins.Read != 2000 {
		t.Fatalf("call A bins = %+v, want read=2000", resA.Bins)
	}

	// 3. Call B starts at 301s: renewal at 305s has NOT occurred yet -> MUST MISS!
	resB, err := eng.Simulate(sim.SimRequest{
		Namespace: ns, Profile: prof, Counter: counter, Parsed: parsed,
		Timing: sim.RequestTiming{Start: t0.Add(301 * time.Second), Publish: t0.Add(302 * time.Second)},
	})
	testutil.FailErr(t, "call B at 301s", err)
	if resB.Bins.Read != 0 || resB.Intervals[0].PrimaryCause != sim.CauseExpired {
		t.Fatalf("call B at 301s bins=%+v intervals=%+v, want read=0 CauseExpired", resB.Bins, resB.Intervals)
	}

	// 4. Reject non-monotonic timing (Access < Start).
	_, err = eng.Simulate(sim.SimRequest{
		Namespace: ns, Profile: prof, Counter: counter, Parsed: parsed,
		Timing: sim.RequestTiming{Start: t0.Add(10 * time.Second), Access: t0.Add(5 * time.Second)},
	})
	if !errors.Is(err, sim.ErrInvalidTiming) {
		t.Fatalf("non-monotonic Access < Start err = %v, want ErrInvalidTiming", err)
	}

	// 5. Resident-only eviction at event time:
	// Call starts at 0s, publishes at 10s; evict resident at 5s -> entry MUST remain readable at 11s!
	eng2 := sim.NewSimulator(sim.NewFakeClock(t0))
	_, err = eng2.Simulate(sim.SimRequest{
		Namespace: ns, Profile: prof, Counter: counter, Parsed: parsed,
		Timing: sim.RequestTiming{Start: t0, Publish: t0.Add(10 * time.Second)},
	})
	testutil.FailErr(t, "seed future publish at 10s", err)
	if n := eng2.EvictAt(t0.Add(5*time.Second), ns); n != 0 {
		t.Fatalf("EvictAt(5s) evicted %d entries, want 0 (entry not published until 10s)", n)
	}
	res11, err := eng2.Simulate(sim.SimRequest{
		Namespace: ns, Profile: prof, Counter: counter, Parsed: parsed,
		Timing: sim.RequestTiming{Start: t0.Add(11 * time.Second), Publish: t0.Add(12 * time.Second)},
	})
	testutil.FailErr(t, "read at 11s after 5s resident eviction", err)
	if res11.Bins.Read != 2000 {
		t.Fatalf("read at 11s bins = %+v, want read=2000", res11.Bins)
	}

	// 6. Explicit EvictInFlightAt invalidates unpublished future entries.
	eng3 := sim.NewSimulator(sim.NewFakeClock(t0))
	_, err = eng3.Simulate(sim.SimRequest{
		Namespace: ns, Profile: prof, Counter: counter, Parsed: parsed,
		Timing: sim.RequestTiming{Start: t0, Publish: t0.Add(10 * time.Second)},
	})
	testutil.FailErr(t, "seed eng3", err)
	if n := eng3.EvictInFlightAt(t0.Add(5*time.Second), ns); n != 1 {
		t.Fatalf("EvictInFlightAt(5s) evicted %d, want 1", n)
	}
	resInFlight, err := eng3.Simulate(sim.SimRequest{
		Namespace: ns, Profile: prof, Counter: counter, Parsed: parsed,
		Timing: sim.RequestTiming{Start: t0.Add(11 * time.Second)},
	})
	testutil.FailErr(t, "read after in-flight eviction", err)
	if resInFlight.Bins.Read != 0 || resInFlight.Intervals[0].PrimaryCause != sim.CauseEvicted {
		t.Fatalf("after in-flight eviction bins=%+v intervals=%+v, want read=0 CauseEvicted", resInFlight.Bins, resInFlight.Intervals)
	}
}

func TestNamespaceConflictRejected(t *testing.T) {
	eng := sim.NewSimulator(nil)
	prof := anthropicProfile()
	counter := fixedCounter(2000)
	sys := []map[string]any{{"type": "text", "text": "standing", "cache_control": map[string]any{"type": "ephemeral", "ttl": "5m"}}}
	parsed, err := sim.ParseAnthropicRequest(buildAnthropicJSON(t, "claude-sonnet-4-5", sys, nil), prof, counter, sim.ParseOptions{})
	testutil.FailErr(t, "parse", err)

	// Conflicting Namespace.Model must fail with ErrNamespaceConflict.
	_, err = eng.Simulate(sim.SimRequest{
		Namespace: sim.Namespace{RouteID: "anthropic", Model: "claude-opus-4-5"},
		Profile:   prof, Counter: counter, Parsed: parsed,
	})
	if !errors.Is(err, sim.ErrNamespaceConflict) {
		t.Fatalf("model conflict err = %v, want ErrNamespaceConflict", err)
	}

	// Conflicting Namespace.ControlsDigest must fail with ErrNamespaceConflict.
	_, err = eng.Simulate(sim.SimRequest{
		Namespace: sim.Namespace{RouteID: "anthropic", Model: "claude-sonnet-4-5", ControlsDigest: "stale-digest"},
		Profile:   prof, Counter: counter, Parsed: parsed,
	})
	if !errors.Is(err, sim.ErrNamespaceConflict) {
		t.Fatalf("controls conflict err = %v, want ErrNamespaceConflict", err)
	}
}

func TestBedrockFullModelVisibleFidelity(t *testing.T) {
	eng := sim.NewSimulator(nil)
	pol := providerprofile.PromptCachePolicy{
		Profile: "bedrock", Mode: providerprofile.PromptCacheExplicitBreakpoints,
		Lifetime: providerprofile.PromptCacheLifetime{
			Standing: providerprofile.CacheDuration(time.Hour),
			History:  providerprofile.CacheDuration(5 * time.Minute),
		},
	}
	prof := sim.ResolveProfile(pol, sim.GrammarBedrockConverse, "anthropic.claude-sonnet-4-20250514-v1:0",
		sim.WithTokenBounds(sim.TokenBounds{MinEligible: 1, Known: true}))
	counter := sim.NewProxyCounter()
	ns := sim.Namespace{RouteID: "bedrock", Model: prof.Model, WorkspaceScope: "ws-br-fidelity"}

	makeInput := func(schemaProp, toolArg, trJSON string) *bedrockruntime.ConverseInput {
		return &bedrockruntime.ConverseInput{
			ModelId: aws.String(prof.Model),
			ToolConfig: &brtypes.ToolConfiguration{
				Tools: []brtypes.Tool{
					&brtypes.ToolMemberToolSpec{Value: brtypes.ToolSpecification{
						Name:        aws.String("read_file"),
						Description: aws.String("Read a file"),
						InputSchema: &brtypes.ToolInputSchemaMemberJson{
							Value: document.NewLazyDocument(map[string]any{
								"type":       "object",
								"properties": map[string]any{schemaProp: map[string]any{"type": "string"}},
							}),
						},
					}},
				},
			},
			Messages: []brtypes.Message{
				{
					Role: brtypes.ConversationRoleAssistant,
					Content: []brtypes.ContentBlock{
						&brtypes.ContentBlockMemberToolUse{Value: brtypes.ToolUseBlock{
							ToolUseId: aws.String("tu-1"),
							Name:      aws.String("read_file"),
							Input:     document.NewLazyDocument(map[string]any{"path": toolArg}),
						}},
					},
				},
				{
					Role: brtypes.ConversationRoleUser,
					Content: []brtypes.ContentBlock{
						&brtypes.ContentBlockMemberToolResult{Value: brtypes.ToolResultBlock{
							ToolUseId: aws.String("tu-1"),
							Status:    brtypes.ToolResultStatusSuccess,
							Content: []brtypes.ToolResultContentBlock{
								&brtypes.ToolResultContentBlockMemberJson{Value: document.NewLazyDocument(map[string]any{"out": trJSON})},
							},
						}},
						&brtypes.ContentBlockMemberCachePoint{Value: brtypes.CachePointBlock{
							Type: brtypes.CachePointTypeDefault, Ttl: brtypes.CacheTTLFiveMinutes,
						}},
					},
				},
			},
		}
	}

	pBase, err := sim.ParseBedrockConverseInput(makeInput("pathA", "fileA.go", "valA"), prof, counter, sim.ParseOptions{})
	testutil.FailErr(t, "parse base", err)
	_, err = eng.Simulate(sim.SimRequest{Namespace: ns, Profile: prof, Counter: counter, Parsed: pBase})
	testutil.FailErr(t, "seed base", err)

	// Equal-length schema mutation must NOT produce a false prefix hit.
	pMutSchema, err := sim.ParseBedrockConverseInput(makeInput("pathB", "fileA.go", "valA"), prof, counter, sim.ParseOptions{})
	testutil.FailErr(t, "parse schema mut", err)
	rMutSchema, err := eng.Simulate(sim.SimRequest{Namespace: ns, Profile: prof, Counter: counter, Parsed: pMutSchema})
	testutil.FailErr(t, "sim schema mut", err)
	if rMutSchema.Bins.Read != 0 {
		t.Fatalf("schema mutation falsely read %d tokens", rMutSchema.Bins.Read)
	}

	// Equal-length toolUse.Input mutation (same ID/name) must NOT hit tool_use or tool_result.
	pMutArg, err := sim.ParseBedrockConverseInput(makeInput("pathA", "fileB.go", "valA"), prof, counter, sim.ParseOptions{})
	testutil.FailErr(t, "parse arg mut", err)
	rMutArg, err := eng.Simulate(sim.SimRequest{Namespace: ns, Profile: prof, Counter: counter, Parsed: pMutArg})
	testutil.FailErr(t, "sim arg mut", err)
	if rMutArg.Bins.Read != 0 {
		t.Fatalf("tool arg mutation falsely read %d tokens (expected 0; only full prefix was cached)", rMutArg.Bins.Read)
	}

	// Size growth in toolUse.Input must increase TotalTokens.
	pLarger, err := sim.ParseBedrockConverseInput(makeInput("pathA", strings.Repeat("long_arg_", 20), "valA"), prof, counter, sim.ParseOptions{})
	testutil.FailErr(t, "parse larger arg", err)
	if pLarger.TotalTokens <= pBase.TotalTokens {
		t.Fatalf("larger tool arg tokens=%d did not grow past base=%d", pLarger.TotalTokens, pBase.TotalTokens)
	}

	// Unsupported block type must return an explicit error.
	badInput := &bedrockruntime.ConverseInput{
		ModelId: aws.String(prof.Model),
		Messages: []brtypes.Message{{
			Role:    brtypes.ConversationRoleUser,
			Content: []brtypes.ContentBlock{&brtypes.UnknownUnionMember{Tag: "future_block"}},
		}},
	}
	if _, err := sim.ParseBedrockConverseInput(badInput, prof, counter, sim.ParseOptions{}); err == nil {
		t.Fatal("expected error for unsupported Bedrock content block, got nil")
	}
}

func TestOpenAISimultaneousContentAndToolCalls(t *testing.T) {
	eng := sim.NewSimulator(nil)
	pol := providerprofile.PromptCachePolicy{
		Profile: "openai", Mode: providerprofile.PromptCacheAutomaticPrefix, SessionKey: true,
	}
	prof := sim.ResolveProfile(pol, sim.GrammarOpenAIChat, "gpt-4.1",
		sim.WithTokenBounds(sim.TokenBounds{MinEligible: 1, Known: true}),
		sim.WithResidency(sim.ResidencyScenario{Name: "openai-sticky", ColdAfter: 10 * time.Minute}))
	counter := sim.NewProxyCounter()
	ns := sim.Namespace{RouteID: "openai", Model: "gpt-4.1", WorkspaceScope: "ws-oai-tc"}

	build := func(asstContent any, args string) []byte {
		raw, err := json.Marshal(map[string]any{
			"model": "gpt-4.1", "prompt_cache_key": "s1",
			"messages": []map[string]any{
				{"role": "system", "content": "standing system prompt"},
				{
					"role":    "assistant",
					"content": asstContent,
					"tool_calls": []map[string]any{{
						"id": "call_1", "type": "function",
						"function": map[string]any{"name": "read", "arguments": args},
					}},
				},
				{"role": "user", "content": "stable trailing user message"},
			},
		})
		testutil.FailErr(t, "marshal openai", err)
		return raw
	}

	// Non-empty content + tool_calls: changing only tool arguments must stop read before tool_call.
	p1, err := sim.ParseOpenAIRequest(build("Let me check that.", `{"path":"a.go"}`), nil, prof, counter, sim.ParseOptions{})
	testutil.FailErr(t, "parse p1", err)
	_, err = eng.Simulate(sim.SimRequest{Namespace: ns, Profile: prof, Counter: counter, Parsed: p1})
	testutil.FailErr(t, "seed p1", err)

	p2, err := sim.ParseOpenAIRequest(build("Let me check that.", `{"path":"b.go"}`), nil, prof, counter, sim.ParseOptions{})
	testutil.FailErr(t, "parse p2", err)
	r2, err := eng.Simulate(sim.SimRequest{Namespace: ns, Profile: prof, Counter: counter, Parsed: p2})
	testutil.FailErr(t, "sim p2", err)
	wantRead := p1.Positions[0].Tokens + p1.Positions[1].Tokens // system + assistant text, stops before tool_call!
	if r2.Bins.Read != wantRead || r2.Bins.Uncached != p2.TotalTokens-wantRead {
		t.Fatalf("p2 bins = %+v, want read=%d (stop before changed tool_call) uncached=%d", r2.Bins, wantRead, p2.TotalTokens-wantRead)
	}

	// Empty string "" content + tool_calls: tool_calls must still be counted and hashed.
	pEmpty1, err := sim.ParseOpenAIRequest(build("", `{"path":"a.go"}`), nil, prof, counter, sim.ParseOptions{})
	testutil.FailErr(t, "parse empty1", err)
	pEmpty2, err := sim.ParseOpenAIRequest(build("", `{"path":"a.go","extra":"`+strings.Repeat("x", 80)+`"}`), nil, prof, counter, sim.ParseOptions{})
	testutil.FailErr(t, "parse empty2", err)
	if pEmpty2.TotalTokens <= pEmpty1.TotalTokens {
		t.Fatalf("empty content + larger tool_call tokens=%d did not grow past %d", pEmpty2.TotalTokens, pEmpty1.TotalTokens)
	}
}

func TestResidencyMaxEligibleAndIntraPositionBlockReuse(t *testing.T) {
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
