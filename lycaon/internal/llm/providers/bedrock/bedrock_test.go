package bedrock

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/bedrockruntime"
	"github.com/aws/aws-sdk-go-v2/service/bedrockruntime/document"
	brtypes "github.com/aws/aws-sdk-go-v2/service/bedrockruntime/types"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/llm/modelinfo"
	"github.com/lycaon/lycaon/internal/llm/providerprofile"
	"github.com/lycaon/lycaon/internal/llm/providerwire"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/test/promptcachesim"
)

func TestBedrockClientInitializationRetriesAfterFailure(t *testing.T) {
	provider := New("bedrock", "us-east-1", "", nil)
	wantErr := errors.New("temporary credential failure")
	attempts := 0
	provider.loadConfig = func(context.Context, string) (aws.Config, error) {
		attempts++
		if attempts == 1 {
			return aws.Config{}, wantErr
		}
		return aws.Config{Region: "us-east-1", Credentials: aws.AnonymousCredentials{}}, nil
	}

	if _, err := provider.ensureClient(t.Context()); !errors.Is(err, wantErr) {
		t.Fatalf("first ensureClient error = %v", err)
	}
	client, err := provider.ensureClient(t.Context())
	testutil.FailErr(t, "second ensureClient", err)
	if client == nil || attempts != 2 {
		t.Fatalf("client = %v attempts = %d, want initialized on retry", client, attempts)
	}
}

func TestBedrockMessagesFromHostPairsToolResult(t *testing.T) {
	msgs := []api.Message{
		{Role: api.MessageRoleSystem, Content: "be terse"},
		{Role: api.MessageRoleUser, Content: "read main.go"},
		{Role: api.MessageRoleAssistant, ToolCalls: []api.ToolCall{
			{ID: "host-1", WireID: "tooluse_abc", Name: "read", Args: map[string]any{"path": "main.go"}},
		}},
		{Role: api.MessageRoleTool, ToolResult: &api.ToolResult{ToolCallID: "host-1", Content: "package main"}},
	}
	system, out := ProjectMessages(msgs, nil, false, "")
	if len(system) != 1 || system[0].(*brtypes.SystemContentBlockMemberText).Value != "be terse" {
		t.Fatalf("system = %+v", system)
	}
	if len(out) != 3 {
		t.Fatalf("messages = %d, want 3", len(out))
	}
	asst := out[1]
	if asst.Role != brtypes.ConversationRoleAssistant || len(asst.Content) != 1 {
		t.Fatalf("assistant turn = %+v", asst)
	}
	use, ok := asst.Content[0].(*brtypes.ContentBlockMemberToolUse)
	if !ok || aws.ToString(use.Value.ToolUseId) != "tooluse_abc" {
		t.Fatalf("tool_use block = %+v", asst.Content[0])
	}
	result := out[2]
	if result.Role != brtypes.ConversationRoleUser {
		t.Fatalf("tool result role = %v", result.Role)
	}
	res, ok := result.Content[0].(*brtypes.ContentBlockMemberToolResult)
	if !ok || aws.ToString(res.Value.ToolUseId) != "tooluse_abc" {
		t.Fatalf("tool_result block = %+v, want tool_use_id round-tripped", result.Content[0])
	}
}

func TestBedrockMessagesFromHostProjectsVisionImage(t *testing.T) {
	png := tinyPNG(t)
	providerwire.SetVisualBytesResolver(func(sessionID, artifactID string) ([]byte, string, bool) {
		return png, "image/png", true
	})
	t.Cleanup(func() { providerwire.SetVisualBytesResolver(nil) })

	_, out := ProjectMessages([]api.Message{{
		Role: api.MessageRoleUser, Content: "describe", ArtifactIDs: []string{"art-1"},
	}}, nil, true, "session-1")
	if len(out) != 1 || len(out[0].Content) != 2 {
		t.Fatalf("messages = %+v", out)
	}
	image, ok := out[0].Content[1].(*brtypes.ContentBlockMemberImage)
	if !ok || image.Value.Format != brtypes.ImageFormatPng {
		t.Fatalf("image block = %#v", out[0].Content[1])
	}
	source, ok := image.Value.Source.(*brtypes.ImageSourceMemberBytes)
	if !ok || string(source.Value) != string(png) {
		t.Fatalf("image source = %#v", image.Value.Source)
	}
}

