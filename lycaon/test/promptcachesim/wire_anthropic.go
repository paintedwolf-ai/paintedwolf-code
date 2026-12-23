package promptcachesim

import (
	"encoding/json"
	"fmt"
	"strings"
)

type anthropicWireRequest struct {
	Model        string                `json:"model"`
	Tools        []anthropicWireTool   `json:"tools,omitempty"`
	System       json.RawMessage       `json:"system,omitempty"`
	Messages     []anthropicWireMsg    `json:"messages,omitempty"`
	CacheControl *anthropicWireCacheCC `json:"cache_control,omitempty"`
	Thinking     json.RawMessage       `json:"thinking,omitempty"`
	ToolChoice   json.RawMessage       `json:"tool_choice,omitempty"`
	OutputConfig json.RawMessage       `json:"output_config,omitempty"`
	Temperature  *float64              `json:"temperature,omitempty"`
}

type anthropicWireTool struct {
	Name         string                `json:"name"`
	Description  string                `json:"description,omitempty"`
	InputSchema  json.RawMessage       `json:"input_schema,omitempty"`
	CacheControl *anthropicWireCacheCC `json:"cache_control,omitempty"`
}

type anthropicWireMsg struct {
	Role    string          `json:"role"`
	Content json.RawMessage `json:"content"`
}

type anthropicWireBlock struct {
	Type         string                `json:"type"`
	Text         string                `json:"text,omitempty"`
	ID           string                `json:"id,omitempty"`
	Name         string                `json:"name,omitempty"`
	Input        json.RawMessage       `json:"input,omitempty"`
	ToolUseID    string                `json:"tool_use_id,omitempty"`
	Content      json.RawMessage       `json:"content,omitempty"`
	Source       json.RawMessage       `json:"source,omitempty"`
	Thinking     string                `json:"thinking,omitempty"`
	Signature    string                `json:"signature,omitempty"`
	Data         string                `json:"data,omitempty"`
	CacheControl *anthropicWireCacheCC `json:"cache_control,omitempty"`
}

type anthropicWireCacheCC struct {
	Type string `json:"type"`
	TTL  string `json:"ttl,omitempty"`
}

