package ollama

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"strings"

	"github.com/lycaon/lycaon/internal/llm/failure"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/llm/providerkind"
	"github.com/lycaon/lycaon/internal/llm/providerprofile"
	"github.com/lycaon/lycaon/internal/llm/providerwire"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
)

type Request struct {
	Model     string              `json:"model"`
	Messages  []ollamaChatMessage `json:"messages"`
	Tools     []ollamaTool        `json:"tools,omitempty"`
	Stream    bool                `json:"stream"`
	KeepAlive string              `json:"keep_alive,omitempty"`
	Options   ollamaOptions       `json:"options"`
	// Format accepts the string "json" or a JSON Schema as a decoding constraint.
	Format json.RawMessage `json:"format,omitempty"`
	// Think accepts a boolean or level string; nil preserves the model default.
	Think any `json:"think,omitempty"`
}

type ollamaOptions struct {
	NumCtx      int      `json:"num_ctx"`
	NumPredict  int      `json:"num_predict,omitempty"`
	Temperature *float64 `json:"temperature,omitempty"`
}

type ollamaChatMessage struct {
	Role      string           `json:"role"`
	Content   string           `json:"content"`
	ToolName  string           `json:"tool_name,omitempty"`
	Thinking  string           `json:"thinking,omitempty"`
	ToolCalls []ollamaToolCall `json:"tool_calls,omitempty"`
	Images    []string         `json:"images,omitempty"`
}

type ollamaTool struct {
	Type     string             `json:"type"`
	Function ollamaToolFunction `json:"function"`
}

type ollamaToolFunction struct {
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	Parameters  any    `json:"parameters,omitempty"`
}

type ollamaToolCall struct {
	Function ollamaToolCallFunction `json:"function"`
}

type ollamaToolCallFunction struct {
	Name      string         `json:"name"`
	Arguments map[string]any `json:"arguments"`
}

type ollamaChatResponse struct {
	Message            ollamaChatMessage `json:"message"`
	Done               bool              `json:"done"`
	DoneReason         string            `json:"done_reason"`
	PromptEvalCount    int               `json:"prompt_eval_count"`
	PromptEvalDuration int64             `json:"prompt_eval_duration"`
	EvalCount          int               `json:"eval_count"`
	Error              string            `json:"error"`
}

func (r ollamaChatResponse) usage() modelcall.TokenUsage {
	return modelcall.TokenUsage{PromptTokens: r.PromptEvalCount, CompletionTokens: r.EvalCount}
}

type MessageProjection struct {
	Vision           bool
	SessionID        string
	ProviderID       string
	Model            string
	ModelIDNamespace providerkind.ModelIDNamespace
	Rules            *providerprofile.CatalogRules
}

func ProjectMessages(msgs []api.Message, projection MessageProjection) []ollamaChatMessage {
	out, _ := projectMessagesWithOrigins(msgs, projection)
	return out
}