func TestMapConverseOutputSplitsTextAndTools(t *testing.T) {
	raw := &bedrockruntime.ConverseOutput{
		Output: &brtypes.ConverseOutputMemberMessage{Value: brtypes.Message{
			Role: brtypes.ConversationRoleAssistant,
			Content: []brtypes.ContentBlock{
				&brtypes.ContentBlockMemberText{Value: "done"},
				&brtypes.ContentBlockMemberToolUse{Value: brtypes.ToolUseBlock{
					ToolUseId: aws.String("tooluse_x"),
					Name:      aws.String("grep"),
					Input:     document.NewLazyDocument(map[string]any{"q": "foo"}),
				}},
			},
		}},
		Usage: &brtypes.TokenUsage{InputTokens: aws.Int32(12), OutputTokens: aws.Int32(7)},
	}
	out := mapConverseOutput(raw)
	if out.Content != "done" {
		t.Fatalf("content = %q", out.Content)
	}
	if len(out.ToolCalls) != 1 || out.ToolCalls[0].WireID != "tooluse_x" || out.ToolCalls[0].Name != "grep" {
		t.Fatalf("tool calls = %+v", out.ToolCalls)
	}
	if out.ToolCalls[0].ID == "" || out.ToolCalls[0].ID == "tooluse_x" {
		t.Fatalf("expected host-minted id distinct from wire id, got %q", out.ToolCalls[0].ID)
	}
	if out.Usage.PromptTokens != 12 || out.Usage.CompletionTokens != 7 {
		t.Fatalf("usage = %+v", out.Usage)
	}
}

func TestBedrockEmptyCompletionRetryableUsesStructuredStopReason(t *testing.T) {
	tests := []struct {
		name   string
		reason brtypes.StopReason
		want   bool
	}{
		{name: "missing response", want: true},
		{name: "end turn", reason: brtypes.StopReasonEndTurn, want: true},
		{name: "max tokens", reason: brtypes.StopReasonMaxTokens, want: false},
		{name: "malformed model output", reason: brtypes.StopReasonMalformedModelOutput, want: true},
		{name: "guardrail", reason: brtypes.StopReasonGuardrailIntervened, want: false},
		{name: "content filter", reason: brtypes.StopReasonContentFiltered, want: false},
		{name: "context exhausted", reason: brtypes.StopReasonModelContextWindowExceeded, want: false},
		{name: "unknown future reason", reason: brtypes.StopReason("future_reason"), want: false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var out *bedrockruntime.ConverseOutput
			if tc.name != "missing response" {
				out = &bedrockruntime.ConverseOutput{StopReason: tc.reason}
			}
			if got := bedrockEmptyCompletionRetryable(out); got != tc.want {
				t.Fatalf("bedrockEmptyCompletionRetryable(%q) = %v, want %v", tc.reason, got, tc.want)
			}
		})
	}
}

func TestBedrockDriverProfile(t *testing.T) {
	profile := New("bedrock", "us-east-1", "", nil).Profile()
	if !profile.RoundTripsToolCallID() {
		t.Fatal("bedrock must round-trip tool_use ids")
	}
	if profile.Discovery != providerprofile.DiscoveryBedrock {
		t.Fatalf("discovery = %q, want bedrock", profile.Discovery)
	}
	if profile.Streaming != providerprofile.StreamFanout {
		t.Fatalf("streaming = %q, want fanout", profile.Streaming)
	}
	// The catalog attaches the cache policy; the bare driver caches nothing.
	if profile.PromptCache.Mode.Caches() {
		t.Fatalf("prompt cache = %q, want none before the catalog attaches a policy", profile.PromptCache.Mode)
	}
}

