package promptcachesim

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
)

type openaiWireRequest struct {
	Model                string              `json:"model"`
	Messages             []openaiWireMessage `json:"messages"`
	Tools                []json.RawMessage   `json:"tools,omitempty"`
	ToolChoice           json.RawMessage     `json:"tool_choice,omitempty"`
	Temperature          *float64            `json:"temperature,omitempty"`
	ReasoningEffort      string              `json:"reasoning_effort,omitempty"`
	Thinking             json.RawMessage     `json:"thinking,omitempty"`
	Reasoning            json.RawMessage     `json:"reasoning,omitempty"`
	ResponseFormat       json.RawMessage     `json:"response_format,omitempty"`
	PromptCacheKey       string              `json:"prompt_cache_key,omitempty"`
	PromptCacheRetention string              `json:"prompt_cache_retention,omitempty"`
	CacheControl         *openaiWireCacheCC  `json:"cache_control,omitempty"`
}

type openaiWireMessage struct {
	Role             string              `json:"role"`
	Content          json.RawMessage     `json:"content,omitempty"`
	ToolCalls        []openaiWireToolCal `json:"tool_calls,omitempty"`
	ToolCallID       string              `json:"tool_call_id,omitempty"`
	Reasoning        string              `json:"reasoning,omitempty"`
	ReasoningContent string              `json:"reasoning_content,omitempty"`
	ReasoningDetails []json.RawMessage   `json:"reasoning_details,omitempty"`
}

type openaiWireToolCal struct {
	Index        *int               `json:"index,omitempty"`
	ID           string             `json:"id,omitempty"`
	Type         string             `json:"type,omitempty"`
	Function     openaiWireFunction `json:"function"`
	ExtraContent json.RawMessage    `json:"extra_content,omitempty"`
}

type openaiWireFunction struct {
	Name      string `json:"name,omitempty"`
	Arguments string `json:"arguments,omitempty"`
}

type openaiWirePart struct {
	Type                  string                `json:"type"`
	Text                  string                `json:"text,omitempty"`
	ImageURL              json.RawMessage       `json:"image_url,omitempty"`
	PromptCacheBreakpoint *openaiWireBreakpoint `json:"prompt_cache_breakpoint,omitempty"`
	CacheControl          *openaiWireCacheCC    `json:"cache_control,omitempty"`
}

type openaiWireBreakpoint struct {
	Mode string `json:"mode"`
}

type openaiWireCacheCC struct {
	Type string `json:"type"`
}

// ParseOpenAIRequest parses a final serialized OpenAI-compatible wire JSON body
// and HTTP headers (OpenAI, OpenRouter, Fireworks, LiteLLM, Azure, proxies),
// validating cache controls, affinity headers, and explicit breakpoint markers.
func ParseOpenAIRequest(rawJSON []byte, headers http.Header, profile ResolvedProfile, counter UnitCounter, opts ParseOptions) (*ParsedRequest, error) {
	var wire openaiWireRequest
	if err := json.Unmarshal(rawJSON, &wire); err != nil {
		return nil, fmt.Errorf("parse openai wire JSON: %w", err)
	}
	parsed := &ParsedRequest{
		Grammar:              GrammarOpenAIChat,
		Model:                wire.Model,
		ControlsDigest:       openaiControlsDigest(wire),
		PromptCacheKey:       wire.PromptCacheKey,
		PromptCacheRetention: wire.PromptCacheRetention,
	}

	if hName := strings.TrimSpace(profile.Policy.AffinityHeader); hName != "" {
		parsed.AffinityHeader = hName
		if headers != nil {
			parsed.AffinityValue = strings.TrimSpace(headers.Get(hName))
		}
	}

	for _, rawTool := range wire.Tools {
		toks, err := counter.Count(string(rawTool))
		if err != nil {
			return nil, fmt.Errorf("count openai tool: %w", err)
		}
		parsed.TotalTokens += toks
		parsed.Positions = append(parsed.Positions, WirePosition{
			Section:     LocationTools,
			BlockType:   "tool",
			FramingKey:  sha256Hex([]byte("tools|tool")),
			ContentHash: sha256Hex(rawTool),
			RawText:     string(rawTool),
			Tokens:      toks,
		})
	}

	for _, msg := range wire.Messages {
		if err := parseOpenAIMessage(parsed, msg, profile, counter); err != nil {
			return nil, err
		}
	}

	applyVolatileTail(parsed, opts)
	assignCollapsedIndices(parsed.Positions, false)
	validateOpenAIControls(parsed, wire, profile, opts)
	return parsed, nil
}

