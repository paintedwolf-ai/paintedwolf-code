package providerwire

import (
	"github.com/lycaon/lycaon/internal/llm/transcript"
	"github.com/lycaon/lycaon/internal/tools"
)

func ProjectToolMetaForModel(meta tools.ToolMeta) tools.ToolMeta {
	if !meta.UntrustedMetadata {
		return meta
	}
	meta.Description = transcript.LabelToolMetadata(meta.Description)
	meta.ArgsSchema = markToolSchemaAnnotations(meta.ArgsSchema)
	return meta
}

// markToolSchemaAnnotations walks a JSON Schema object by keyword position:
// annotation strings are labeled, sub-schema maps/lists are walked recursively
// (so parameter names like "examples" are not confused with schema keywords),
// and literal data keywords ("enum", "const", "default", "examples") are
// deep-cloned untouched so accepted tool values are never altered.
func markToolSchemaAnnotations(schema map[string]any) map[string]any {
	if schema == nil {
		return nil
	}
	out := make(map[string]any, len(schema))
	for key, value := range schema {
		switch key {
		case "description", "title", "$comment":
			if text, ok := value.(string); ok {
				out[key] = transcript.LabelToolMetadata(text)
				continue
			}
			out[key] = cloneSchemaLiteral(value)
		case "enum", "const", "default", "examples":
			out[key] = cloneSchemaLiteral(value)
		case "properties", "patternProperties", "$defs", "definitions", "dependentSchemas", "dependencies":
			out[key] = markNamedSubSchemas(value)
		case "allOf", "anyOf", "oneOf", "prefixItems":
			out[key] = markSubSchemaList(value)
		case "items", "additionalItems", "additionalProperties",
			"unevaluatedItems", "unevaluatedProperties",
			"contains", "propertyNames", "not", "if", "then", "else", "contentSchema":
			out[key] = markSubSchemaOrList(value)
		default:
			out[key] = cloneSchemaLiteral(value)
		}
	}
	return out
}

func markNamedSubSchemas(value any) any {
	m, ok := value.(map[string]any)
	if !ok {
		return cloneSchemaLiteral(value)
	}
	out := make(map[string]any, len(m))
	for name, raw := range m {
		if sub, isMap := raw.(map[string]any); isMap {
			out[name] = markToolSchemaAnnotations(sub)
		} else {
			out[name] = cloneSchemaLiteral(raw)
		}
	}
	return out
}

func markSubSchemaList(value any) any {
	list, ok := value.([]any)
	if !ok {
		return cloneSchemaLiteral(value)
	}
	out := make([]any, len(list))
	for i, elem := range list {
		if sub, isMap := elem.(map[string]any); isMap {
			out[i] = markToolSchemaAnnotations(sub)
		} else {
			out[i] = cloneSchemaLiteral(elem)
		}
	}
	return out
}

func markSubSchemaOrList(value any) any {
	switch typed := value.(type) {
	case map[string]any:
		return markToolSchemaAnnotations(typed)
	case []any:
		return markSubSchemaList(typed)
	default:
		return cloneSchemaLiteral(value)
	}
}

func cloneSchemaLiteral(value any) any {
	switch typed := value.(type) {
	case map[string]any:
		out := make(map[string]any, len(typed))
		for k, v := range typed {
			out[k] = cloneSchemaLiteral(v)
		}
		return out
	case []any:
		out := make([]any, len(typed))
		for i := range typed {
			out[i] = cloneSchemaLiteral(typed[i])
		}
		return out
	default:
		return value
	}
}
