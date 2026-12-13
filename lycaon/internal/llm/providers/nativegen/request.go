package nativegen

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/llm/providerwire"
	"github.com/lycaon/lycaon/pkg/api"
)

type renderRequest struct {
	KnownPrefixMessages int             `json:"-"`
	CheckpointMessages  int             `json:"checkpoint_messages"`
	Messages            []renderMessage `json:"messages"`
	Tools               []renderTool    `json:"tools"`
}

type renderMessage struct {
	Role       string       `json:"role"`
	Content    string       `json:"content"`
	ToolCalls  []renderCall `json:"tool_calls,omitempty"`
	ToolCallID string       `json:"tool_call_id,omitempty"`
	Name       string       `json:"name,omitempty"`
}

type renderFunction struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	Parameters  map[string]any `json:"parameters"`
}

type renderTool struct {
	Type     string         `json:"type"`
	Function renderFunction `json:"function"`
}

type renderCall struct {
	ID       string `json:"id"`
	Type     string `json:"type"`
	Function struct {
		Name      string         `json:"name"`
		Arguments map[string]any `json:"arguments"`
	} `json:"function"`
}

type rejectedHistoryCall struct {
	assistantID string
	name        string
	code        string
}

func (c rejectedHistoryCall) matches(result *api.ToolResult) bool {
	return result.Tool == c.name &&
		(c.assistantID == "" || result.AssistantMessageID == "" || result.AssistantMessageID == c.assistantID) &&
		result.Outcome == api.ToolResultOutcomeRejected && slices.Contains(result.Codes, c.code)
}

// PreparedRender is the canonical runtime input and prefix boundaries produced
// by prepareRender for a completion or preparation request.
type PreparedRender struct {
	KnownPrefixMessages int
	CheckpointMessages  int
	Messages            []json.RawMessage
	Tools               []json.RawMessage
}

// PrepareRender projects a completion request onto the nativegen runtime input
// so prefix-preparation parity can be verified against live requests.
func PrepareRender(req modelcall.CompletionRequest) (PreparedRender, error) {
	rendered, err := prepareRender(req)
	if err != nil {
		return PreparedRender{}, err
	}
	msgs := make([]json.RawMessage, len(rendered.Messages))
	for i, m := range rendered.Messages {
		raw, err := json.Marshal(m)
		if err != nil {
			return PreparedRender{}, err
		}
		msgs[i] = raw
	}
	tools := make([]json.RawMessage, len(rendered.Tools))
	for i, t := range rendered.Tools {
		raw, err := json.Marshal(t)
		if err != nil {
			return PreparedRender{}, err
		}
		tools[i] = raw
	}
	return PreparedRender{
		KnownPrefixMessages: rendered.KnownPrefixMessages,
		CheckpointMessages:  rendered.CheckpointMessages,
		Messages:            msgs,
		Tools:               tools,
	}, nil
}

