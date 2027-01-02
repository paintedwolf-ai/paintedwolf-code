package argdiag

import (
	"sort"
	"strings"
)

// Outline renders a schema's members and nesting in one line: object
// members sorted, `?` after optional ones, `[…]` around array items, `a|b` for
// declared enum values, and `; need …` when an object requires one of several
// field combinations via `anyOf`.
func Outline(schema map[string]any) string {
	return outlineNode(schema, 0)
}

func outlineNode(schema map[string]any, depth int) string {
	if schema == nil {
		return ""
	}
	if props := declaredProperties(schema); len(props) > 0 {
		required := map[string]bool{}
		if list, ok := schema["required"].([]any); ok {
			for _, v := range list {
				if name, ok := v.(string); ok {
					required[name] = true
				}
			}
		} else if list, ok := schema["required"].([]string); ok {
			for _, name := range list {
				required[name] = true
			}
		}
		names := make([]string, 0, len(props))
		for name := range props {
			names = append(names, name)
		}
		sort.Strings(names)
		parts := make([]string, 0, len(names))
		for _, name := range names {
			part := name
			if !required[name] {
				part += "?"
			}
			if child := outlineNode(props[name], depth+1); child != "" {
				part += ": " + child
			}
			parts = append(parts, part)
		}
		if alternatives := outlineAnyOfRequired(schema["anyOf"]); len(alternatives) > 0 {
			return "{" + strings.Join(parts, ", ") + "; need " + strings.Join(alternatives, ", or ") + "}"
		}
		return "{" + strings.Join(parts, ", ") + "}"
	}
	if items, ok := schema["items"].(map[string]any); ok {
		return "[" + outlineNode(items, depth) + "]"
	}
	if t, _ := schema["type"].(string); t == "array" {
		return "[]"
	}
	if enum := outlineEnum(schema["enum"]); len(enum) > 0 {
		return strings.Join(enum, "|")
	}
	return ""
}

func outlineAnyOfRequired(raw any) []string {
	branches, ok := raw.([]any)
	if !ok || len(branches) == 0 {
		return nil
	}
	out := make([]string, 0, len(branches))
	for _, branch := range branches {
		obj, ok := branch.(map[string]any)
		if !ok {
			continue
		}
		req := outlineEnum(obj["required"])
		if len(req) == 0 {
			continue
		}
		out = append(out, strings.Join(req, " and "))
	}
	return out
}

func outlineEnum(raw any) []string {
	switch values := raw.(type) {
	case []string:
		return values
	case []any:
		out := make([]string, 0, len(values))
		for _, v := range values {
			if s, ok := v.(string); ok {
				out = append(out, s)
			}
		}
		return out
	}
	return nil
}