// Converse rejects a request whose budget exceeds the model's output limit, so
// a tool turn's answer room is cut to the catalog ceiling.
func TestBedrockToolTurnBudgetStaysUnderCatalogCeiling(t *testing.T) {
	const model = "us.meta.llama3-3-70b-instruct-v1:0"
	req := modelcall.CompletionRequest{
		Model:    model,
		Messages: []api.Message{{Role: api.MessageRoleUser, Content: "read main.go"}},
		Tools:    []tools.ToolMeta{{Name: "read", Description: "read a file", ArgsSchema: map[string]any{"type": "object"}}},
	}
	capped := New("bedrock", "us-east-1", "", []modelinfo.Entry{{ID: model, MaxTokens: 8192}})
	if got := aws.ToInt32(capped.buildConverseInput(req, model).InferenceConfig.MaxTokens); got != 8192 {
		t.Fatalf("maxTokens = %d, want the 8192 catalog ceiling", got)
	}
	open := New("bedrock", "us-east-1", "", []modelinfo.Entry{{ID: model}})
	if got := aws.ToInt32(open.buildConverseInput(req, model).InferenceConfig.MaxTokens); got != modelcall.OrchestrationMaxTokens {
		t.Fatalf("maxTokens = %d, want the %d orchestration room when no ceiling is known", got, modelcall.OrchestrationMaxTokens)
	}
}

func (p *Provider) buildConverseInput(req modelcall.CompletionRequest, model string) *bedrockruntime.ConverseInput {
	return p.buildConverseInputWithProvenance(&req, model)
}

type bedrockClaudePhysHarness struct {
	providerID   string
	modelID      string
	provider     *Provider
	profile      providerprofile.Profile
	simProf      promptcachesim.ResolvedProfile
	counter      promptcachesim.UnitCounter
	standingText string
	historyText  string
}

func newBedrockClaudePhysHarness() *bedrockClaudePhysHarness {
	const (
		providerID = "bedrock-claude-phys"
		modelID    = "anthropic.claude-sonnet-4-6-v1:0"
	)
	claudePolicy := providerprofile.PromptCachePolicy{
		Profile: "bedrock",
		Mode:    providerprofile.PromptCacheExplicitBreakpoints,
		Lifetime: providerprofile.PromptCacheLifetime{
			Standing: providerprofile.CacheDuration(time.Hour),
			History:  providerprofile.CacheDuration(5 * time.Minute),
		},
		Bridge: providerprofile.PromptCacheBridge{
			MaxSlots: 4, Lookback: 20, CollapseToolRuns: true,
			MinPrefixTokens: providerprofile.PrefixMinimum{Tokens: 2048},
		},
	}
	p := New(providerID, "us-east-1", "fixture-key", []modelinfo.Entry{{ID: modelID}}).WithPromptCache(claudePolicy)
	return &bedrockClaudePhysHarness{
		providerID:   providerID,
		modelID:      modelID,
		provider:     p,
		profile:      p.Profile(),
		simProf:      promptcachesim.ResolveProfile(claudePolicy, promptcachesim.GrammarBedrockConverse, modelID),
		counter:      promptcachesim.NewFixtureCounter("bedrock-phys", func(s string) int { return max(1, len(s)/4) }),
		standingText: strings.Repeat("standing bedrock prompt ", 600),
		historyText:  strings.Repeat("initial bedrock user history ", 500),
	}
}

func (h *bedrockClaudePhysHarness) seedTurn1(t *testing.T, sessionID string) (*bedrockruntime.ConverseInput, []api.Message) {
	t.Helper()
	msgs := []api.Message{
		{ID: "sys", Role: api.MessageRoleSystem, Content: h.standingText, PromptCacheBreakpoint: api.PromptCacheTierStanding},
		{ID: "h-1", Role: api.MessageRoleUser, Content: h.historyText, PromptCacheBreakpoint: api.PromptCacheTierHistory},
	}
	req1 := modelcall.CompletionRequest{
		Model:          h.modelID,
		Messages:       msgs,
		ControlCapture: &modelcall.RequestControlCapture{},
		Debug:          modelcall.RequestDebug{SessionID: sessionID, AgentType: "worker", Purpose: "turn"},
	}
	in1 := h.provider.buildConverseInputWithProvenance(&req1, h.modelID)
	parsed1, err := promptcachesim.ParseBedrockConverseInput(in1, h.simProf, h.counter, promptcachesim.ParseOptions{})
	if err != nil {
		t.Fatalf("parse turn 1 bedrock input: %v", err)
	}
	providerwire.NotePromptCacheUsage(h.providerID, req1, h.profile, modelcall.TokenUsage{
		PromptTokens:             parsed1.TotalTokens,
		CacheCreationInputTokens: parsed1.TotalTokens,
		Present:                  true,
	}, time.Now().UTC(), false)
	return in1, msgs
}