// prepareRender projects a request onto the template input the student was
// trained on. Training rows are captured from the chat-completions wire of a
// local provider, so this keeps that wire's message sequence: one system
// preamble, the perception fact on a tool image this text model does not see,
// trimmed user text, and only the tool results paired with a call of the
// latest assistant message.
func prepareRender(req modelcall.CompletionRequest) (renderRequest, error) {
	if req.ToolProtocol != modelcall.ToolProtocolNative {
		return renderRequest{}, errors.New("native generation: unsupported tool protocol")
	}
	result := renderRequest{Tools: make([]renderTool, 0, len(req.Tools))}
	for _, tool := range req.Tools {
		if !req.ToolsCallable() || req.ResponseFormat != nil {
			break
		}
		if tool.Name == "" {
			return renderRequest{}, errors.New("native generation: unnamed tool")
		}
		parameters := tool.ArgsSchema
		if parameters == nil {
			parameters = map[string]any{"type": "object", "properties": map[string]any{}}
		}
		result.Tools = append(result.Tools, renderTool{Type: "function", Function: renderFunction{Name: tool.Name, Description: tool.Description, Parameters: parameters}})
	}
	pending := make(providerwire.ToolCallPairs)
	awaitingRejection := make(map[string]rejectedHistoryCall)
	messages := providerwire.PrepareMessagesForVision(providerwire.SystemPreamble(req.Messages), false, req.Debug.SessionID)
	for _, message := range messages {
		wire := renderMessage{Role: string(message.Role), Content: message.Content}
		switch message.Role {
		case api.MessageRoleSystem, api.MessageRoleUser:
			if len(message.ToolCalls) > 0 || message.ToolResult != nil {
				return renderRequest{}, errors.New("native generation: tool payload on a non-tool turn")
			}
			if message.Role == api.MessageRoleUser {
				wire.Content = strings.TrimSpace(wire.Content)
			}
		case api.MessageRoleAssistant:
			if len(awaitingRejection) != 0 {
				return renderRequest{}, errors.New("native generation: incomplete tool-call history")
			}
			if len(message.ToolCalls) > 0 {
				clear(pending)
			}
			for _, call := range message.ToolCalls {
				if _, duplicate := pending[call.ID]; duplicate || call.ID == "" || call.Name == "" || call.ArgsRef != nil {
					return renderRequest{}, errors.New("native generation: incomplete tool-call history")
				}
				item := renderCall{ID: pending.Add(call, false), Type: "function"}
				item.Function.Name = call.Name
				item.Function.Arguments = providerwire.ToolArgs(call.Args)
				if call.ArgsMalformed || call.ArgsTruncated {
					code := "TOOL_ARGS_MALFORMED"
					if call.ArgsTruncated {
						code = "TOOL_ARGS_TRUNCATED"
					}
					awaitingRejection[call.ID] = rejectedHistoryCall{assistantID: message.ID, name: call.Name, code: code}
					item.Function.Arguments = map[string]any{}
				}
				wire.ToolCalls = append(wire.ToolCalls, item)
			}
		case api.MessageRoleTool:
			if message.ToolResult == nil || message.ToolResult.Tool == "" {
				return renderRequest{}, errors.New("native generation: tool result has no tool identity")
			}
			id, paired := pending.Take(message.ToolResult)
			if !paired {
				continue
			}
			wire.ToolCallID = id
			wire.Name = message.ToolResult.Tool
			if wire.Content == "" {
				wire.Content = message.ToolResult.Content
			}
			if rejected, ok := awaitingRejection[message.ToolResult.ToolCallID]; ok {
				if !rejected.matches(message.ToolResult) {
					return renderRequest{}, errors.New("native generation: incomplete tool-call history")
				}
				// The template needs an argument object. Keep the original rejection
				// explicit so this cannot be mistaken for an accepted empty call.
				wire.Content = fmt.Sprintf("Host rejected this attempt before execution (%s); no arguments were accepted.\n%s", rejected.code, wire.Content)
				delete(awaitingRejection, message.ToolResult.ToolCallID)
			}
		default:
			return renderRequest{}, fmt.Errorf("native generation: unsupported message role %q", message.Role)
		}
		result.Messages = append(result.Messages, wire)
		if message.PromptCacheBreakpoint == api.PromptCacheTierStanding || message.PromptCacheBreakpoint == api.PromptCacheTierHistory {
			result.KnownPrefixMessages = len(result.Messages)
		}
		if message.PromptCacheBreakpoint == api.PromptCacheTierStanding {
			result.CheckpointMessages = len(result.Messages)
		}
	}
	if len(result.Messages) == 0 {
		return renderRequest{}, errors.New("native generation: empty conversation")
	}
	if len(awaitingRejection) != 0 {
		return renderRequest{}, errors.New("native generation: incomplete tool-call history")
	}
	return result, nil
}

func outputSchema(format *modelcall.ResponseFormat) (json.RawMessage, error) {
	if format == nil {
		return nil, nil
	}
	switch format.Type {
	case modelcall.ResponseFormatJSONObject:
		return json.RawMessage(`{"type":"object"}`), nil
	case modelcall.ResponseFormatJSONSchema:
		if len(format.Schema) == 0 || len(format.Schema) > 256<<10 || !json.Valid(format.Schema) {
			return nil, errors.New("native generation: invalid output schema")
		}
		return append(json.RawMessage(nil), format.Schema...), nil
	default:
		return nil, errors.New("native generation: unsupported response format")
	}
}