func projectMessagesWithOrigins(msgs []api.Message, projection MessageProjection) ([]ollamaChatMessage, []providerwire.SequentialWireMessage) {
	msgs = providerwire.ProjectReasoningWith(projection.Rules, msgs, projection.ProviderID, projection.Model, projection.ModelIDNamespace, providerwire.ReasoningReplayCurrentToolLoop)
	merged, preOrigins := providerwire.SystemPreambleWithProvenance(msgs)
	out := make([]ollamaChatMessage, 0, len(merged))
	entries := make([]providerwire.SequentialWireMessage, 0, len(merged))
	// Model templates render images on user turns, so a run of tool results
	// is followed by one user message carrying their images.
	var toolImages ollamaChatMessage
	flushToolImages := func() {
		if len(toolImages.Images) > 0 {
			toolImages.Role = "user"
			out = append(out, toolImages)
			entries = append(entries, providerwire.SequentialWireMessage{
				PartCount:        1,
				ProviderInserted: true,
			})
		}
		toolImages = ollamaChatMessage{}
	}
	for i, m := range merged {
		// Replaying a note's UI echo as assistant text invites a continuation.
		if api.IsAgentNoteMessage(m) {
			continue
		}
		if m.Role != api.MessageRoleTool {
			flushToolImages()
		}
		orig := preOrigins[i]
		switch m.Role {
		case api.MessageRoleAssistant:
			wMsg := ollamaChatMessage{Role: "assistant", Content: m.Content}
			if m.ModelReasoning != nil {
				wMsg.Thinking = m.ModelReasoning.Text
			}
			for _, tc := range m.ToolCalls {
				wMsg.ToolCalls = append(wMsg.ToolCalls, ollamaToolCall{
					Function: ollamaToolCallFunction{Name: tc.Name, Arguments: providerwire.ToolArgs(tc.Args)},
				})
			}
			out = append(out, wMsg)
			entries = append(entries, providerwire.SequentialWireMessage{OriginIndices: orig, PartCount: 1})
		case api.MessageRoleTool:
			content := m.Content
			toolName := ""
			if m.ToolResult != nil {
				toolName = m.ToolResult.Tool
			}
			if content == "" && m.ToolResult != nil {
				content = m.ToolResult.Content
			}
			out = append(out, ollamaChatMessage{Role: "tool", Content: content, ToolName: toolName})
			entry := providerwire.SequentialWireMessage{OriginIndices: orig, PartCount: 1}
			if len(orig) > 1 {
				expected := ollamaChatMessage{
					Role:     "tool",
					Content:  providerwire.MergedMessageText(msgs, orig),
					ToolName: toolName,
				}
				entry.ExpectedMergedDigest = modelcall.CanonicalMessageDigest(expected)
			}
			entries = append(entries, entry)
			if image, ok := providerwire.ToolResultImage(m); ok {
				toolImages.Content = strings.TrimSpace(toolImages.Content + "\n\n" + providerwire.ToolImageCaption(m, ""))
				toolImages.Images = append(toolImages.Images, image.Base64)
			}
		case api.MessageRoleSystem:
			out = append(out, ollamaChatMessage{Role: "system", Content: m.Content})
			entry := providerwire.SequentialWireMessage{OriginIndices: orig, PartCount: 1}
			if len(orig) > 1 {
				expected := ollamaChatMessage{
					Role:    "system",
					Content: providerwire.MergedMessageText(msgs, orig),
				}
				entry.ExpectedMergedDigest = modelcall.CanonicalMessageDigest(expected)
			}
			entries = append(entries, entry)
		case api.MessageRoleUser:
			wire := ollamaChatMessage{Role: "user", Content: m.Content}
			if projection.Vision {
				for _, artifactID := range m.ArtifactIDs {
					_, encoded, ok := providerwire.UserArtifactWireImage(projection.SessionID, artifactID)
					if ok {
						wire.Images = append(wire.Images, encoded)
					}
				}
			}
			out = append(out, wire)
			entries = append(entries, providerwire.SequentialWireMessage{OriginIndices: orig, PartCount: 1})
		default:
			out = append(out, ollamaChatMessage{Role: "user", Content: m.Content})
			entries = append(entries, providerwire.SequentialWireMessage{OriginIndices: orig, PartCount: 1})
		}
	}
	flushToolImages()
	return out, entries
}

func toolsToOllama(toolMetas []tools.ToolMeta) []ollamaTool {
	out := make([]ollamaTool, 0, len(toolMetas))
	for _, t := range toolMetas {
		params := any(t.ArgsSchema)
		if t.ArgsSchema == nil {
			params = map[string]any{"type": "object"}
		}
		out = append(out, ollamaTool{
			Type:     "function",
			Function: ollamaToolFunction{Name: t.Name, Description: t.Description, Parameters: params},
		})
	}
	return out
}