// ParseAnthropicRequest parses a final serialized Anthropic Messages JSON body,
// computes collapsed tool-run lookback positions, and validates wire rules.
func ParseAnthropicRequest(rawJSON []byte, profile ResolvedProfile, counter UnitCounter, opts ParseOptions) (*ParsedRequest, error) {
	var wire anthropicWireRequest
	if err := json.Unmarshal(rawJSON, &wire); err != nil {
		return nil, fmt.Errorf("parse anthropic wire JSON: %w", err)
	}
	parsed := &ParsedRequest{
		Grammar:        GrammarAnthropicMessages,
		Model:          wire.Model,
		ControlsDigest: anthropicControlsDigest(wire),
	}

	// 1. Tools section (Anthropic prefix order: tools -> system -> messages).
	for _, tool := range wire.Tools {
		canonical, _ := json.Marshal(struct {
			Name        string          `json:"name"`
			Description string          `json:"description,omitempty"`
			InputSchema json.RawMessage `json:"input_schema,omitempty"`
		}{tool.Name, tool.Description, tool.InputSchema})
		toks, err := counter.Count(string(canonical))
		if err != nil {
			return nil, fmt.Errorf("count tool %q: %w", tool.Name, err)
		}
		pos := WirePosition{
			Section:        LocationTools,
			BlockType:      "tool",
			ContentHash:    sha256Hex(canonical),
			Tokens:         toks,
			LegalForMarker: profile.AllowsLocation(LocationTools),
		}
		appendAnthropicPosition(parsed, profile, pos, tool.CacheControl)
	}

	// 2. System section (string or array of content blocks).
	sysBlocks, err := decodeAnthropicBlocks(wire.System)
	if err != nil {
		return nil, fmt.Errorf("parse anthropic system: %w", err)
	}
	for _, blk := range sysBlocks {
		pos, err := buildAnthropicBlockPos(LocationSystem, blk, profile, counter)
		if err != nil {
			return nil, err
		}
		appendAnthropicPosition(parsed, profile, pos, blk.CacheControl)
	}

	// 3. Messages section.
	for _, msg := range wire.Messages {
		blocks, err := decodeAnthropicBlocks(msg.Content)
		if err != nil {
			return nil, fmt.Errorf("parse anthropic message (%s): %w", msg.Role, err)
		}
		for _, blk := range blocks {
			pos, err := buildAnthropicBlockPos(LocationMessages, blk, profile, counter)
			if err != nil {
				return nil, err
			}
			// Include message role in content hash so role changes break prefix match.
			pos.ContentHash = sha256Hex([]byte(msg.Role + ":" + pos.ContentHash))
			appendAnthropicPosition(parsed, profile, pos, blk.CacheControl)
		}
	}

	applyVolatileTail(parsed, opts)
	assignCollapsedIndices(parsed.Positions, profile.CollapseLikeToolRuns)

	// Top-level cache_control handling and validation.
	if wire.CacheControl != nil {
		marker, ok := validateAnthropicCacheControl(parsed, profile, wire.CacheControl, LocationTopLevel, -1)
		if ok {
			parsed.TopLevelMarker = &marker
			if len(parsed.Positions) > 0 && parsed.Positions[len(parsed.Positions)-1].Marker != nil {
				parsed.Violations = append(parsed.Violations, WireViolation{
					Code:     "duplicate_marker",
					Message:  "top-level cache_control duplicates marker on final content block",
					Position: len(parsed.Positions) - 1,
					Blocking: true,
				})
			}
			if !profile.AllowTopLevelVolatileTail && hasVolatileTail(parsed, opts) {
				parsed.Violations = append(parsed.Violations, WireViolation{
					Code:     "top_level_marker_covers_volatile_tail",
					Message:  "top-level cache_control covers volatile request tail",
					Position: len(parsed.Positions) - 1,
					Blocking: true,
				})
			}
		}
	}

	validateSlotAndTTLOrder(parsed, profile, true)
	return parsed, nil
}

func appendAnthropicPosition(parsed *ParsedRequest, profile ResolvedProfile, pos WirePosition, cc *anthropicWireCacheCC) {
	idx := len(parsed.Positions)
	parsed.TotalTokens += pos.Tokens
	if cc != nil {
		if !pos.LegalForMarker {
			parsed.Violations = append(parsed.Violations, WireViolation{
				Code:     "illegal_marker_position",
				Message:  fmt.Sprintf("cache_control is not allowed on %s block in %s", pos.BlockType, pos.Section),
				Position: idx,
				Blocking: true,
			})
		} else if marker, ok := validateAnthropicCacheControl(parsed, profile, cc, pos.Section, idx); ok {
			pos.Marker = &marker
			parsed.Markers = append(parsed.Markers, marker)
		}
	}
	parsed.Positions = append(parsed.Positions, pos)
}

func validateAnthropicCacheControl(parsed *ParsedRequest, profile ResolvedProfile, cc *anthropicWireCacheCC, loc MarkerLocation, posIdx int) (WireMarker, bool) {
	if cc.Type != "ephemeral" {
		parsed.Violations = append(parsed.Violations, WireViolation{
			Code:     "invalid_cache_control",
			Message:  fmt.Sprintf("unsupported cache_control type %q", cc.Type),
			Position: posIdx,
			Blocking: true,
		})
		return WireMarker{}, false
	}
	ttl := profile.TTL.DefaultTTL
	explicit := strings.TrimSpace(cc.TTL) != ""
	if explicit {
		parsedTTL, err := parseCacheTTLToken(cc.TTL)
		if err != nil || !profile.AllowsTTL(parsedTTL) {
			parsed.Violations = append(parsed.Violations, WireViolation{
				Code:     "invalid_ttl",
				Message:  fmt.Sprintf("unsupported cache_control ttl %q", cc.TTL),
				Position: posIdx,
				Blocking: true,
			})
			return WireMarker{}, false
		}
		ttl = parsedTTL
	}
	return WireMarker{
		TTL:           ttl,
		ExplicitTTL:   explicit,
		Kind:          "cache_control",
		Location:      loc,
		PositionIndex: posIdx,
	}, true
}

