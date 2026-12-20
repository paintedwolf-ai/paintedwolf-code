package anthropic

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/llm/modelinfo"
	"github.com/lycaon/lycaon/internal/llm/providerprofile"
	"github.com/lycaon/lycaon/internal/llm/providerwire"
	"github.com/lycaon/lycaon/internal/messageview"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
)

// testPolicy is the shipped anthropic profile: a long-lived standing prefix
// ahead of short-lived history, with Claude's lookup window.
var testPolicy = providerprofile.PromptCachePolicy{
	Profile: "anthropic", Mode: providerprofile.PromptCacheExplicitBreakpoints,
	Lifetime: providerprofile.PromptCacheLifetime{
		Standing: providerprofile.CacheDuration(time.Hour), History: providerprofile.CacheDuration(5 * time.Minute),
	},
	Bridge: providerprofile.PromptCacheBridge{
		MaxSlots: 4, Lookback: 20, CollapseToolRuns: true,
		MinPrefixTokens: providerprofile.PrefixMinimum{Tokens: 2048},
	},
}

func cachingProvider(models ...modelinfo.Entry) *Provider {
	return New("anthropic", "https://api.anthropic.com/v1", "k", models).WithPromptCache(testPolicy)
}

func TestAnthropicMarksEachTierWithItsLifetime(t *testing.T) {
	p := cachingProvider(modelinfo.Entry{ID: "claude-sonnet-5"})
	req := modelcall.CompletionRequest{
		Model: "claude-sonnet-5",
		Messages: []api.Message{
			{Role: api.MessageRoleSystem, Content: "stable", PromptCacheBreakpoint: api.PromptCacheTierStanding},
			{Role: api.MessageRoleUser, Content: "go"},
			{Role: api.MessageRoleAssistant, ToolCalls: []api.ToolCall{{ID: "call-1", Name: "read", Args: map[string]any{"path": "a"}}}},
			{Role: api.MessageRoleTool, Content: "result", ToolResult: &api.ToolResult{ToolCallID: "call-1", Tool: "read"}, PromptCacheBreakpoint: api.PromptCacheTierHistory},
			{Role: api.MessageRoleSystem, Content: "volatile board"},
		},
	}
	built := p.Prepare(req, false)
	if len(built.System) != 1 || built.System[0].CacheControl == nil || built.System[0].CacheControl.TTL != "1h" {
		t.Fatalf("standing marker = %+v, want 1h on the system block", built.System)
	}
	var marked []ContentBlock
	for _, msg := range built.Messages {
		for _, block := range msg.Content {
			if block.CacheControl != nil {
				marked = append(marked, block)
			}
		}
	}
	if len(marked) != 1 || marked[0].Type != "tool_result" || marked[0].CacheControl.TTL != "5m" {
		t.Fatalf("history marker = %+v, want 5m on the tool result", marked)
	}
}

func TestAnthropicSendsNoCacheControlWithoutAPolicy(t *testing.T) {
	p := New("anthropic", "https://api.anthropic.com/v1", "k", nil)
	req := modelcall.CompletionRequest{
		Model:    "claude-sonnet-5",
		Messages: []api.Message{{Role: api.MessageRoleSystem, Content: "stable", PromptCacheBreakpoint: api.PromptCacheTierStanding}},
	}
	body, _ := json.Marshal(p.Prepare(req, false))
	if strings.Contains(string(body), "cache_control") {
		t.Fatalf("an unattached driver must not emit cache_control: %s", body)
	}
}

// A breakpoint on the final message still lands after the loop.
func TestAnthropicCacheControlOnLastMessageBreakpoint(t *testing.T) {
	system, out := ProjectMessagesWith(nil, []api.Message{
		{Role: api.MessageRoleSystem, Content: "stable"},
		{Role: api.MessageRoleUser, Content: "go"},
	}, []providerwire.PromptCacheBreakpoint{{Index: 1, Tier: api.PromptCacheTierHistory, Lifetime: 5 * time.Minute}}, false, "", "anthropic", "claude-sonnet-5")
	if system[0].CacheControl != nil {
		t.Fatal("system block must not carry the breakpoint")
	}
	last := out[len(out)-1].Content
	if control := last[len(last)-1].CacheControl; control == nil || control.TTL != "5m" {
		t.Fatalf("last user block cache_control = %+v", control)
	}
}

