package promptcachesim_test

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/llm/modelinfo"
	"github.com/lycaon/lycaon/internal/llm/providerprofile"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
	sim "github.com/lycaon/lycaon/test/promptcachesim"
)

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
				if parsed.TopLevelMarker != nil {
					t.Fatalf("request-level cache marker for %s/%s: %+v", entry.ID, mc.model, parsed.TopLevelMarker)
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
		standing, history := assertStandingAndHistoryMarkerPositions(t, prof, parsed, markerSlots(eff))
		if prof.TTL.BareCheckpointOnly {
			for _, m := range parsed.Markers {
				if m.ExplicitTTL || m.TTL != 5*time.Minute {
					t.Fatalf("fixed-lifetime marker = %+v, want omitted TTL with 5m fixed lifetime", m)
				}
			}
			break
		}
		if standing.TTL != eff.Lifetime.Standing.Duration() || history.TTL != eff.Lifetime.History.Duration() {
			t.Fatalf("marker TTLs = [%s, %s], want [%s, %s]",
				standing.TTL, history.TTL, eff.Lifetime.Standing.Duration(), eff.Lifetime.History.Duration())
		}
		for _, m := range parsed.Markers {
			if m.TTL != eff.Lifetime.Standing.Duration() && m.TTL != eff.Lifetime.History.Duration() {
				t.Fatalf("marker %+v carries a lifetime the policy does not declare", m)
			}
		}
	case expectAutoMarker:
		assertStandingAndHistoryMarkerPositions(t, prof, parsed, markerSlots(eff))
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
		if len(parsed.Markers) != 0 {
			t.Fatalf("marker-free route emitted markers=%+v", parsed.Markers)
		}
	}
}

// markerSlots is the most markers a route may place: the standing and
// history checkpoints, or the bridge's declared slots where an explicit
// route fills spare slots with stable prefixes.
func markerSlots(eff providerprofile.PromptCachePolicy) int {
	if eff.Mode == providerprofile.PromptCacheExplicitBreakpoints && eff.Bridge.Declared() {
		return eff.Bridge.MaxSlots
	}
	return 2
}

// assertStandingAndHistoryMarkerPositions independently verifies exact marker
// positions from standardParityRequest's structure (1 tool, 1 standing system
// block, 3 history message blocks ending in tool_result, 1 trailing user turn)
// without relying on RawText or rendered prompt wording, and checks eligibility
// bounds under the declared counter. Markers beyond the standing and history
// checkpoints must fit the route's slots and mark a prefix the history
// checkpoint already covers.
func assertStandingAndHistoryMarkerPositions(t *testing.T, prof sim.ResolvedProfile, parsed *sim.ParsedRequest, slots int) (standing, history sim.WireMarker) {
	t.Helper()
	standingIdx := -1
	for i, pos := range parsed.Positions {
		if pos.Section == sim.LocationSystem {
			standingIdx = i
		}
	}
	if standingIdx < 0 {
		t.Fatalf("missing LocationSystem position in %+v", parsed.Positions)
	}
	// In standardParityRequest, the history checkpoint is on the tool result
	// immediately preceding the single trailing user turn (penultimate position).
	if len(parsed.Positions) < standingIdx+3 {
		t.Fatalf("too few wire positions (%d) after standing=%d: %+v", len(parsed.Positions), standingIdx, parsed.Positions)
	}
	historyIdx := len(parsed.Positions) - 2
	if len(parsed.Markers) < 2 || len(parsed.Markers) > slots {
		t.Fatalf("markers = %+v, want the standing and history checkpoints within %d slots", parsed.Markers, slots)
	}
	found := 0
	for _, m := range parsed.Markers {
		switch {
		case m.PositionIndex == standingIdx:
			standing, found = m, found|1
		case m.PositionIndex == historyIdx:
			history, found = m, found|2
		case m.PositionIndex > historyIdx:
			t.Fatalf("marker %+v follows the history checkpoint at position %d", m, historyIdx)
		}
	}
	if found != 3 {
		t.Fatalf("markers %+v miss the standing position %d (%+v) or the history position %d (%+v)",
			parsed.Markers, standingIdx, parsed.Positions[standingIdx], historyIdx, parsed.Positions[historyIdx])
	}
	histPos := parsed.Positions[historyIdx]
	if histPos.Section != sim.LocationMessages {
		t.Fatalf("history marker position %d has section %q, want LocationMessages", historyIdx, histPos.Section)
	}
	if (prof.Grammar == sim.GrammarAnthropicMessages || prof.Grammar == sim.GrammarBedrockConverse) && histPos.BlockType != "tool_result" {
		t.Fatalf("%s history marker landed on block type %q (pos %d), want tool_result", prof.Grammar, histPos.BlockType, historyIdx)
	}
	prefixTokens := func(through int) int {
		sum := 0
		for i := 0; i <= through; i++ {
			sum += parsed.Positions[i].Tokens
		}
		return sum
	}
	standingToks := prefixTokens(standingIdx)
	historyToks := prefixTokens(historyIdx)
	if prof.Bounds.Known && prof.Bounds.MinEligible > 0 {
		if standingToks < prof.Bounds.MinEligible {
			t.Fatalf("standing prefix %d tokens below MinEligible %d for %s", standingToks, prof.Bounds.MinEligible, prof.Model)
		}
		if historyToks < prof.Bounds.MinEligible {
			t.Fatalf("history prefix %d tokens below MinEligible %d for %s", historyToks, prof.Bounds.MinEligible, prof.Model)
		}
		if prof.Bounds.MaxEligible > 0 && historyToks > prof.Bounds.MaxEligible {
			t.Fatalf("history prefix %d tokens exceeds MaxEligible %d for %s", historyToks, prof.Bounds.MaxEligible, prof.Model)
		}
		for _, m := range parsed.Markers {
			if n := prefixTokens(m.PositionIndex); n < prof.Bounds.MinEligible {
				t.Fatalf("marker %+v marks a %d-token prefix below MinEligible %d for %s", m, n, prof.Bounds.MinEligible, prof.Model)
			}
		}
	}
	return standing, history
}

