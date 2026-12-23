package hostsyntax

import (
	"bytes"
	"encoding/json"
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

// ToolCall is one tool call written the way copy shows it: backticked
// tool(key=value, ...) with JSON-style values, keys sorted, and nested objects
// of identifier keys flattened to dotted paths.
type ToolCall struct{ call string }

// Call returns the unquoted tool(key=value, ...) call text.
func (c ToolCall) Call() string { return c.call }

func (c ToolCall) String() string {
	if c.call == "" {
		return ""
	}
	return "`" + c.Call() + "`"
}

// NewToolCall renders a call to tool with args. Partial marks a call whose
// reader supplies the remaining arguments.
func NewToolCall(tool string, args map[string]any, partial bool) ToolCall {
	parts := flattenArgs("", CanonicalArgs(args))
	if partial {
		parts = append(parts, "…")
	}
	return ToolCall{call: tool + "(" + strings.Join(parts, ", ") + ")"}
}

// CallShape outlines a call a schema accepts, with placeholders for what the
// reader supplies. It describes a call rather than running one.
type CallShape struct{ text string }

func (s CallShape) String() string { return s.text }

// MarshalText serializes CallShape as its plain outline string so structured
// details carrying CallShape remain wire- and DB-identical to strings without
// ever serializing Grammar or internal provenance metadata.
func (s CallShape) MarshalText() ([]byte, error) { return []byte(s.text), nil }

// NewCallShape declares text as a host-built call outline. Only builders that
// derive the outline from a tool schema call it.
func NewCallShape(text string) CallShape {
	return CallShape{text}
}

var argKeyIdentRe = regexp.MustCompile(`^[a-z_][a-z0-9_]*$`)

// IsArgKey reports whether key is an argument name a call writes bare, and
// so one a dotted path may contain.
func IsArgKey(key string) bool { return argKeyIdentRe.MatchString(key) }

func flattenArgs(prefix string, args map[string]any) []string {
	keys := make([]string, 0, len(args))
	for key := range args {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	var out []string
	for _, key := range keys {
		path := key
		if prefix != "" {
			path = prefix + "." + key
		}
		if nested, ok := args[key].(map[string]any); ok {
			if len(nested) == 0 {
				out = append(out, path+"={}")
				continue
			}
			if IsArgKey(key) && canFlattenDottedKeys(nested) {
				out = append(out, flattenArgs(path, nested)...)
				continue
			}
		}
		out = append(out, path+"="+argText(args[key]))
	}
	return out
}

func canFlattenDottedKeys(m map[string]any) bool {
	for k := range m {
		if !IsArgKey(k) {
			return false
		}
	}
	return true
}

func quoteCallString(s string) string {
	return strings.ReplaceAll(strconv.Quote(s), "`", `\u0060`)
}

// CanonicalArgs normalizes call arguments through JSON, keeping numbers exact.
func CanonicalArgs(in map[string]any) map[string]any {
	if len(in) == 0 {
		return in
	}
	if raw, err := json.Marshal(in); err == nil {
		dec := json.NewDecoder(bytes.NewReader(raw))
		dec.UseNumber()
		var out map[string]any
		if dec.Decode(&out) == nil {
			return out
		}
	}
	out := make(map[string]any, len(in))
	for k, v := range in {
		if raw, err := json.Marshal(v); err == nil {
			dec := json.NewDecoder(bytes.NewReader(raw))
			dec.UseNumber()
			var decoded any
			if dec.Decode(&decoded) == nil {
				out[k] = decoded
				continue
			}
		}
		out[k] = fmt.Sprint(v)
	}
	return out
}

func argText(value any) string {
	switch v := value.(type) {
	case nil:
		return "null"
	case string:
		return quoteCallString(v)
	case bool:
		return strconv.FormatBool(v)
	case json.Number:
		return v.String()
	case []any:
		items := make([]string, len(v))
		for i, elem := range v {
			items[i] = argText(elem)
		}
		return "[" + strings.Join(items, ", ") + "]"
	case map[string]any:
		keys := make([]string, 0, len(v))
		for k := range v {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		entries := make([]string, len(keys))
		for i, k := range keys {
			entries[i] = quoteCallString(k) + ": " + argText(v[k])
		}
		return "{" + strings.Join(entries, ", ") + "}"
	default:
		return quoteCallString(fmt.Sprint(v))
	}
}