// Only the boundaries nearest the tail survive the transport's 4-slot explicit limit.
func TestAnthropicMarksEveryBoundaryUpToTheLimit(t *testing.T) {
	bp := func(i int) providerwire.PromptCacheBreakpoint {
		return providerwire.PromptCacheBreakpoint{Index: i, Tier: api.PromptCacheTierHistory}
	}
	msgs := []api.Message{
		{Role: api.MessageRoleSystem, Content: "core"},
		{Role: api.MessageRoleSystem, Content: "prefix"},
		{Role: api.MessageRoleUser, Content: "one"},
		{Role: api.MessageRoleAssistant, Content: "a"},
		{Role: api.MessageRoleUser, Content: "two"},
		{Role: api.MessageRoleAssistant, Content: "b"},
		{Role: api.MessageRoleUser, Content: "three"},
		{Role: api.MessageRoleAssistant, Content: "c"},
		{Role: api.MessageRoleUser, Content: "four"},
		{Role: api.MessageRoleSystem, Content: "volatile"},
	}
	all := []providerwire.PromptCacheBreakpoint{bp(1), bp(2), bp(4), bp(6), bp(8)}
	system, out := ProjectMessagesWith(nil, msgs, providerwire.TrailingPromptCacheBreakpoints(all, providerwire.AnthropicExplicitBreakpointLimit), false, "", "anthropic", "claude-sonnet-5")
	if system[1].CacheControl != nil {
		t.Fatal("the fifth overflowing prefix marker must yield to the four trailing history markers")
	}
	var marked []string
	for _, m := range out {
		for _, b := range m.Content {
			if b.CacheControl != nil {
				marked = append(marked, b.Text)
			}
		}
	}
	if len(marked) != 4 || marked[0] != "one" || marked[1] != "two" || marked[2] != "three" || marked[3] != "four" {
		t.Fatalf("marked = %v, want the four retained history boundaries", marked)
	}
}

// Thinking blocks cannot carry cache_control; the marker walks back past them.
func TestMarkLastCacheableBlockSkipsThinking(t *testing.T) {
	control := &anthropicCacheControl{Type: "ephemeral", TTL: "5m"}
	blocks := []ContentBlock{
		{Type: "text", Text: "answer"},
		{Type: "thinking", Thinking: "reasoning", Signature: "sig"},
		{Type: "redacted_thinking", Data: "opaque"},
	}
	if !markLastCacheableBlock(blocks, control) {
		t.Fatal("expected a cacheable block")
	}
	if blocks[0].CacheControl == nil || blocks[1].CacheControl != nil || blocks[2].CacheControl != nil {
		t.Fatalf("cache_control placement wrong: %+v", blocks)
	}
	if markLastCacheableBlock([]ContentBlock{{Type: "thinking", Thinking: "only"}}, control) {
		t.Fatal("thinking-only content must report no cacheable block")
	}
}

func TestAnthropicControlCaptureRecordsActualMarkedSourceOnThinkingOnlyFallback(t *testing.T) {
	p := cachingProvider(modelinfo.Entry{ID: "claude-sonnet-4-6"})
	cc := &modelcall.RequestControlCapture{}
	req := modelcall.CompletionRequest{
		Model:          "claude-sonnet-4-6",
		ControlCapture: cc,
		Messages: []api.Message{
			{ID: "sys", Role: api.MessageRoleSystem, Content: "stable", PromptCacheBreakpoint: api.PromptCacheTierStanding},
			{ID: "u-earlier", Role: api.MessageRoleUser, Content: "real user content"},
			{
				ID:                    "a-thinking-only",
				Role:                  api.MessageRoleAssistant,
				ModelReasoning:        &api.ModelReasoning{ProviderID: "anthropic", Model: "claude-sonnet-4-6", Text: "internal", Details: []json.RawMessage{json.RawMessage(`{"type":"thinking","thinking":"internal","signature":"sig"}`)}},
				PromptCacheBreakpoint: api.PromptCacheTierHistory,
			},
		},
	}
	_ = p.Prepare(req, false)
	idx, id, _, ok := cc.LastEmittedHistoryBoundary()
	if !ok {
		t.Fatal("expected fallback history marker to be recorded on earlier cacheable message")
	}
	if idx != 1 || id != "u-earlier" {
		t.Fatalf("expected actual marked fallback source (1, u-earlier), got (%d, %q)", idx, id)
	}
}