func TestAdapterSlotLimitsAndBedrockHTTPSerialization(t *testing.T) {
	cat := loadShippedCatalog(t)

	manyBreakpoints := modelcall.CompletionRequest{
		Tools: parityTools(),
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
		if len(parsed.Violations) != 0 || len(parsed.Markers) != sim.AnthropicMaxSlots {
			t.Fatalf("markers=%d violations=%+v, want %d markers and 0 violations", len(parsed.Markers), parsed.Violations, sim.AnthropicMaxSlots)
		}
	})

	t.Run("bedrock caps Claude and Nova checkpoints at 4", func(t *testing.T) {
		pol := cat.Profiles["bedrock"]
		pol.Profile = "bedrock"
		for _, model := range []string{"anthropic.claude-sonnet-4-20250514-v1:0", "amazon.nova-2-lite-v1:0"} {
			req := manyBreakpoints
			req.Model = model
			parsed, _, _ := parseCatalogAdapterRequest(t, "bedrock", "bedrock", pol, modelCase{model: model}, req)
			if len(parsed.Violations) != 0 || len(parsed.Markers) != sim.BedrockMaxCheckpoints {
				t.Fatalf("%s markers=%d violations=%+v, want %d markers and 0 violations", model, len(parsed.Markers), parsed.Violations, sim.BedrockMaxCheckpoints)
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
			if len(parsed.Violations) != 0 || len(parsed.Markers) != sim.OpenAIMaxBreakpoints {
				t.Fatalf("%s/%s markers=%d violations=%+v, want %d markers and 0 violations", tc.kind, tc.model, len(parsed.Markers), parsed.Violations, sim.OpenAIMaxBreakpoints)
			}
		}
	})

	t.Run("Bedrock SDK HTTP JSON preserves Nova bare cachePoint, Claude TTLs, tool inputSchema, and Nova 20000 cap", func(t *testing.T) {
		pol := cat.Profiles["bedrock"]
		pol.Profile = "bedrock"
		bigCounter := fixedCounter(25000)
		clock := sim.NewFakeClock(time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC))
		s := sim.NewSimulator(clock)

		novaProf := sim.ResolveProfile(pol, sim.GrammarBedrockConverse, "amazon.nova-2-lite-v1:0")
		novaReq := standardParityRequest("amazon.nova-2-lite-v1:0", "sess-nova-cap")
		novaRaw := captureBedrockHTTPWire(t, "bedrock", pol, modelCase{model: novaReq.Model}, novaReq)
		if strings.Contains(string(novaRaw), `"ttl"`) {
			t.Fatalf("Nova SDK wire JSON must omit ttl: %s", novaRaw)
		}
		if !strings.Contains(string(novaRaw), `"inputSchema"`) || !strings.Contains(string(novaRaw), `"Relative file path"`) {
			t.Fatalf("Nova SDK wire JSON lost full tool inputSchema: %s", novaRaw)
		}
		novaParsed, err := sim.ParseBedrockConverseJSON(novaRaw, novaProf, bigCounter, sim.ParseOptions{})
		testutil.FailErr(t, "parse oversized nova", err)
		res, err := s.Simulate(sim.SimRequest{Profile: novaProf, Namespace: sim.Namespace{RouteID: "bedrock", Model: "amazon.nova-2-lite-v1:0"}, Parsed: novaParsed})
		testutil.FailErr(t, "simulate oversized nova", err)
		if res.Bins.TotalWrites() != 0 {
			t.Fatalf("nova wrote %d tokens above 20000 cap, want 0", res.Bins.TotalWrites())
		}

		claudeProf := sim.ResolveProfile(pol, sim.GrammarBedrockConverse, "anthropic.claude-sonnet-4-20250514-v1:0")
		claudeReq := standardParityRequest("anthropic.claude-sonnet-4-20250514-v1:0", "sess-claude-cap")
		claudeRaw := captureBedrockHTTPWire(t, "bedrock", pol, modelCase{model: claudeReq.Model}, claudeReq)
		if !strings.Contains(string(claudeRaw), `"ttl":"1h"`) || !strings.Contains(string(claudeRaw), `"ttl":"5m"`) {
			t.Fatalf("Bedrock Claude 4 SDK wire JSON must spell 1h and 5m ttls: %s", claudeRaw)
		}
		if !strings.Contains(string(claudeRaw), `"inputSchema"`) || !strings.Contains(string(claudeRaw), `"Relative file path"`) {
			t.Fatalf("Bedrock Claude 4 SDK wire JSON lost full tool inputSchema: %s", claudeRaw)
		}
		claudeParsed, err := sim.ParseBedrockConverseJSON(claudeRaw, claudeProf, bigCounter, sim.ParseOptions{})
		testutil.FailErr(t, "parse large claude", err)
		resC, err := s.Simulate(sim.SimRequest{Profile: claudeProf, Namespace: sim.Namespace{RouteID: "bedrock", Model: "anthropic.claude-sonnet-4-20250514-v1:0"}, Parsed: claudeParsed})
		testutil.FailErr(t, "simulate large claude", err)
		if resC.Bins.TotalWrites() == 0 {
			t.Fatalf("claude inferred an upper token cap; writes=0, want >0 (intervals=%+v)", resC.Intervals)
		}
	})
}