func (h *bedrockClaudePhysHarness) simulatePair(t *testing.T, in1, in2 *bedrockruntime.ConverseInput) (*promptcachesim.SimResult, *promptcachesim.ParsedRequest, *promptcachesim.SimResult) {
	t.Helper()
	clk := promptcachesim.NewFakeClock(time.Date(2026, 12, 13, 10, 0, 0, 0, time.UTC))
	sim := promptcachesim.NewSimulator(clk)
	parsed1, err := promptcachesim.ParseBedrockConverseInput(in1, h.simProf, h.counter, promptcachesim.ParseOptions{})
	if err != nil {
		t.Fatalf("parse in1: %v", err)
	}
	res1, err := sim.Simulate(promptcachesim.SimRequest{
		Profile:   h.simProf,
		Namespace: promptcachesim.Namespace{RouteID: h.providerID, Model: h.modelID},
		Parsed:    parsed1,
		Counter:   h.counter,
	})
	if err != nil {
		t.Fatalf("simulate in1: %v", err)
	}
	clk.Advance(5 * time.Second)
	parsed2, err := promptcachesim.ParseBedrockConverseInput(in2, h.simProf, h.counter, promptcachesim.ParseOptions{})
	if err != nil {
		t.Fatalf("parse in2: %v", err)
	}
	res2, err := sim.Simulate(promptcachesim.SimRequest{
		Profile:   h.simProf,
		Namespace: promptcachesim.Namespace{RouteID: h.providerID, Model: h.modelID},
		Parsed:    parsed2,
		Counter:   h.counter,
	})
	if err != nil {
		t.Fatalf("simulate in2: %v", err)
	}
	return res1, parsed2, res2
}

func appendBedrockExchanges(base []api.Message, count int) []api.Message {
	msgs := append([]api.Message(nil), base...)
	msgs[len(msgs)-1].PromptCacheBreakpoint = api.PromptCacheTierNone
	for ex := range count {
		msgs = append(msgs,
			api.Message{
				ID:        fmt.Sprintf("a-%d", ex),
				Role:      api.MessageRoleAssistant,
				Content:   fmt.Sprintf("narration %d", ex),
				ToolCalls: []api.ToolCall{{ID: fmt.Sprintf("tc-%d", ex), Name: "read", Args: map[string]any{"path": fmt.Sprintf("f%d.go", ex)}}},
			},
			api.Message{
				ID:         fmt.Sprintf("tr-%d", ex),
				Role:       api.MessageRoleTool,
				ToolResult: &api.ToolResult{Tool: "read", ToolCallID: fmt.Sprintf("tc-%d", ex), Content: fmt.Sprintf("result %d", ex)},
			},
		)
	}
	return msgs
}

func TestBedrockClaudePhysicalLookbackAndRepresentability(t *testing.T) {
	providerwire.ClearCommittedHistoryBoundaries()
	t.Cleanup(providerwire.ClearCommittedHistoryBoundaries)

	h := newBedrockClaudePhysHarness()

	t.Run("distance 19 stays within lookback without bridge; distance 20 and 21 (7 exchanges) emit bridge and read full Turn 1 prefix", func(t *testing.T) {
		h.verifyLookbackBoundaries(t)
	})
	t.Run("wide 30-parallel tool exchange remains collapsed without bridge and unrepresentable prior boundary is ineligible", func(t *testing.T) {
		h.verifyParallelAndRepresentability(t)
	})
}

