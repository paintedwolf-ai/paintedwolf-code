package promptcachesim_test

import (
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/bedrockruntime"
	brtypes "github.com/aws/aws-sdk-go-v2/service/bedrockruntime/types"

	"github.com/lycaon/lycaon/internal/llm/providerprofile"
	"github.com/lycaon/lycaon/internal/pricing"
	"github.com/lycaon/lycaon/internal/testutil"
	sim "github.com/lycaon/lycaon/test/promptcachesim"
)

func syntheticTariff(t *testing.T) sim.PriceSchedule {
	t.Helper()
	sched, err := sim.SyntheticTariff("architecture-calibration", "0.05", "1.25", "2")
	testutil.FailErr(t, "synthetic tariff", err)
	return sched
}

func assertRatEqual(t *testing.T, label string, got *big.Rat, want string) {
	t.Helper()
	w, ok := new(big.Rat).SetString(want)
	if !ok {
		t.Fatalf("invalid want rational %q", want)
	}
	if got == nil || got.Cmp(w) != 0 {
		t.Fatalf("%s = %v, want %s", label, got, want)
	}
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

func TestDirectClaudeLookbackDistance19Vs20(t *testing.T) {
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

func TestDirectClaudeCollapsedToolRunsVsAlternatingBlocks(t *testing.T) {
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

func TestArchitectureCalibrationTariffAndRefresh(t *testing.T) {
	// Architecture.md calibration:
	// Tariff: 1 base unit/uncached, 0.05 read, 1.25 5m-write, 2 1h-write.
	// Standing = 20,000 (1h), History = 100,000 (5m).
	// Warm resume = 6,000.
	// History expired (standing warm) = 126,000.
	// Two confirmed refresh hits + warm resume = 18,000 (saves 108,000).
	// Cold refresh miss pays actual writes (126,000 when history expired; 165,000 when both expired).
	// 300 calls x 10,000 uncached tail = 3,000,000 incremental uncached units.
	tokenMap := map[string]int{
		"STANDING": 20000,
		"HISTORY":  100000,
		"TAIL":     10000,
	}
	counter := sim.NewFixtureCounter("fixture:arch-cal", func(s string) int { return tokenMap[s] })
	prof := anthropicProfile()
	prof.PriceSchedule = syntheticTariff(t)
	ns := sim.Namespace{RouteID: "anthropic", Model: prof.Model, WorkspaceScope: "ws-cal"}

	buildPrefix := func(withTail bool) *sim.ParsedRequest {
		sys := []map[string]any{
			{"type": "text", "text": "STANDING", "cache_control": map[string]any{"type": "ephemeral", "ttl": "1h"}},
		}
		msgs := []map[string]any{
			{"role": "user", "content": []map[string]any{
				{"type": "text", "text": "HISTORY", "cache_control": map[string]any{"type": "ephemeral", "ttl": "5m"}},
			}},
		}
		if withTail {
			msgs = append(msgs, map[string]any{
				"role":    "assistant",
				"content": []map[string]any{{"type": "text", "text": "TAIL"}},
			})
		}
		parsed, err := sim.ParseAnthropicRequest(buildAnthropicJSON(t, prof.Model, sys, msgs), prof, counter, sim.ParseOptions{HasVolatileTail: withTail})
		testutil.FailErr(t, "parse arch calibration prefix", err)
		return parsed
	}

	// 1. Seed cold write -> W[1h]=20k, W[5m]=100k -> cost = 2*20000 + 1.25*100000 = 165,000.
	t0 := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	clock := sim.NewFakeClock(t0)
	eng := sim.NewSimulator(clock)
	seedRes, err := eng.Simulate(sim.SimRequest{Namespace: ns, Profile: prof, Counter: counter, Parsed: buildPrefix(false)})
	testutil.FailErr(t, "seed cold", err)
	assertRatEqual(t, "cold seed cost", seedRes.Cost.BaseEquivalent, "165000")

	// 2. Warm resume at t0 + 4m59s999999999ns (just before 5m expiry) -> 6,000 units.
	clock.Set(t0.Add(5*time.Minute - time.Nanosecond))
	warmRes, err := eng.Simulate(sim.SimRequest{Namespace: ns, Profile: prof, Counter: counter, Parsed: buildPrefix(false)})
	testutil.FailErr(t, "warm resume", err)
	if warmRes.Bins.Read != 120000 || warmRes.Bins.TotalWrites() != 0 {
		t.Fatalf("warm bins = %+v, want read=120000 writes=0", warmRes.Bins)
	}
	assertRatEqual(t, "warm resume cost", warmRes.Cost.BaseEquivalent, "6000")

	// 3. Exact TTL boundary: history renewed at t0+5m-1ns, so expires at t0+10m-1ns.
	// Jump to exact expiry -> history expired, standing (1h) still warm -> 126,000 units.
	clock.Set(t0.Add(10*time.Minute - time.Nanosecond))
	expRes, err := eng.Simulate(sim.SimRequest{Namespace: ns, Profile: prof, Counter: counter, Parsed: buildPrefix(false)})
	testutil.FailErr(t, "expired history resume", err)
	if expRes.Bins.Read != 20000 || expRes.Bins.WriteByTTL[5*time.Minute] != 100000 {
		t.Fatalf("expired history bins = %+v, want read=20000 write[5m]=100000", expRes.Bins)
	}
	assertRatEqual(t, "expired history resume cost", expRes.Cost.BaseEquivalent, "126000")

	// 4. Two confirmed refresh hits + warm resume across a 12-minute park -> 18,000 units (saves 108,000).
	clock2 := sim.NewFakeClock(t0)
	eng2 := sim.NewSimulator(clock2)
	_, err = eng2.Simulate(sim.SimRequest{Namespace: ns, Profile: prof, Counter: counter, Parsed: buildPrefix(false)})
	testutil.FailErr(t, "seed eng2", err)

	clock2.Advance(4 * time.Minute)
	ref1, err := eng2.Simulate(sim.SimRequest{Namespace: ns, Profile: prof, Counter: counter, Parsed: buildPrefix(false), IsRefresh: true})
	testutil.FailErr(t, "refresh 1", err)
	clock2.Advance(4 * time.Minute)
	ref2, err := eng2.Simulate(sim.SimRequest{Namespace: ns, Profile: prof, Counter: counter, Parsed: buildPrefix(false), IsRefresh: true})
	testutil.FailErr(t, "refresh 2", err)
	clock2.Advance(4 * time.Minute)
	resume, err := eng2.Simulate(sim.SimRequest{Namespace: ns, Profile: prof, Counter: counter, Parsed: buildPrefix(false)})
	testutil.FailErr(t, "warm resume after 2 refreshes", err)

	totalRefreshPath := sim.SumCosts(ref1.Cost, ref2.Cost, resume.Cost)
	assertRatEqual(t, "2 refreshes + warm resume", totalRefreshPath.BaseEquivalent, "18000")
	savings := new(big.Rat).Sub(expRes.Cost.BaseEquivalent, totalRefreshPath.BaseEquivalent)
	assertRatEqual(t, "refresh savings", savings, "108000")

	// 5. Cold zero-output refresh miss after forced eviction pays full write cost (165,000).
	eng2.Evict(ns)
	coldRef, err := eng2.Simulate(sim.SimRequest{Namespace: ns, Profile: prof, Counter: counter, Parsed: buildPrefix(false), IsRefresh: true})
	testutil.FailErr(t, "cold refresh miss", err)
	assertRatEqual(t, "cold refresh miss cost", coldRef.Cost.BaseEquivalent, "165000")

	// 6. 300 calls with 10,000 fresh uncached tail tokens -> 3,000,000 incremental uncached units.
	uncachedTotal := 0
	for i := 0; i < 300; i++ {
		r, err := eng2.Simulate(sim.SimRequest{Namespace: ns, Profile: prof, Counter: counter, Parsed: buildPrefix(true)})
		testutil.FailErr(t, "tail call", err)
		if r.Bins.Read != 120000 || r.Bins.Uncached != 10000 {
			t.Fatalf("call %d bins = %+v, want read=120000 uncached=10000", i, r.Bins)
		}
		uncachedTotal += r.Bins.Uncached
	}
	if uncachedTotal != 3000000 {
		t.Fatalf("300x10k uncached total = %d, want 3000000", uncachedTotal)
	}
}

func TestOverlappingUnpublishedWritesAndNamespaceIsolation(t *testing.T) {
	t0 := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	clock := sim.NewFakeClock(t0)
	eng := sim.NewSimulator(clock)
	prof := anthropicProfile()
	prof.PriceSchedule = syntheticTariff(t)
	counter := fixedCounter(2000)

	sys := []map[string]any{
		{"type": "text", "text": "shared-standing", "cache_control": map[string]any{"type": "ephemeral", "ttl": "5m"}},
	}
	parsed, err := sim.ParseAnthropicRequest(buildAnthropicJSON(t, prof.Model, sys, nil), prof, counter, sim.ParseOptions{})
	testutil.FailErr(t, "parse overlap", err)

	nsA := sim.Namespace{RouteID: "anthropic", Model: prof.Model, WorkspaceScope: "ws-A"}
	// Call A starts at t0, publishes at t0+2s.
	_, err = eng.Simulate(sim.SimRequest{
		Namespace: nsA, Profile: prof, Counter: counter, Parsed: parsed,
		Timing: sim.RequestTiming{Start: t0, Publish: t0.Add(2 * time.Second), Complete: t0.Add(3 * time.Second)},
	})
	testutil.FailErr(t, "call A", err)

	// Call B starts at t0+1s (before A publishes) -> MUST MISS with CauseUnpublished.
	resB, err := eng.Simulate(sim.SimRequest{
		Namespace: nsA, Profile: prof, Counter: counter, Parsed: parsed,
		Timing: sim.RequestTiming{Start: t0.Add(time.Second), Publish: t0.Add(4 * time.Second)},
	})
	testutil.FailErr(t, "call B overlap", err)
	if resB.Bins.Read != 0 || resB.Intervals[0].PrimaryCause != sim.CauseUnpublished {
		t.Fatalf("overlap call B bins=%+v intervals=%+v, want read=0 CauseUnpublished", resB.Bins, resB.Intervals)
	}

	// Call C starts at t0+2s (exact publish time of A) -> HIT!
	resC, err := eng.Simulate(sim.SimRequest{
		Namespace: nsA, Profile: prof, Counter: counter, Parsed: parsed,
		Timing: sim.RequestTiming{Start: t0.Add(2 * time.Second), Publish: t0.Add(3 * time.Second)},
	})
	testutil.FailErr(t, "call C after publish", err)
	if resC.Bins.Read != 2000 {
		t.Fatalf("call C bins = %+v, want read=2000", resC.Bins)
	}

	// Distinct workspace, model, and controls must NOT hit ws-A's cache.
	parsedOpus, err := sim.ParseAnthropicRequest(buildAnthropicJSON(t, "claude-opus-4-5", sys, nil), prof, counter, sim.ParseOptions{})
	testutil.FailErr(t, "parse opus", err)
	rawTemp, err := json.Marshal(map[string]any{"model": prof.Model, "system": sys, "temperature": 0.5})
	testutil.FailErr(t, "marshal diff temp", err)
	parsedDiffCtrl, err := sim.ParseAnthropicRequest(rawTemp, prof, counter, sim.ParseOptions{})
	testutil.FailErr(t, "parse diff controls", err)

	distinctCases := []struct {
		ns     sim.Namespace
		parsed *sim.ParsedRequest
	}{
		{sim.Namespace{RouteID: "anthropic", Model: prof.Model, WorkspaceScope: "ws-B"}, parsed},
		{sim.Namespace{RouteID: "anthropic", Model: "claude-opus-4-5", WorkspaceScope: "ws-A"}, parsedOpus},
		{sim.Namespace{RouteID: "anthropic", Model: prof.Model, WorkspaceScope: "ws-A"}, parsedDiffCtrl},
	}
	for i, tc := range distinctCases {
		r, err := eng.Simulate(sim.SimRequest{
			Namespace: tc.ns, Profile: prof, Counter: counter, Parsed: tc.parsed,
			Timing: sim.RequestTiming{Start: t0.Add(3 * time.Second)},
		})
		testutil.FailErr(t, fmt.Sprintf("distinct ns %d", i), err)
		if r.Bins.Read != 0 {
			t.Fatalf("distinct ns %d collided with ws-A: bins=%+v", i, r.Bins)
		}
	}
}

func TestBedrockNovaNoLookbackAndBounds(t *testing.T) {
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

func TestAutomaticPrefixLocalKVAndUnpricedReporting(t *testing.T) {
	t0 := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	clock := sim.NewFakeClock(t0)
	eng := sim.NewSimulator(clock)
	counter := fixedCounter(1024)

	// 1. Automatic prefix without ResidencyScenario never invents hits and reports Unpriced.
	fwPolicy := providerprofile.PromptCachePolicy{
		Profile:        "fireworks",
		Mode:           providerprofile.PromptCacheAutomaticPrefix,
		SessionKey:     true,
		AffinityHeader: "x-session-affinity",
		ColdAfter:      providerprofile.CacheDuration(6 * time.Minute),
	}
	profNoRes := sim.ResolveProfile(fwPolicy, sim.GrammarOpenAIChat, "accounts/fireworks/models/qwen3")
	body := `{"model":"accounts/fireworks/models/qwen3","prompt_cache_key":"s1","messages":[{"role":"system","content":"sys"},{"role":"user","content":"u1"}]}`
	hdr := http.Header{"X-Session-Affinity": []string{"s1"}}
	pFW, err := sim.ParseOpenAIRequest([]byte(body), hdr, profNoRes, counter, sim.ParseOptions{})
	testutil.FailErr(t, "parse fireworks", err)
	nsFW := sim.Namespace{RouteID: "fireworks", Model: profNoRes.Model, ReplicaID: "rep-1"}

	rNoRes, err := eng.Simulate(sim.SimRequest{Namespace: nsFW, Profile: profNoRes, Counter: counter, Parsed: pFW})
	testutil.FailErr(t, "sim unmodeled residency", err)
	if rNoRes.ResidencyAssumption != "unspecified" || rNoRes.Bins.Read != 0 || !rNoRes.Cost.Unpriced {
		t.Fatalf("unmodeled residency = %+v, want unspecified/read=0/unpriced", rNoRes)
	}

	// 2. Named sticky-affinity residency scenario on Fireworks hits with header, misses without header.
	profFW := sim.ResolveProfile(fwPolicy, sim.GrammarOpenAIChat, "accounts/fireworks/models/qwen3",
		sim.WithResidency(sim.ResidencyScenario{
			Name:           "fireworks-sticky-6m",
			AffinityMode:   "header:x-session-affinity",
			ColdAfter:      6 * time.Minute,
			StickyAffinity: true,
		}))
	_, err = eng.Simulate(sim.SimRequest{Namespace: nsFW, Profile: profFW, Counter: counter, Parsed: pFW})
	testutil.FailErr(t, "seed fireworks sticky", err)
	rHit, err := eng.Simulate(sim.SimRequest{Namespace: nsFW, Profile: profFW, Counter: counter, Parsed: pFW})
	testutil.FailErr(t, "hit fireworks sticky", err)
	if rHit.Bins.Read != 2048 || rHit.ResidencyAssumption != "fireworks-sticky-6m" {
		t.Fatalf("fireworks sticky hit = %+v, want read=2048", rHit)
	}
	pNoHdr, err := sim.ParseOpenAIRequest([]byte(body), nil, profFW, counter, sim.ParseOptions{})
	testutil.FailErr(t, "parse fireworks without header", err)
	rAffMiss, err := eng.Simulate(sim.SimRequest{Namespace: nsFW, Profile: profFW, Counter: counter, Parsed: pNoHdr})
	testutil.FailErr(t, "fireworks affinity miss", err)
	if rAffMiss.Bins.Read != 0 || rAffMiss.Intervals[0].PrimaryCause != sim.CauseAffinityMiss {
		t.Fatalf("fireworks affinity miss = %+v, want read=0 CauseAffinityMiss", rAffMiss)
	}

	// 3. Local KV (Ollama) residency + replica eviction + interleaved agents.
	ollamaPolicy := providerprofile.PromptCachePolicy{
		Profile:   "ollama",
		Mode:      providerprofile.PromptCacheLocalKV,
		KeepAlive: "24h",
		Residency: providerprofile.PromptCacheResidencyOllama,
	}
	profOllama := sim.ResolveProfile(ollamaPolicy, sim.GrammarOllamaChat, "qwen3:32b",
		sim.WithResidency(sim.ResidencyScenario{Name: "ollama-resident-kv"}))
	nsAgent1 := sim.Namespace{RouteID: "ollama", Model: "qwen3:32b", WorkspaceScope: "agent-1", ReplicaID: "ollama-1"}
	nsAgent2 := sim.Namespace{RouteID: "ollama", Model: "qwen3:32b", WorkspaceScope: "agent-2", ReplicaID: "ollama-1"}
	ollamaBody := `{"model":"qwen3:32b","messages":[{"role":"system","content":"standing"},{"role":"user","content":"hello"}]}`
	pLocal, err := sim.ParseOpenAIRequest([]byte(ollamaBody), nil, profOllama, counter, sim.ParseOptions{})
	testutil.FailErr(t, "parse ollama", err)

	_, err = eng.Simulate(sim.SimRequest{Namespace: nsAgent1, Profile: profOllama, Counter: counter, Parsed: pLocal})
	testutil.FailErr(t, "agent1 seed", err)
	rA2, err := eng.Simulate(sim.SimRequest{Namespace: nsAgent2, Profile: profOllama, Counter: counter, Parsed: pLocal})
	testutil.FailErr(t, "agent2 interleaved", err)
	if rA2.Bins.Read != 0 {
		t.Fatalf("interleaved agent2 hit agent1 cache: %+v", rA2.Bins)
	}
	eng.EvictReplica("ollama-1")
	rAfterEvict, err := eng.Simulate(sim.SimRequest{Namespace: nsAgent1, Profile: profOllama, Counter: counter, Parsed: pLocal})
	testutil.FailErr(t, "agent1 after replica eviction", err)
	if rAfterEvict.Bins.Read != 0 || rAfterEvict.Intervals[0].PrimaryCause != sim.CauseEvicted {
		t.Fatalf("after replica eviction = %+v, want read=0 CauseEvicted", rAfterEvict)
	}

	// 4. Sourced pricing.Rate USD exact calculation and SumCosts refuses unpriced mixing.
	inRate, readRate, w5mRate, w1hRate := 0.003, 0.0003, 0.00375, 0.006
	rate := pricing.Rate{
		InputPer1K:        &inRate,
		CacheReadPer1K:    &readRate,
		CacheWritePer1K:   &w5mRate,
		CacheWrite1HPer1K: &w1hRate,
		Currency:          "USD",
	}
	sched := sim.PriceScheduleFromRate("claude-sonnet-4", rate, 10000)
	cost, err := sim.ComputeCost(sim.BillingBins{
		TotalInput: 10000,
		Read:       4000,
		WriteByTTL: map[time.Duration]int{5 * time.Minute: 4000, time.Hour: 1000},
		Uncached:   1000,
	}, sched)
	testutil.FailErr(t, "compute sourced USD cost", err)
	// BaseEquivalent = 1000 + 0.1*4000 + 1.25*4000 + 2*1000 = 1000 + 400 + 5000 + 2000 = 8400
	// USD = 8400 * 0.003 / 1000 = 0.0252
	assertRatEqual(t, "sourced BaseEquivalent", cost.BaseEquivalent, "8400")
	assertRatEqual(t, "sourced USD", cost.USD, "0.0252")

	mixed := sim.SumCosts(cost, rNoRes.Cost)
	if !mixed.Unpriced {
		t.Fatalf("SumCosts with unpriced component must be Unpriced: %+v", mixed)
	}

	// 5. Blocking wire violation rejects simulation with ErrWireViolation.
	badAnthropic := `{"model":"claude-sonnet-4-5","messages":[{"role":"assistant","content":[{"type":"thinking","thinking":"x","signature":"s","cache_control":{"type":"ephemeral","ttl":"5m"}}]}]}`
	pBad, err := sim.ParseAnthropicRequest([]byte(badAnthropic), anthropicProfile(), counter, sim.ParseOptions{})
	testutil.FailErr(t, "parse blocking violation", err)
	resBad, err := eng.Simulate(sim.SimRequest{Namespace: sim.Namespace{RouteID: "anthropic", Model: "claude-sonnet-4-5"}, Profile: anthropicProfile(), Counter: counter, Parsed: pBad})
	if !errors.Is(err, sim.ErrWireViolation) || resBad == nil || !resBad.Rejected {
		t.Fatalf("expected ErrWireViolation + Rejected, got err=%v res=%+v", err, resBad)
	}
}
