package promptcachesim

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
)

type vertexWireRequest struct {
	Tools             []json.RawMessage   `json:"tools,omitempty"`
	SystemInstruction *vertexWireContent  `json:"systemInstruction,omitempty"`
	Contents          []vertexWireContent `json:"contents,omitempty"`
	GenerationConfig  json.RawMessage     `json:"generationConfig,omitempty"`
	ToolConfig        json.RawMessage     `json:"toolConfig,omitempty"`
}

type vertexWireContent struct {
	Role  string           `json:"role,omitempty"`
	Parts []vertexWirePart `json:"parts,omitempty"`
}

type vertexWirePart struct {
	Text             string          `json:"text,omitempty"`
	InlineData       json.RawMessage `json:"inlineData,omitempty"`
	FunctionCall     json.RawMessage `json:"functionCall,omitempty"`
	FunctionResponse json.RawMessage `json:"functionResponse,omitempty"`
	Thought          bool            `json:"thought,omitempty"`
}

// ParseVertexExpressRequest parses a serialized Vertex Express generateContent
// JSON body and validates that marker-free implicit caching emits zero markers.
func ParseVertexExpressRequest(rawJSON []byte, profile ResolvedProfile, counter UnitCounter, opts ParseOptions) (*ParsedRequest, error) {
	var wire vertexWireRequest
	if err := json.Unmarshal(rawJSON, &wire); err != nil {
		return nil, fmt.Errorf("parse vertex express wire JSON: %w", err)
	}
	parsed := &ParsedRequest{
		Grammar:        GrammarVertexGenerateContent,
		Model:          profile.Model,
		ControlsDigest: sha256Hex(append(append([]byte(profile.Model+":"), wire.GenerationConfig...), wire.ToolConfig...)),
	}
	checkNoRawCacheMarkers(parsed, rawJSON)

	for _, rawTool := range wire.Tools {
		toks, err := counter.Count(string(rawTool))
		if err != nil {
			return nil, fmt.Errorf("count vertex tool: %w", err)
		}
		parsed.TotalTokens += toks
		parsed.Positions = append(parsed.Positions, WirePosition{
			Section:     LocationTools,
			BlockType:   "tool",
			ContentHash: sha256Hex(rawTool),
			Tokens:      toks,
		})
	}
	if wire.SystemInstruction != nil {
		if err := appendVertexParts(parsed, LocationSystem, "system", wire.SystemInstruction.Parts, counter); err != nil {
			return nil, err
		}
	}
	for _, content := range wire.Contents {
		if err := appendVertexParts(parsed, LocationMessages, content.Role, content.Parts, counter); err != nil {
			return nil, err
		}
	}

	applyVolatileTail(parsed, opts)
	assignCollapsedIndices(parsed.Positions, false)
	return parsed, nil
}

func appendVertexParts(parsed *ParsedRequest, section MarkerLocation, role string, parts []vertexWirePart, counter UnitCounter) error {
	for _, part := range parts {
		blockType, text := vertexPartText(part)
		toks, err := counter.Count(text)
		if err != nil {
			return fmt.Errorf("count vertex %s part: %w", blockType, err)
		}
		canonical, _ := json.Marshal(struct {
			Role string         `json:"role"`
			Part vertexWirePart `json:"part"`
		}{role, part})
		parsed.TotalTokens += toks
		parsed.Positions = append(parsed.Positions, WirePosition{
			Section:     section,
			BlockType:   blockType,
			ContentHash: sha256Hex(canonical),
			Tokens:      toks,
		})
	}
	return nil
}

func vertexPartText(p vertexWirePart) (string, string) {
	switch {
	case len(p.FunctionCall) > 0:
		return "function_call", string(p.FunctionCall)
	case len(p.FunctionResponse) > 0:
		return "function_response", string(p.FunctionResponse)
	case len(p.InlineData) > 0:
		return "inline_data", string(p.InlineData)
	default:
		return "text", p.Text
	}
}

type ollamaWireRequest struct {
	Model     string              `json:"model"`
	Messages  []ollamaWireMessage `json:"messages"`
	Tools     []json.RawMessage   `json:"tools,omitempty"`
	KeepAlive string              `json:"keep_alive,omitempty"`
	Options   json.RawMessage     `json:"options,omitempty"`
	Think     json.RawMessage     `json:"think,omitempty"`
	Format    json.RawMessage     `json:"format,omitempty"`
}

type ollamaWireMessage struct {
	Role      string            `json:"role"`
	Content   string            `json:"content,omitempty"`
	Thinking  string            `json:"thinking,omitempty"`
	Images    []string          `json:"images,omitempty"`
	ToolCalls []json.RawMessage `json:"tool_calls,omitempty"`
	ToolName  string            `json:"tool_name,omitempty"`
}

