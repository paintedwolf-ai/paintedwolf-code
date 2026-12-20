package anthropic

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/llm/modelinfo"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/pkg/literaljson"
)

func TestAnthropicAdaptiveThinkingUsesEffortWithoutBudget(t *testing.T) {
	p := New("anthropic", "https://api.anthropic.com/v1", "k", []modelinfo.Entry{{
		ID: "claude-opus-4-8", ThinkStyle: string(modelinfo.ThinkStyleAdaptive),
	}})
	req := p.Prepare(modelcall.CompletionRequest{Model: "claude-opus-4-8", Think: modelcall.ThinkMedium}, false)
	if req.Thinking == nil || req.Thinking.Type != "adaptive" || req.Thinking.Display != "summarized" {
		t.Fatalf("thinking = %+v", req.Thinking)
	}
	if req.Thinking.BudgetTokens != 0 {
		t.Fatalf("adaptive request carried budget_tokens: %+v", req.Thinking)
	}
	if req.OutputConfig == nil || req.OutputConfig.Effort != "medium" {
		t.Fatalf("output_config = %+v", req.OutputConfig)
	}
}

func TestAnthropicAdaptiveDefaultOnEmitsExplicitDisable(t *testing.T) {
	withThinkingRules(t, []modelinfo.ThinkingRule{{
		Prefixes: []string{"claude-sonnet-5"}, Style: string(modelinfo.ThinkStyleAdaptive), DefaultOn: true,
	}})
	p := New("anthropic", "https://api.anthropic.com/v1", "k", []modelinfo.Entry{{ID: "claude-sonnet-5"}})
	req := p.Prepare(modelcall.CompletionRequest{Model: "claude-sonnet-5", Think: modelcall.ThinkOff}, false)
	if req.Thinking == nil || req.Thinking.Type != "disabled" || req.Thinking.Display != "" {
		t.Fatalf("thinking = %+v, want explicit disabled", req.Thinking)
	}
	if req.OutputConfig != nil {
		t.Fatalf("disabled adaptive request carried output_config: %+v", req.OutputConfig)
	}
}

func TestAnthropicAdaptiveAlwaysOnOmitsDisable(t *testing.T) {
	withThinkingRules(t, []modelinfo.ThinkingRule{{
		Prefixes: []string{"claude-fable"}, Style: string(modelinfo.ThinkStyleAdaptive), AlwaysOn: true, DefaultOn: true,
	}})
	p := New("anthropic", "https://api.anthropic.com/v1", "k", []modelinfo.Entry{{ID: "claude-fable-5"}})
	req := p.Prepare(modelcall.CompletionRequest{Model: "claude-fable-5", Think: modelcall.ThinkOff}, false)
	if req.Thinking != nil {
		t.Fatalf("always-on adaptive request sent disable: %+v", req.Thinking)
	}
}

func TestAnthropicResponsePreservesSignedAndRedactedThinking(t *testing.T) {
	response := &Response{Content: []ContentBlock{
		{Type: "thinking", Thinking: "summary", Signature: "opaque-signature"},
		{Type: "redacted_thinking", Data: "opaque-redaction"},
		{Type: "text", Text: "answer"},
	}}
	out, err := mapAnthropicResponse(response)
	if err != nil {
		t.Fatalf("map response: %v", err)
	}
	if out.Reasoning != "summary" || len(out.ReasoningDetails) != 2 {
		t.Fatalf("completion = %+v", out)
	}
	var signed, redacted ContentBlock
	if err := json.Unmarshal(out.ReasoningDetails[0], &signed); err != nil {
		t.Fatalf("decode signed block: %v", err)
	}
	if err := json.Unmarshal(out.ReasoningDetails[1], &redacted); err != nil {
		t.Fatalf("decode redacted block: %v", err)
	}
	if signed.Signature != "opaque-signature" || redacted.Data != "opaque-redaction" {
		t.Fatalf("details = %+v / %+v", signed, redacted)
	}
}