func buildAnthropicBlockPos(section MarkerLocation, blk anthropicWireBlock, profile ResolvedProfile, counter UnitCounter) (WirePosition, error) {
	text := anthropicBlockText(blk)
	toks, err := counter.Count(text)
	if err != nil {
		return WirePosition{}, fmt.Errorf("count anthropic %s block: %w", blk.Type, err)
	}
	canonical, _ := json.Marshal(struct {
		Type      string          `json:"type"`
		Text      string          `json:"text,omitempty"`
		ID        string          `json:"id,omitempty"`
		Name      string          `json:"name,omitempty"`
		Input     json.RawMessage `json:"input,omitempty"`
		ToolUseID string          `json:"tool_use_id,omitempty"`
		Content   json.RawMessage `json:"content,omitempty"`
		Source    json.RawMessage `json:"source,omitempty"`
		Thinking  string          `json:"thinking,omitempty"`
		Signature string          `json:"signature,omitempty"`
		Data      string          `json:"data,omitempty"`
	}{
		blk.Type, blk.Text, blk.ID, blk.Name, blk.Input,
		blk.ToolUseID, blk.Content, blk.Source, blk.Thinking, blk.Signature, blk.Data,
	})
	legal := profile.AllowsLocation(section)
	if profile.DisallowThinkingMarker && (blk.Type == "thinking" || blk.Type == "redacted_thinking") {
		legal = false
	}
	collapsed := ""
	if blk.Type == "tool_use" || blk.Type == "tool_result" {
		collapsed = blk.Type
	}
	return WirePosition{
		Section:        section,
		BlockType:      blk.Type,
		CollapsedKind:  collapsed,
		ContentHash:    sha256Hex(canonical),
		Tokens:         toks,
		LegalForMarker: legal,
	}, nil
}

func anthropicBlockText(blk anthropicWireBlock) string {
	switch blk.Type {
	case "text":
		return blk.Text
	case "thinking":
		return blk.Thinking
	case "redacted_thinking":
		return blk.Data
	case "tool_use":
		return blk.Name + ":" + string(blk.Input)
	case "tool_result":
		var s string
		if json.Unmarshal(blk.Content, &s) == nil {
			return s
		}
		return string(blk.Content)
	default:
		return string(blk.Source) + blk.Text
	}
}

func decodeAnthropicBlocks(raw json.RawMessage) ([]anthropicWireBlock, error) {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return nil, nil
	}
	if strings.HasPrefix(trimmed, "\"") {
		var s string
		if err := json.Unmarshal(raw, &s); err != nil {
			return nil, err
		}
		return []anthropicWireBlock{{Type: "text", Text: s}}, nil
	}
	var blocks []anthropicWireBlock
	if err := json.Unmarshal(raw, &blocks); err != nil {
		return nil, err
	}
	return blocks, nil
}

func anthropicControlsDigest(wire anthropicWireRequest) string {
	raw, _ := json.Marshal(struct {
		Model        string          `json:"model"`
		Thinking     json.RawMessage `json:"thinking,omitempty"`
		ToolChoice   json.RawMessage `json:"tool_choice,omitempty"`
		OutputConfig json.RawMessage `json:"output_config,omitempty"`
		Temperature  *float64        `json:"temperature,omitempty"`
	}{wire.Model, wire.Thinking, wire.ToolChoice, wire.OutputConfig, wire.Temperature})
	return sha256Hex(raw)
}
