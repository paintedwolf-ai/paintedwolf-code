package promptcachesim

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"

	"github.com/lycaon/lycaon/internal/llm/providerprofile"
)

type openaiWireRequest struct {
	Model                string                `json:"model"`
	Messages             []openaiWireMessage   `json:"messages"`
	Tools                []json.RawMessage     `json:"tools,omitempty"`
	ToolChoice           json.RawMessage       `json:"tool_choice,omitempty"`
	Temperature          *float64              `json:"temperature,omitempty"`
	ReasoningEffort      string                `json:"reasoning_effort,omitempty"`
	Thinking             json.RawMessage       `json:"thinking,omitempty"`
	Reasoning            json.RawMessage       `json:"reasoning,omitempty"`
	ResponseFormat       json.RawMessage       `json:"response_format,omitempty"`
	PromptCacheKey       string                `json:"prompt_cache_key,omitempty"`
	PromptCacheRetention string                `json:"prompt_cache_retention,omitempty"`
	CacheControl         *openaiWireCacheCC    `json:"cache_control,omitempty"`
}

type openaiWireMessage struct {
	Role       string            `json:"role"`
	Content    json.RawMessage   `json:"content,omitempty"`
	ToolCalls  []json.RawMessage `json:"tool_calls,omitempty"`
	ToolCallID string            `json:"tool_call_id,omitempty"`
}

type openaiWirePart struct {
	Type                  string                  `json:"type"`
	Text                  string                  `json:"text,omitempty"`
	ImageURL              json.RawMessage         `json:"image_url,omitempty"`
	PromptCacheBreakpoint *openaiWireBreakpoint   `json:"prompt_cache_breakpoint,omitempty"`
	CacheControl          *openaiWireCacheCC      `json:"cache_control,omitempty"`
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

	// Tools prefix.
	for _, rawTool := range wire.Tools {
		toks, err := counter.Count(string(rawTool))
		if err != nil {
			return nil, fmt.Errorf("count openai tool: %w", err)
		}
		parsed.TotalTokens += toks
		parsed.Positions = append(parsed.Positions, WirePosition{
			Section:     LocationTools,
			BlockType:   "tool",
			ContentHash: sha256Hex(rawTool),
			Tokens:      toks,
		})
	}

	// Messages prefix.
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
	trimmed := strings.TrimSpace(string(msg.Content))
	if trimmed == "" || trimmed == "null" {
		if len(msg.ToolCalls) > 0 {
			raw, _ := json.Marshal(msg.ToolCalls)
			toks, err := counter.Count(string(raw))
			if err != nil {
				return fmt.Errorf("count openai tool_calls: %w", err)
			}
			parsed.TotalTokens += toks
			parsed.Positions = append(parsed.Positions, WirePosition{
				Section:     loc,
				BlockType:   "tool_calls",
				ContentHash: sha256Hex([]byte(msg.Role + ":tool_calls:" + string(raw))),
				Tokens:      toks,
			})
		}
		return nil
	}
	if strings.HasPrefix(trimmed, "\"") {
		var text string
		if err := json.Unmarshal(msg.Content, &text); err != nil {
			return fmt.Errorf("parse openai string content: %w", err)
		}
		toks, err := counter.Count(text)
		if err != nil {
			return fmt.Errorf("count openai message text: %w", err)
		}
		parsed.TotalTokens += toks
		parsed.Positions = append(parsed.Positions, WirePosition{
			Section:        loc,
			BlockType:      "text",
			ContentHash:    sha256Hex([]byte(msg.Role + ":" + msg.ToolCallID + ":text:" + text)),
			Tokens:         toks,
			LegalForMarker: profile.AllowsLocation(loc),
		})
		return nil
	}
	var parts []openaiWirePart
	if err := json.Unmarshal(msg.Content, &parts); err != nil {
		return fmt.Errorf("parse openai content parts: %w", err)
	}
	for _, part := range parts {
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
			ContentHash:    sha256Hex(canonical),
			Tokens:         toks,
			LegalForMarker: profile.AllowsLocation(loc),
		}
		parsed.TotalTokens += toks
		attachOpenAIPartMarkers(parsed, &pos, part, profile, idx)
		parsed.Positions = append(parsed.Positions, pos)
	}
	return nil
}