func TestAnthropicReplayRequiresMatchingProviderAndModel(t *testing.T) {
	details := []json.RawMessage{
		json.RawMessage(`{"type":"thinking","thinking":"summary","signature":"sig"}`),
		json.RawMessage(`{"type":"redacted_thinking","data":"secret"}`),
	}
	message := api.Message{Role: api.MessageRoleAssistant, Content: "answer", ModelReasoning: &api.ModelReasoning{
		ProviderID: "anthropic", Model: "claude-opus-4-8", Details: details,
	}}
	_, matched := ProjectMessagesWith(nil, []api.Message{message}, nil, false, "", "anthropic", "claude-opus-4-8")
	if len(matched) != 1 || len(matched[0].Content) != 3 || matched[0].Content[0].Signature != "sig" || matched[0].Content[1].Data != "secret" {
		t.Fatalf("matched replay = %+v", matched)
	}
	_, switched := ProjectMessagesWith(nil, []api.Message{message}, nil, false, "", "anthropic", "claude-sonnet-5")
	if len(switched) != 1 || len(switched[0].Content) != 1 || switched[0].Content[0].Type != "text" {
		t.Fatalf("model-switched replay = %+v", switched)
	}
}

func TestAnthropicOmittedThinkingContinuationPreservesWireField(t *testing.T) {
	withThinkingRules(t, []modelinfo.ThinkingRule{{
		Prefixes:           []string{"claude-opus-4-8"},
		Style:              string(modelinfo.ThinkStyleAdaptive),
		ContinuationPolicy: string(modelinfo.ContinuationPolicyRequireFields),
	}})
	streamBlocks := anthropicReasoningDetails(map[int]*ContentBlock{
		0: {Type: "thinking", Thinking: "", Signature: "sig-stream"},
		1: {Type: "redacted_thinking", Data: "redacted-payload"},
	})
	if len(streamBlocks) != 2 || !strings.Contains(string(streamBlocks[0]), `"thinking":""`) {
		t.Fatalf("stream reasoning details = %s", streamBlocks)
	}

	p := New("anthropic", "https://api.anthropic.com/v1", "k", []modelinfo.Entry{{
		ID: "claude-opus-4-8", ThinkStyle: string(modelinfo.ThinkStyleAdaptive),
	}})
	req := p.Prepare(modelcall.CompletionRequest{
		Model: "claude-opus-4-8",
		Think: modelcall.ThinkHigh,
		Messages: []api.Message{
			{Role: api.MessageRoleUser, Content: "inspect"},
			{
				Role:    api.MessageRoleAssistant,
				Content: "checking",
				ModelReasoning: &api.ModelReasoning{
					ProviderID: "anthropic",
					Model:      "claude-opus-4-8",
					Details: []json.RawMessage{
						json.RawMessage(`{"type":"thinking","signature":"sig-omitted"}`),
						json.RawMessage(`{"type":"thinking","thinking":""}`),
						streamBlocks[1],
					},
				},
			},
			{Role: api.MessageRoleUser, Content: "continue"},
		},
	}, false)
	wire, err := literaljson.Marshal(req)
	if err != nil {
		t.Fatalf("marshal request: %v", err)
	}
	if !strings.Contains(string(wire), `{"type":"thinking","signature":"sig-omitted","thinking":""}`) {
		t.Fatalf("request wire missing required thinking field: %s", wire)
	}
	if strings.Count(string(wire), `"type":"thinking"`) != 1 {
		t.Fatalf("unsigned thinking block was not dropped: %s", wire)
	}
}