// ParseOllamaRequest parses a serialized Ollama /api/chat JSON body, captures
// keep_alive, and validates that local_kv routes emit zero wire cache markers.
func ParseOllamaRequest(rawJSON []byte, profile ResolvedProfile, counter UnitCounter, opts ParseOptions) (*ParsedRequest, error) {
	var wire ollamaWireRequest
	if err := json.Unmarshal(rawJSON, &wire); err != nil {
		return nil, fmt.Errorf("parse ollama wire JSON: %w", err)
	}
	model := wire.Model
	if model == "" {
		model = profile.Model
	}
	ctrl, _ := json.Marshal(struct {
		Model   string          `json:"model"`
		Options json.RawMessage `json:"options,omitempty"`
		Think   json.RawMessage `json:"think,omitempty"`
		Format  json.RawMessage `json:"format,omitempty"`
	}{model, wire.Options, wire.Think, wire.Format})
	parsed := &ParsedRequest{
		Grammar:        GrammarOllamaChat,
		Model:          model,
		ControlsDigest: sha256Hex(ctrl),
		KeepAlive:      wire.KeepAlive,
	}
	checkNoRawCacheMarkers(parsed, rawJSON)

	for _, rawTool := range wire.Tools {
		toks, err := counter.Count(string(rawTool))
		if err != nil {
			return nil, fmt.Errorf("count ollama tool: %w", err)
		}
		parsed.TotalTokens += toks
		parsed.Positions = append(parsed.Positions, WirePosition{
			Section:     LocationTools,
			BlockType:   "tool",
			ContentHash: sha256Hex(rawTool),
			Tokens:      toks,
		})
	}
	for _, msg := range wire.Messages {
		loc := LocationMessages
		if msg.Role == "system" {
			loc = LocationSystem
		}
		canonical, _ := json.Marshal(msg)
		text := msg.Content
		if text == "" && len(msg.ToolCalls) > 0 {
			raw, _ := json.Marshal(msg.ToolCalls)
			text = string(raw)
		}
		toks, err := counter.Count(text)
		if err != nil {
			return nil, fmt.Errorf("count ollama message (%s): %w", msg.Role, err)
		}
		blockType := "text"
		if len(msg.ToolCalls) > 0 {
			blockType = "tool_calls"
		}
		parsed.TotalTokens += toks
		parsed.Positions = append(parsed.Positions, WirePosition{
			Section:     loc,
			BlockType:   blockType,
			ContentHash: sha256Hex(canonical),
			Tokens:      toks,
		})
	}

	applyVolatileTail(parsed, opts)
	assignCollapsedIndices(parsed.Positions, false)
	return parsed, nil
}

func checkNoRawCacheMarkers(parsed *ParsedRequest, rawJSON []byte) {
	dec := json.NewDecoder(bytes.NewReader(rawJSON))
	dec.UseNumber()
	var root any
	if err := dec.Decode(&root); err != nil {
		parsed.Violations = append(parsed.Violations, WireViolation{
			Code:     "unreadable_wire_body",
			Message:  fmt.Sprintf("marker-free grammar %s wire body could not be decoded: %v", parsed.Grammar, err),
			Position: -1,
			Blocking: true,
		})
		return
	}
	if err := dec.Decode(&struct{}{}); err != io.EOF {
		parsed.Violations = append(parsed.Violations, WireViolation{
			Code:     "unreadable_wire_body",
			Message:  fmt.Sprintf("marker-free grammar %s wire body has trailing data after JSON root", parsed.Grammar),
			Position: -1,
			Blocking: true,
		})
		return
	}
	forbidden := map[string]bool{
		"cache_control":           true,
		"cachePoint":              true,
		"prompt_cache_breakpoint": true,
		"prompt_cache_key":        true,
		"prompt_cache_retention":  true,
	}
	found := map[string]bool{}
	var walk func(v any)
	walk = func(v any) {
		switch node := v.(type) {
		case map[string]any:
			for k, child := range node {
				if forbidden[k] {
					found[k] = true
				}
				walk(child)
			}
		case []any:
			for _, elem := range node {
				walk(elem)
			}
		}
	}
	walk(root)
	for _, name := range []string{
		"cache_control",
		"cachePoint",
		"prompt_cache_breakpoint",
		"prompt_cache_key",
		"prompt_cache_retention",
	} {
		if found[name] {
			parsed.Violations = append(parsed.Violations, WireViolation{
				Code:     "unexpected_marker",
				Message:  fmt.Sprintf("marker-free grammar %s emitted forbidden field %q", parsed.Grammar, name),
				Position: -1,
				Blocking: true,
			})
		}
	}
}