func (h *bedrockClaudePhysHarness) verifyLookbackBoundaries(t *testing.T) {
	t.Helper()
	// 19 physical positions: 6*(text+tool_use+tool_result) + 1 user(text) = 19, plus an omitted unpaired tool result.
	in19_1, base19 := h.seedTurn1(t, "sess-br-19")
	msgs19 := append(appendBedrockExchanges(base19, 6),
		api.Message{ID: "tr-orphan", Role: api.MessageRoleTool, ToolResult: &api.ToolResult{ToolCallID: "missing", Content: "omitted"}},
		api.Message{ID: "u-19", Role: api.MessageRoleUser, Content: "position 19", PromptCacheBreakpoint: api.PromptCacheTierHistory},
	)
	req19 := modelcall.CompletionRequest{
		Model: h.modelID, Messages: msgs19, ControlCapture: &modelcall.RequestControlCapture{},
		Debug: modelcall.RequestDebug{SessionID: "sess-br-19", AgentType: "worker", Purpose: "turn"},
	}
	res19_1, parsed19_2, res19_2 := h.simulatePair(t, in19_1, h.provider.buildConverseInputWithProvenance(&req19, h.modelID))
	if len(parsed19_2.Markers) != 2 || res19_2.Bins.Read != res19_1.Bins.TotalWrites() {
		t.Fatalf("bedrock dist=19: want 2 markers and read=%d, got markers=%d bins=%+v", res19_1.Bins.TotalWrites(), len(parsed19_2.Markers), res19_2.Bins)
	}

	// 20 physical positions: 6*(text+tool_use+tool_result) + 1*(tool_use+tool_result) = 20 -> bridge emitted!
	in20_1, base20 := h.seedTurn1(t, "sess-br-20")
	msgs20 := append(appendBedrockExchanges(base20, 6),
		api.Message{ID: "a-6", Role: api.MessageRoleAssistant, ToolCalls: []api.ToolCall{{ID: "tc-6", Name: "read"}}},
		api.Message{ID: "tr-6", Role: api.MessageRoleTool, ToolResult: &api.ToolResult{Tool: "read", ToolCallID: "tc-6", Content: "ok"}, PromptCacheBreakpoint: api.PromptCacheTierHistory},
	)
	req20 := modelcall.CompletionRequest{
		Model: h.modelID, Messages: msgs20, ControlCapture: &modelcall.RequestControlCapture{},
		Debug: modelcall.RequestDebug{SessionID: "sess-br-20", AgentType: "worker", Purpose: "turn"},
	}
	res20_1, parsed20_2, res20_2 := h.simulatePair(t, in20_1, h.provider.buildConverseInputWithProvenance(&req20, h.modelID))
	wantWrite20 := parsed20_2.TotalTokens - res20_1.Bins.TotalWrites()
	if len(parsed20_2.Markers) != 3 || res20_2.Bins.Read != res20_1.Bins.TotalWrites() || res20_2.Bins.TotalWrites() != wantWrite20 {
		t.Fatalf("bedrock dist=20: want 3 markers read=%d write=%d, got markers=%d bins=%+v", res20_1.Bins.TotalWrites(), wantWrite20, len(parsed20_2.Markers), res20_2.Bins)
	}

	// 21 physical positions: 7*(text+tool_use+tool_result) -> bridge emitted!
	in21_1, base21 := h.seedTurn1(t, "sess-br-21")
	msgs21 := appendBedrockExchanges(base21, 7)
	msgs21[len(msgs21)-1].PromptCacheBreakpoint = api.PromptCacheTierHistory
	req21 := modelcall.CompletionRequest{
		Model: h.modelID, Messages: msgs21, ControlCapture: &modelcall.RequestControlCapture{},
		Debug: modelcall.RequestDebug{SessionID: "sess-br-21", AgentType: "worker", Purpose: "turn"},
	}
	res21_1, parsed21_2, res21_2 := h.simulatePair(t, in21_1, h.provider.buildConverseInputWithProvenance(&req21, h.modelID))
	wantWrite21 := parsed21_2.TotalTokens - res21_1.Bins.TotalWrites()
	if len(parsed21_2.Markers) != 3 || res21_2.Bins.Read != res21_1.Bins.TotalWrites() || res21_2.Bins.TotalWrites() != wantWrite21 {
		t.Fatalf("bedrock dist=21: want 3 markers read=%d write=%d, got markers=%d bins=%+v", res21_1.Bins.TotalWrites(), wantWrite21, len(parsed21_2.Markers), res21_2.Bins)
	}
}