func parseOpenAIMessage(parsed *ParsedRequest, msg openaiWireMessage, profile ResolvedProfile, counter UnitCounter) error {
	loc := LocationMessages
	if msg.Role == "system" || msg.Role == "developer" {
		loc = LocationSystem
	}

	// 1. Assistant reasoning fields if present.
	if msg.Reasoning != "" || msg.ReasoningContent != "" || len(msg.ReasoningDetails) > 0 {
		canonical, _ := json.Marshal(struct {
			Role             string            `json:"role"`
			Reasoning        string            `json:"reasoning,omitempty"`
			ReasoningContent string            `json:"reasoning_content,omitempty"`
			ReasoningDetails []json.RawMessage `json:"reasoning_details,omitempty"`
		}{msg.Role, msg.Reasoning, msg.ReasoningContent, msg.ReasoningDetails})
		toks, err := counter.Count(string(canonical))
		if err != nil {
			return fmt.Errorf("count openai reasoning: %w", err)
		}
		parsed.TotalTokens += toks
		parsed.Positions = append(parsed.Positions, WirePosition{
			Section:     loc,
			BlockType:   "reasoning",
			FramingKey:  sha256Hex([]byte(string(loc) + "|" + msg.Role + "|reasoning")),
			ContentHash: sha256Hex(canonical),
			RawText:     string(canonical),
			Tokens:      toks,
		})
	}

	// 2. Message content (string or array of parts) when present.
	trimmed := strings.TrimSpace(string(msg.Content))
	if trimmed != "" && trimmed != "null" {
		if strings.HasPrefix(trimmed, "\"") {
			var text string
			if err := json.Unmarshal(msg.Content, &text); err != nil {
				return fmt.Errorf("parse openai string content: %w", err)
			}
			if text != "" || len(msg.ToolCalls) == 0 {
				toks, err := counter.Count(text)
				if err != nil {
					return fmt.Errorf("count openai message text: %w", err)
				}
				parsed.TotalTokens += toks
				parsed.Positions = append(parsed.Positions, WirePosition{
					Section:        loc,
					BlockType:      "text",
					FramingKey:     sha256Hex([]byte(string(loc) + "|" + msg.Role + "|" + msg.ToolCallID + "|text")),
					ContentHash:    sha256Hex([]byte(msg.Role + ":" + msg.ToolCallID + ":text:" + text)),
					RawText:        text,
					Tokens:         toks,
					LegalForMarker: profile.AllowsLocation(loc),
				})
			}
		} else {
			var parts []openaiWirePart
			if err := json.Unmarshal(msg.Content, &parts); err != nil {
				return fmt.Errorf("parse openai content parts: %w", err)
			}
			for _, part := range parts {
				if err := appendOpenAIPart(parsed, msg, loc, part, profile, counter); err != nil {
					return err
				}
			}
		}
	}

	// 3. Always process tool_calls alongside any content (including "" or non-empty text).
	for _, tc := range msg.ToolCalls {
		canonical, _ := json.Marshal(struct {
			Role         string             `json:"role"`
			ID           string             `json:"id,omitempty"`
			Type         string             `json:"type,omitempty"`
			Function     openaiWireFunction `json:"function"`
			ExtraContent json.RawMessage    `json:"extra_content,omitempty"`
		}{msg.Role, tc.ID, tc.Type, tc.Function, tc.ExtraContent})
		toks, err := counter.Count(string(canonical))
		if err != nil {
			return fmt.Errorf("count openai tool_call %q: %w", tc.Function.Name, err)
		}
		parsed.TotalTokens += toks
		parsed.Positions = append(parsed.Positions, WirePosition{
			Section:     loc,
			BlockType:   "tool_call",
			FramingKey:  sha256Hex([]byte(string(loc) + "|" + msg.Role + "|tool_call|" + tc.ID + "|" + tc.Function.Name)),
			ContentHash: sha256Hex(canonical),
			RawText:     string(canonical),
			Tokens:      toks,
		})
	}
	return nil
}

func appendOpenAIPart(parsed *ParsedRequest, msg openaiWireMessage, loc MarkerLocation, part openaiWirePart, profile ResolvedProfile, counter UnitCounter) error {
	text := part.Text
	if text == "" && len(part.ImageURL) > 0 {
		text = string(part.ImageURL)
	}
	toks, err := counter.Count(text)
	if err != nil {
		return fmt.Errorf("count openai part (%s): %w", part.Type, err)
	}
	canonical, _ := json.Marshal(struct {
		Role       string          `json:"role"`
		ToolCallID string          `json:"tool_call_id,omitempty"`
		Type       string          `json:"type"`
		Text       string          `json:"text,omitempty"`
		ImageURL   json.RawMessage `json:"image_url,omitempty"`
	}{msg.Role, msg.ToolCallID, part.Type, part.Text, part.ImageURL})
	idx := len(parsed.Positions)
	pos := WirePosition{
		Section:        loc,
		BlockType:      part.Type,
		FramingKey:     sha256Hex([]byte(string(loc) + "|" + msg.Role + "|" + msg.ToolCallID + "|" + part.Type)),
		ContentHash:    sha256Hex(canonical),
		RawText:        text,
		Tokens:         toks,
		LegalForMarker: profile.AllowsLocation(loc),
	}
	parsed.TotalTokens += toks
	attachOpenAIPartMarkers(parsed, &pos, part, profile, idx)
	parsed.Positions = append(parsed.Positions, pos)
	return nil
}
