package modelcall

import (
	"bytes"
	"encoding/json"
)

// WireDialect identifies the provider wire grammar used to strip only
// transport-defined cache markers at their exact grammar paths.
type WireDialect string

const (
	WireDialectUnknown       WireDialect = ""
	WireDialectAnthropic     WireDialect = "anthropic"
	WireDialectOpenAICompat  WireDialect = "openaicompat"
	WireDialectBedrock       WireDialect = "bedrock"
	WireDialectVertexExpress WireDialect = "vertexexpress"
	WireDialectOllama        WireDialect = "ollama"
)

// normalizedModelInputForPath canonicalizes a serialized model-input element
// while stripping only transport cache markers allowed at that exact dialect
// grammar path. Nested user data, tool schemas (input_schema / parameters /
// inputSchema), tool_use.input, tool_result.content, and tool arguments are
// never mutated.
func normalizedModelInputForPath(raw json.RawMessage, dialect WireDialect, fieldKey string) ([]byte, bool) {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	var value any
	if decoder.Decode(&value) != nil {
		return raw, true
	}
	cleaned, keep := stripTransportMarkersAtPath(value, dialect, fieldKey)
	if !keep {
		return nil, false
	}
	text, err := json.Marshal(cleaned)
	if err != nil {
		return raw, true
	}
	return text, true
}

func stripTransportMarkersAtPath(value any, dialect WireDialect, fieldKey string) (any, bool) {
	obj, ok := value.(map[string]any)
	if !ok {
		return value, true
	}
	switch dialect {
	case WireDialectAnthropic:
		return stripAnthropicElement(obj, fieldKey), true
	case WireDialectOpenAICompat:
		return stripOpenAICompatElement(obj, fieldKey), true
	case WireDialectBedrock:
		return stripBedrockElement(obj, fieldKey)
	case WireDialectVertexExpress, WireDialectOllama:
		// Neither dialect places inline cache markers inside model-input elements.
		return obj, true
	default:
		return stripDefaultDialectElement(obj, fieldKey)
	}
}

// Anthropic grammar paths:
// - tools[*].cache_control
// - system[*].cache_control
// - messages[*].content[*].cache_control
// Never strip inside tools[*].input_schema, tool_use.input, or tool_result.content.
func stripAnthropicElement(obj map[string]any, fieldKey string) map[string]any {
	switch fieldKey {
	case "tools", "system":
		delete(obj, "cache_control")
	case "messages":
		stripMessageContentKeys(obj, "cache_control")
	}
	return obj
}

// OpenAI-compat grammar paths:
// - messages[*].content[*].cache_control
// - messages[*].content[*].prompt_cache_breakpoint
// - input[*].content[*].cache_control / prompt_cache_breakpoint
// Never strip inside tools[*].function.parameters or tool call arguments.
func stripOpenAICompatElement(obj map[string]any, fieldKey string) map[string]any {
	switch fieldKey {
	case "messages", "input":
		stripMessageContentKeys(obj, "cache_control", "prompt_cache_breakpoint")
	}
	return obj
}

// Bedrock Converse grammar paths:
// - system[*] cachePoint blocks
// - messages[*].content[*] cachePoint blocks
// - toolConfig.tools[*] cachePoint blocks
// Never strip inside toolConfig.tools[*].toolSpec.inputSchema or toolUse.input.
func stripBedrockElement(obj map[string]any, fieldKey string) (any, bool) {
	switch fieldKey {
	case "system", "toolConfig":
		if isBedrockCachePointBlock(obj) {
			return nil, false
		}
	case "messages":
		if content, ok := obj["content"].([]any); ok {
			filtered := make([]any, 0, len(content))
			for _, item := range content {
				if block, ok := item.(map[string]any); ok && isBedrockCachePointBlock(block) {
					continue
				}
				filtered = append(filtered, item)
			}
			obj["content"] = filtered
		}
	}
	return obj, true
}

// stripDefaultDialectElement applies exact grammar-path rules when a caller
// records a wire body without specifying a dialect. It still never recurses
// into tool schemas, tool call inputs/arguments, or tool result contents.
func stripDefaultDialectElement(obj map[string]any, fieldKey string) (any, bool) {
	switch fieldKey {
	case "tools":
		delete(obj, "cache_control")
	case "toolConfig":
		if isBedrockCachePointBlock(obj) {
			return nil, false
		}
	case "system":
		if isBedrockCachePointBlock(obj) {
			return nil, false
		}
		delete(obj, "cache_control")
	case "messages", "input":
		if content, ok := obj["content"].([]any); ok {
			filtered := make([]any, 0, len(content))
			for _, item := range content {
				if block, ok := item.(map[string]any); ok {
					if isBedrockCachePointBlock(block) {
						continue
					}
					delete(block, "cache_control")
					delete(block, "prompt_cache_breakpoint")
					filtered = append(filtered, block)
					continue
				}
				filtered = append(filtered, item)
			}
			obj["content"] = filtered
		}
	}
	return obj, true
}

func stripMessageContentKeys(msg map[string]any, keys ...string) {
	content, ok := msg["content"].([]any)
	if !ok {
		return
	}
	for _, item := range content {
		block, ok := item.(map[string]any)
		if !ok {
			continue
		}
		for _, k := range keys {
			delete(block, k)
		}
	}
}

// isBedrockCachePointBlock reports whether obj is a Bedrock cachePoint content
// block (only carrying the cachePoint transport field, not text/tool/image data).
func isBedrockCachePointBlock(obj map[string]any) bool {
	if _, has := obj["cachePoint"]; !has {
		return false
	}
	return len(obj) == 1
}