func TestAnthropicStreamSignedThinkingRoundTripsByteForByte(t *testing.T) {
	const (
		model = "claude-opus-5-5"
		part1 = "Inspecting project layout before "
		part2 = "running the unit suite."
		sig   = "sig-fixture-abc123"
	)
	supplied := part1 + part2
	server := anthropicSSEServer(t, []string{
		`event: message_start
data: {"type":"message_start","message":{"id":"msg_01","type":"message","role":"assistant","content":[],"usage":{"input_tokens":10,"output_tokens":1}}}`,
		`event: content_block_start
data: {"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":""}}`,
		`event: content_block_delta
data: {"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"` + part1 + `"}}`,
		`event: content_block_delta
data: {"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"` + part2 + `"}}`,
		`event: content_block_delta
data: {"type":"content_block_delta","index":0,"delta":{"type":"signature_delta","signature":"` + sig + `"}}`,
		`event: content_block_stop
data: {"type":"content_block_stop","index":0}`,
		`event: content_block_start
data: {"type":"content_block_start","index":1,"content_block":{"type":"tool_use","id":"toolu_01","name":"read","input":{}}}`,
		`event: content_block_delta
data: {"type":"content_block_delta","index":1,"delta":{"type":"input_json_delta","partial_json":"{\"path\":\"go.mod\"}"}}`,
		`event: content_block_stop
data: {"type":"content_block_stop","index":1}`,
		`event: message_delta
data: {"type":"message_delta","delta":{"stop_reason":"tool_use"},"usage":{"output_tokens":14}}`,
		`event: message_stop
data: {"type":"message_stop"}`,
	})
	defer server.Close()

	p := New("anthropic", server.URL, "test-key", []modelinfo.Entry{{
		ID: model, ThinkStyle: string(modelinfo.ThinkStyleAdaptive),
	}})
	t.Cleanup(p.CloseIdleConnections)

	ch, err := p.Stream(t.Context(), modelcall.CompletionRequest{
		Model:    model,
		Think:    modelcall.ThinkMedium,
		Messages: []api.Message{{Role: api.MessageRoleUser, Content: "check tests"}},
	})
	testutil.FailErr(t, "open stream", err)
	completion, _, err := modelcall.CollectStream(ch)
	testutil.FailErr(t, "collect stream", err)

	if completion.Reasoning != supplied {
		t.Fatalf("reasoning = %q, want %q", completion.Reasoning, supplied)
	}
	if completion.Content != "" {
		t.Fatalf("assistant content = %q, want empty", completion.Content)
	}
	if len(completion.ReasoningDetails) != 1 {
		t.Fatalf("reasoning details count = %d, want 1", len(completion.ReasoningDetails))
	}

	replayed := p.Prepare(modelcall.CompletionRequest{
		Model: model,
		Think: modelcall.ThinkMedium,
		Messages: []api.Message{
			{Role: api.MessageRoleUser, Content: "check tests"},
			{
				Role:      api.MessageRoleAssistant,
				Content:   completion.Content,
				ToolCalls: completion.ToolCalls,
				ModelReasoning: &api.ModelReasoning{
					ProviderID: "anthropic",
					Model:      model,
					Text:       completion.Reasoning,
					Details:    completion.ReasoningDetails,
				},
			},
			{Role: api.MessageRoleTool, ToolResult: &api.ToolResult{ToolCallID: completion.ToolCalls[0].ID, Content: "module example"}},
		},
	}, false)

	wire, err := literaljson.Marshal(replayed)
	testutil.FailErr(t, "marshal replayed request", err)
	var decoded struct {
		Messages []struct {
			Role    string            `json:"role"`
			Content []json.RawMessage `json:"content"`
		} `json:"messages"`
	}
	testutil.FailErr(t, "decode replayed request", json.Unmarshal(wire, &decoded))
	if len(decoded.Messages) < 2 || decoded.Messages[1].Role != "assistant" || len(decoded.Messages[1].Content) < 1 {
		t.Fatalf("unexpected replayed messages: %s", wire)
	}
	if !bytes.Equal(decoded.Messages[1].Content[0], completion.ReasoningDetails[0]) {
		t.Fatalf("replayed thinking block = %s, want byte-identical %s", decoded.Messages[1].Content[0], completion.ReasoningDetails[0])
	}
}