func TestAnthropicPhysicalLookbackBoundary19Vs20AndUnpairedOmission(t *testing.T) {
	providerwire.ClearCommittedHistoryBoundaries()
	t.Cleanup(providerwire.ClearCommittedHistoryBoundaries)

	const (
		providerID = "anthropic-phys-test"
		modelID    = "claude-sonnet-4-6"
	)
	p := New(providerID, "https://api.anthropic.com/v1", "fixture-key", []modelinfo.Entry{{ID: modelID}}).WithPromptCache(testPolicy)
	prof := p.Profile()
	thinkingRaw := json.RawMessage(`{"type":"thinking","thinking":"internal reasoning","signature":"sig-ok"}`)

	seedTurn1 := func(sessionID string) []api.Message {
		msgs := []api.Message{
			{ID: "sys", Role: api.MessageRoleSystem, Content: strings.Repeat("standing ", 400), PromptCacheBreakpoint: api.PromptCacheTierStanding},
			{ID: "h-1", Role: api.MessageRoleUser, Content: strings.Repeat("history ", 400), PromptCacheBreakpoint: api.PromptCacheTierHistory},
		}
		cc := &modelcall.RequestControlCapture{}
		req1 := modelcall.CompletionRequest{
			Model:          modelID,
			Messages:       msgs,
			ControlCapture: cc,
			Debug:          modelcall.RequestDebug{SessionID: sessionID, AgentType: "worker", Purpose: "turn"},
		}
		_ = p.Prepare(req1, false)
		providerwire.NotePromptCacheUsage(providerID, req1, prof, modelcall.TokenUsage{
			PromptTokens:             4500,
			CacheCreationInputTokens: 4500,
			Present:                  true,
		}, time.Now().UTC(), false)
		return msgs
	}

	buildMixed := func(base []api.Message, includeFifthThinking, includeUnpairedTool bool) []api.Message {
		msgs := append([]api.Message(nil), base...)
		msgs[len(msgs)-1].PromptCacheBreakpoint = api.PromptCacheTierNone
		for ex := range 5 {
			var reasoning *api.ModelReasoning
			if ex < 4 || includeFifthThinking {
				reasoning = &api.ModelReasoning{
					ProviderID: providerID,
					Model:      modelID,
					Text:       "internal reasoning",
					Details:    []json.RawMessage{thinkingRaw},
				}
			}
			msgs = append(msgs, api.Message{
				ID:             fmt.Sprintf("a-%d", ex),
				Role:           api.MessageRoleAssistant,
				Content:        fmt.Sprintf("step %d", ex),
				ModelReasoning: reasoning,
				ToolCalls:      []api.ToolCall{{ID: fmt.Sprintf("tc-%d", ex), Name: "read", Args: map[string]any{"path": fmt.Sprintf("f%d.go", ex)}}},
			})
			msgs = append(msgs, api.Message{
				ID:         fmt.Sprintf("tr-%d", ex),
				Role:       api.MessageRoleTool,
				ToolResult: &api.ToolResult{Tool: "read", ToolCallID: fmt.Sprintf("tc-%d", ex), Content: "ok"},
			})
			if includeUnpairedTool && ex == 2 {
				// Omitted on wire because no pending tool_use matches; must not inflate distance.
				msgs = append(msgs, api.Message{
					ID:         "tr-unpaired",
					Role:       api.MessageRoleTool,
					ToolResult: &api.ToolResult{Tool: "read", ToolCallID: "orphan-id", Content: "ignored"},
				})
			}
		}
		msgs[len(msgs)-1].PromptCacheBreakpoint = api.PromptCacheTierHistory
		return msgs
	}

	countMessageMarkers := func(req Request) int {
		n := 0
		for _, m := range req.Messages {
			for _, b := range m.Content {
				if b.CacheControl != nil {
					n++
				}
			}
		}
		return n
	}

	// Distance 19 (with an omitted unpaired tool_result in the middle): must stay
	// within lookback -> 1 message marker (no bridge).
	base19 := seedTurn1("sess-anth-19")
	wire19 := p.Prepare(modelcall.CompletionRequest{
		Model:          modelID,
		Messages:       buildMixed(base19, false, true),
		ControlCapture: &modelcall.RequestControlCapture{},
		Debug:          modelcall.RequestDebug{SessionID: "sess-anth-19", AgentType: "worker", Purpose: "turn"},
	}, false)
	if got := countMessageMarkers(wire19); got != 1 {
		t.Fatalf("physical dist=19 (plus omitted unpaired tool): expected 1 message marker (no bridge), got %d", got)
	}

	// Distance 20 (5th exchange includes thinking block): must emit bridge on h-1 + current history -> 2 message markers!
	base20 := seedTurn1("sess-anth-20")
	wire20 := p.Prepare(modelcall.CompletionRequest{
		Model:          modelID,
		Messages:       buildMixed(base20, true, false),
		ControlCapture: &modelcall.RequestControlCapture{},
		Debug:          modelcall.RequestDebug{SessionID: "sess-anth-20", AgentType: "worker", Purpose: "turn"},
	}, false)
	if got := countMessageMarkers(wire20); got != 2 {
		t.Fatalf("physical dist=20: expected 2 message markers (bridge + current history), got %d", got)
	}
	if len(wire20.Messages) == 0 || len(wire20.Messages[0].Content) == 0 || wire20.Messages[0].Content[0].CacheControl == nil {
		t.Fatalf("physical dist=20: expected surviving bridge cache_control on h-1 (wire message 0), got %+v", wire20.Messages)
	}
}