func ollamaToolCallsToAPI(calls []ollamaToolCall) []api.ToolCall {
	if len(calls) == 0 {
		return nil
	}
	// The wire pairs calls positionally; host-minted IDs stay off the wire.
	out := make([]api.ToolCall, 0, len(calls))
	for _, tc := range calls {
		out = append(out, api.ToolCall{
			ID:   providerwire.NewToolCallID(),
			Name: tc.Function.Name,
			Args: tc.Function.Arguments,
		})
	}
	return out
}

// Tool calls accumulate across events and join usage on the terminal chunk.
// reject answers an in-band error message: a refused call to append, or the
// error. nil keeps every message an untyped error.
func decodeOllamaStream(ctx context.Context, body io.Reader, providerID, model string, contextTokens int, onDone func(promptTokens int, promptEvalDuration int64), reject func(message string) (api.ToolCall, bool, error)) <-chan modelcall.StreamChunk {
	ch := make(chan modelcall.StreamChunk)
	go func() {
		defer close(ch)
		scanner := bufio.NewScanner(body)
		scanner.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
		var rawToolCalls []ollamaToolCall
		var end modelcall.StreamEnd
		sawOutput := false
		for scanner.Scan() {
			select {
			case <-ctx.Done():
				end.Send(ctx, ch, modelcall.StreamChunk{Err: ctx.Err()})
				return
			default:
			}
			line := scanner.Bytes()
			if len(line) == 0 {
				continue
			}
			var resp ollamaChatResponse
			if err := json.Unmarshal(line, &resp); err != nil {
				end.Send(ctx, ch, modelcall.StreamChunk{Err: fmt.Errorf("ollama: malformed stream payload: %w", err)})
				return
			}
			if stated := resp.usage(); stated.Reported() {
				end.Usage = stated
			}
			if resp.DoneReason != "" {
				end.FinishReason = resp.DoneReason
			}
			if resp.Error != "" {
				err := fmt.Errorf("ollama: %s", resp.Error)
				if reject != nil {
					var tc api.ToolCall
					var refused bool
					if tc, refused, err = reject(resp.Error); refused {
						end.Send(ctx, ch, modelcall.StreamChunk{ToolCalls: append(ollamaToolCallsToAPI(rawToolCalls), tc)})
						return
					}
				}
				end.Send(ctx, ch, modelcall.StreamChunk{Err: err})
				return
			}
			if resp.Message.Content != "" {
				sawOutput = true
				if !modelcall.SendChunk(ctx, ch, modelcall.StreamChunk{Content: resp.Message.Content}) {
					return
				}
			}
			if resp.Message.Thinking != "" {
				// Reasoning events keep the stall guard alive without becoming answer text.
				if !modelcall.SendChunk(ctx, ch, modelcall.StreamChunk{Reasoning: resp.Message.Thinking}) {
					return
				}
			}
			if len(resp.Message.ToolCalls) > 0 {
				sawOutput = true
				rawToolCalls = append(rawToolCalls, resp.Message.ToolCalls...)
			}
			if resp.Done {
				if onDone != nil {
					onDone(resp.PromptEvalCount, resp.PromptEvalDuration)
				}
				terminal := modelcall.StreamChunk{ToolCalls: ollamaToolCallsToAPI(rawToolCalls)}
				if failure.IsOutputLimitFinishReason(end.FinishReason) {
					truncated := &failure.ProviderOutputTruncatedError{
						ProviderID: providerID, Model: model, FinishReason: end.FinishReason,
						PromptTokens: end.Usage.PromptTokens, CompletionTokens: end.Usage.CompletionTokens, ContextTokens: contextTokens,
					}
					modelcall.RecordToolCalls(truncated, terminal.ToolCalls)
					terminal.Err = truncated
				}
				end.Send(ctx, ch, terminal)
				return
			}
		}
		if err := failure.ClassifyStreamEnd(ctx, providerID, model, scanner.Err(), false, sawOutput || len(rawToolCalls) > 0, "stream ended before done", true); err != nil {
			end.Send(ctx, ch, modelcall.StreamChunk{Err: err})
		}
	}()
	return ch
}