func (h *bedrockClaudePhysHarness) verifyParallelAndRepresentability(t *testing.T) {
	t.Helper()
	inP1, baseP := h.seedTurn1(t, "sess-br-parallel")
	msgsP := append([]api.Message(nil), baseP...)
	msgsP[len(msgsP)-1].PromptCacheBreakpoint = api.PromptCacheTierNone
	calls := make([]api.ToolCall, 30)
	for i := range 30 {
		calls[i] = api.ToolCall{ID: fmt.Sprintf("pc-%d", i), Name: "read", Args: map[string]any{"path": fmt.Sprintf("p%d.go", i)}}
	}
	msgsP = append(msgsP, api.Message{ID: "a-batch", Role: api.MessageRoleAssistant, Content: "batch", ToolCalls: calls})
	for i := range 30 {
		msgsP = append(msgsP, api.Message{
			ID:         fmt.Sprintf("ptr-%d", i),
			Role:       api.MessageRoleTool,
			ToolResult: &api.ToolResult{Tool: "read", ToolCallID: fmt.Sprintf("pc-%d", i), Content: fmt.Sprintf("res %d", i)},
		})
	}
	msgsP[len(msgsP)-1].PromptCacheBreakpoint = api.PromptCacheTierHistory
	reqP := modelcall.CompletionRequest{
		Model: h.modelID, Messages: msgsP, ControlCapture: &modelcall.RequestControlCapture{},
		Debug: modelcall.RequestDebug{SessionID: "sess-br-parallel", AgentType: "worker", Purpose: "turn"},
	}
	resP1, parsedP2, resP2 := h.simulatePair(t, inP1, h.provider.buildConverseInputWithProvenance(&reqP, h.modelID))
	if len(parsedP2.Markers) != 2 || resP2.Bins.Read != resP1.Bins.TotalWrites() {
		t.Fatalf("bedrock 30-parallel: want 2 markers read=%d, got markers=%d bins=%+v", resP1.Bins.TotalWrites(), len(parsedP2.Markers), resP2.Bins)
	}

	unrepMsgs := []api.Message{
		{ID: "sys", Role: api.MessageRoleSystem, Content: "standing", PromptCacheBreakpoint: api.PromptCacheTierStanding},
		{ID: "u-0", Role: api.MessageRoleUser, Content: "hello"},
		{ID: "orphan-tr", Role: api.MessageRoleTool, ToolResult: &api.ToolResult{ToolCallID: "missing", Content: "orphan"}},
		{ID: "u-cur", Role: api.MessageRoleUser, Content: "next", PromptCacheBreakpoint: api.PromptCacheTierHistory},
	}
	sysBlocks, wireMsgs, sysOrigins, msgOrigins := projectMessagesWithOrigins(unrepMsgs, nil, false, "")
	positions := bedrockProjectedWirePositions(sysBlocks, wireMsgs, sysOrigins, msgOrigins)
	plan := providerwire.PlanCheckpointsWithBridge(providerwire.BridgePlanInput{
		Messages: unrepMsgs, ProjectedPositions: positions,
		BaseBreakpoints: []providerwire.PromptCacheBreakpoint{
			{Index: 0, Tier: api.PromptCacheTierStanding, Lifetime: time.Hour},
			{Index: 3, Tier: api.PromptCacheTierHistory, Lifetime: 5 * time.Minute},
		},
		MaxSlots: 4, LookbackLimit: 0, PriorBoundaryID: "orphan-tr", HistoryLifetime: 5 * time.Minute,
	})
	if plan.UsedBridgeSlot || plan.Constraint != providerwire.BridgeIneligiblePosition {
		t.Fatalf("unrepresentable Bedrock prior boundary: want BridgeIneligiblePosition, got %+v", plan)
	}
}