func TestStablePrefixPlacementAcrossWindowChanges(t *testing.T) {
	const model = "fixture"
	for slots := 2; slots <= providerwire.AnthropicExplicitBreakpointLimit; slots++ {
		for _, compacted := range []bool{false, true} {
			t.Run(fmt.Sprintf("%d/compacted=%t", slots, compacted), func(t *testing.T) {
				policy := testPolicy
				policy.Profile = ""
				policy.Bridge.MaxSlots = slots
				policy.Bridge.MinPrefixTokens = providerprofile.PrefixMinimum{Tokens: 1}
				req := modelcall.CompletionRequest{
					Model: model,
					Tools: []tools.ToolMeta{{Name: "read"}, {Name: "inspect"}},
					Messages: []api.Message{
						{ID: "system", Role: api.MessageRoleSystem, Content: "standing", PromptCacheBreakpoint: api.PromptCacheTierStanding},
						{ID: "opening", Role: api.MessageRoleUser, Content: "opening"},
					},
				}
				if compacted {
					req.Messages = append(req.Messages,
						api.Message{ID: "checkpoint", Role: api.MessageRoleUser, Content: "checkpoint", CompactionCheckpoint: true},
						api.Message{ID: "summary", Role: api.MessageRoleAssistant, Content: "summary", ContentParts: []api.MessageContentPart{{Source: messageview.CompactionSummarySource}}},
						api.Message{ID: messageview.HistoryCoverageNoticeID, Role: api.MessageRoleSystem, Origin: api.MessageOriginHost, Content: "gap"})
				}
				req.Messages = append(req.Messages,
					api.Message{ID: "recent", Role: api.MessageRoleAssistant, Content: "recent", PromptCacheBreakpoint: api.PromptCacheTierHistory},
					api.Message{ID: "tail", Role: api.MessageRoleSystem, Content: "tail"})
				req.ControlCapture = &modelcall.RequestControlCapture{}
				check := func(policy providerprofile.PromptCachePolicy, heads []string, markTools bool) {
					t.Helper()
					provider := New("route", "", "", []modelinfo.Entry{{ID: model}}).WithPromptCache(policy)
					built := provider.Prepare(req, false)
					if len(built.System) != 1 || built.System[0].CacheControl == nil || built.System[0].CacheControl.TTL != "1h" {
						t.Fatal("lost standing checkpoint")
					}
					last := built.Tools[len(built.Tools)-1].CacheControl
					if built.Tools[0].CacheControl != nil || (last != nil) != markTools || last != nil && last.TTL != "1h" {
						t.Fatalf("incorrect tool marker: %+v", built.Tools)
					}
					var marked []string
					for _, message := range built.Messages {
						for _, block := range message.Content {
							if block.CacheControl != nil {
								if block.CacheControl.TTL != "5m" {
									t.Fatalf("invalid history lifetime: %+v", block)
								}
								marked = append(marked, block.Text)
							}
						}
					}
					if !slices.Equal(marked, append(heads, "recent")) {
						t.Fatalf("marked history %v, expected %v and current history", marked, heads)
					}
					if _, id, count, ok := req.ControlCapture.LastEmittedHistoryBoundary(); !ok || id != "recent" || count != len(marked) {
						t.Fatalf("boundary %q count %d, rendered %v", id, count, marked)
					}
				}
				var heads []string
				if slots > 2 {
					heads = []string{"opening"}
					if compacted {
						heads = []string{"summary"}
						if slots > 3 {
							heads = []string{"checkpoint", "summary"}
						}
					}
				}
				check(policy, heads, slots > 3 && !compacted)
				policy.Bridge.MaxPrefixTokens = 1
				check(policy, nil, false)
				policy.Bridge.MaxPrefixTokens = 0
				policy.Bridge.MinPrefixTokens = providerprofile.PrefixMinimum{Tokens: 1 << 20}
				check(policy, nil, false)
			})
		}
	}
}