func attachOpenAIPartMarkers(parsed *ParsedRequest, pos *WirePosition, part openaiWirePart, profile ResolvedProfile, idx int) {
	hasBP := part.PromptCacheBreakpoint != nil
	hasCC := part.CacheControl != nil
	if hasBP && hasCC {
		parsed.Violations = append(parsed.Violations, WireViolation{
			Code:     "duplicate_marker",
			Message:  "part carries both prompt_cache_breakpoint and cache_control",
			Position: idx,
			Blocking: true,
		})
		return
	}
	if hasBP {
		if part.PromptCacheBreakpoint.Mode != "explicit" {
			parsed.Violations = append(parsed.Violations, WireViolation{
				Code:     "invalid_marker_kind",
				Message:  fmt.Sprintf("prompt_cache_breakpoint mode %q must be \"explicit\"", part.PromptCacheBreakpoint.Mode),
				Position: idx,
				Blocking: true,
			})
			return
		}
		if profile.Policy.Marker != providerprofile.PromptCacheMarkerBreakpoint {
			parsed.Violations = append(parsed.Violations, WireViolation{
				Code:     "unexpected_marker_kind",
				Message:  fmt.Sprintf("profile %q expects marker %q, got prompt_cache_breakpoint", profile.RouteProfile, profile.Policy.Marker),
				Position: idx,
				Blocking: true,
			})
			return
		}
		m := WireMarker{Kind: "prompt_cache_breakpoint", Location: pos.Section, PositionIndex: idx}
		pos.Marker = &m
		parsed.Markers = append(parsed.Markers, m)
	}
	if hasCC {
		if part.CacheControl.Type != "ephemeral" {
			parsed.Violations = append(parsed.Violations, WireViolation{
				Code:     "invalid_marker_kind",
				Message:  fmt.Sprintf("cache_control type %q must be \"ephemeral\"", part.CacheControl.Type),
				Position: idx,
				Blocking: true,
			})
			return
		}
		if profile.Policy.Marker != providerprofile.PromptCacheMarkerCacheControl &&
			profile.Policy.Marker != providerprofile.PromptCacheMarkerCatalog {
			parsed.Violations = append(parsed.Violations, WireViolation{
				Code:     "unexpected_marker_kind",
				Message:  fmt.Sprintf("profile %q expects marker %q, got cache_control", profile.RouteProfile, profile.Policy.Marker),
				Position: idx,
				Blocking: true,
			})
			return
		}
		m := WireMarker{Kind: "cache_control", Location: pos.Section, PositionIndex: idx}
		pos.Marker = &m
		parsed.Markers = append(parsed.Markers, m)
	}
}

func validateOpenAIControls(parsed *ParsedRequest, wire openaiWireRequest, profile ResolvedProfile, opts ParseOptions) {
	if profile.MaxSlots > 0 && len(parsed.Markers) > profile.MaxSlots {
		parsed.Violations = append(parsed.Violations, WireViolation{
			Code:     "slot_limit_exceeded",
			Message:  fmt.Sprintf("request uses %d explicit markers, exceeding limit %d", len(parsed.Markers), profile.MaxSlots),
			Position: -1,
			Blocking: true,
		})
	}
	if wire.CacheControl != nil {
		if wire.CacheControl.Type != "ephemeral" {
			parsed.Violations = append(parsed.Violations, WireViolation{
				Code:     "invalid_cache_control",
				Message:  fmt.Sprintf("top-level cache_control type %q must be \"ephemeral\"", wire.CacheControl.Type),
				Position: -1,
				Blocking: true,
			})
		} else {
			m := WireMarker{Kind: "cache_control", Location: LocationTopLevel, PositionIndex: -1}
			parsed.TopLevelMarker = &m
			// Decision 001: omit top-level marker covering a volatile tail even on
			// marker-capable automatic proxy routes.
			if !profile.AllowTopLevelVolatileTail && hasVolatileTail(parsed, opts) {
				parsed.Violations = append(parsed.Violations, WireViolation{
					Code:     "top_level_marker_covers_volatile_tail",
					Message:  "top-level cache_control covers volatile request tail on proxy route",
					Position: len(parsed.Positions) - 1,
					Blocking: true,
				})
			}
		}
	}
	if profile.Policy.Retention != "" && wire.PromptCacheRetention != "" && wire.PromptCacheRetention != profile.Policy.Retention {
		parsed.Violations = append(parsed.Violations, WireViolation{
			Code:     "retention_mismatch",
			Message:  fmt.Sprintf("prompt_cache_retention %q does not match policy %q", wire.PromptCacheRetention, profile.Policy.Retention),
			Position: -1,
			Blocking: false,
		})
	}
}

func openaiControlsDigest(wire openaiWireRequest) string {
	raw, _ := json.Marshal(struct {
		Model           string          `json:"model"`
		ToolChoice      json.RawMessage `json:"tool_choice,omitempty"`
		Temperature     *float64        `json:"temperature,omitempty"`
		ReasoningEffort string          `json:"reasoning_effort,omitempty"`
		Thinking        json.RawMessage `json:"thinking,omitempty"`
		Reasoning       json.RawMessage `json:"reasoning,omitempty"`
		ResponseFormat  json.RawMessage `json:"response_format,omitempty"`
	}{
		wire.Model, wire.ToolChoice, wire.Temperature, wire.ReasoningEffort,
		wire.Thinking, wire.Reasoning, wire.ResponseFormat,
	})
	return sha256Hex(raw)
}
