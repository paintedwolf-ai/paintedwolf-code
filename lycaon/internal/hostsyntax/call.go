package hostsyntax

import (
	"bytes"
	"encoding/json"
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"
)

// ToolCall is one tool call written the way copy shows it: backticked
// tool(key=value, ...) with JSON-style values, keys sorted, and nested objects
// of identifier keys flattened to dotted paths.
type ToolCall struct{ text string }

func (c ToolCall) String() string { return c.text }

// NewToolCall renders a call to tool with args. Partial marks a call whose
// reader supplies the remaining arguments.
func NewToolCall(tool string, args map[string]any, partial bool) ToolCall {
	parts := flattenArgs("", CanonicalArgs(args))
	if partial {
		parts = append(parts, "…")
	}
	text := tool + "(" + strings.Join(parts, ", ") + ")"
	observeCall(text, false)
	return ToolCall{"`" + text + "`"}
}

// CallShape outlines a call a schema accepts, with placeholders for what the
// reader supplies. It describes a call rather than running one.
type CallShape struct{ text string }

func (s CallShape) String() string { return s.text }

// NewCallShape declares text as a host-built call outline. Only builders that
// derive the outline from a tool schema call it.
func NewCallShape(text string) CallShape {
	observeCall(text, true)
	return CallShape{text}
}

var callObserver atomic.Pointer[func(string, bool)]

func observeCall(text string, shape bool) {
	if observe := callObserver.Load(); observe != nil {
		(*observe)(text, shape)
	}
}

// ObserveCalls passes the unquoted text of each call NewToolCall builds, and
// of each outline NewCallShape declares (shape true), to observe until
// restore runs, so a render audit can tell host-built calls from spliced text.
func ObserveCalls(observe func(text string, shape bool)) (restore func()) {
	prev := callObserver.Swap(&observe)
	return func() { callObserver.Store(prev) }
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
