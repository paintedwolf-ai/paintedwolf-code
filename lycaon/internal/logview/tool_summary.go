package logview

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"

	"github.com/lycaon/lycaon/internal/ingestion"
	"github.com/lycaon/lycaon/internal/textfile"
)

// toolSummary produces a developer-readable one-line summary of a tool call paired
// with its result — "scraper.py · 180 lines", "`pytest` · exit 0", "scan: 7
// findings" — and reports whether it failed. It reads the "what" from the call args
// and the outcome from the result, falling back gracefully for unknown tools.
func toolSummary(name string, args json.RawMessage, result string) (summary string, failed bool) {
	a := parseObj(string(args))
	r := parseObj(stripToolTag(result))

	switch normalizeToolName(name) {
	case "read":
		path := argStr(a, "path")
		if path == "" {
			path = receiptStr(r, "path") // unpaired result still carries the path in its receipt
		}
		s := orDash(path)
		if n := contentLines(r); n > 0 {
			s += dimDot(fmt.Sprintf("%d lines", n))
		}
		return s, false
	case "command":
		cmd := truncate(argStr(a, "command"), 48)
		if code, ok := toolExitCode(result); ok {
			return "`" + cmd + "`" + dimDot(fmt.Sprintf("exit %d", code)), code != 0
		}
		return "`" + cmd + "`", false
	case "grep":
		return quoteArg(a, "pattern", "query") + dimDot(countLabel(r, "matches")), false
	case "find":
		count := anyCountLabel(r, "matches", "entries", "results")
		if p := argStr(a, "pattern", "glob", "query"); p != "" {
			return p + dimDot(count), false
		}
		return orDash(count), false
	case "list_dir":
		path := orDash(argStr(a, "path"))
		if view := strings.TrimSpace(argStr(r, "view")); view == "tags" || view == "digest" || view == "map" {
			return path + dimDot("map"), false
		}
		return path + dimDot(countLabel(r, "entries")), false
	case "stat":
		return orDash(receiptStr(r, "path")), false
	case "write", "edit", "replace_lines", "code_rewrite":
		return "wrote " + orDash(argStr(a, "path")), false
	case "jq_edit":
		return "wrote " + orDash(argStr(a, "dest", "path")), false
	case "update_progress":
		return progressSummary(a, r), false
	case "web_search":
		return quoteArg(a, "query") + dimDot(anyCountLabel(r, "results", "matches")), false
	case "fetch_url":
		return orDash(argStr(a, "url", "query")), false
	case "record_finding":
		return truncate(argStr(a, "summary", "ref"), 70), false
	case "task":
		obj := truncate(argStr(a, "prompt", "objective", "task"), 56)
		return strings.TrimSpace(argStr(a, "agent_type") + ": " + obj), false
	case "scan_list", "scan_summary", "scan_query", "scan_compare", "scan_pack":
		return scanSummary(r), false
	case "pack_board":
		return "board", false
	default:
		if p := receiptStr(r, "path"); p != "" {
			return p, false
		}
		if s := inlineArgs(args); s != "" && s != "{}" {
			return truncate(s, 60), false
		}
		return truncate(oneLine(stripToolTag(result)), 60), false
	}
}

func normalizeToolName(name string) string {
	n := strings.ToLower(strings.TrimSpace(name))
	if ingestion.IsMCPToolName(n) {
		n = strings.TrimPrefix(n, ingestion.MCPToolPrefix+"lycaon_")
		n = strings.TrimPrefix(n, ingestion.MCPToolPrefix)
	}
	return n
}

const (
	captureBodyRefPrefix    = "[capture-body "
	captureBodyRefSuffix    = " — identical to its first appearance in this file]"
	captureBodyRefPartInfix = " — identical to its first appearance in part "
	captureBodyDigestLen    = 16
	maxCaptureBodyRefs      = 4096
)

func isCaptureBodyDigest(digest string) bool {
	if len(digest) != captureBodyDigestLen {
		return false
	}
	for i := 0; i < len(digest); i++ {
		c := digest[i]
		if !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '-' || c == '_') {
			return false
		}
	}
	return true
}

func parseCaptureBodyFirst(s string) (body, digest string, ok bool) {
	trimmed := strings.TrimSpace(s)
	idx := strings.LastIndex(trimmed, "\n"+captureBodyRefPrefix)
	if idx < 0 || !strings.HasSuffix(trimmed, "]") {
		return "", "", false
	}
	digest = trimmed[idx+len("\n"+captureBodyRefPrefix) : len(trimmed)-1]
	if !isCaptureBodyDigest(digest) {
		return "", "", false
	}
	return strings.TrimSpace(trimmed[:idx]), digest, true
}

func parseCaptureBodyRef(s string) (digest string, ok bool) {
	digest, _, ok = parseCaptureBodyRefWithPart(s)
	return digest, ok
}

func parseCaptureBodyRefWithPart(s string) (digest string, sourcePart int, ok bool) {
	trimmed := strings.TrimSpace(s)
	rest, hasPrefix := strings.CutPrefix(trimmed, captureBodyRefPrefix)
	if !hasPrefix {
		return "", 0, false
	}
	if d, hasSuffix := strings.CutSuffix(rest, captureBodyRefSuffix); hasSuffix {
		if !isCaptureBodyDigest(d) {
			return "", 0, false
		}
		return d, 0, true
	}
	body, hasClose := strings.CutSuffix(rest, "]")
	if !hasClose {
		return "", 0, false
	}
	d, partStr, hasInfix := strings.Cut(body, captureBodyRefPartInfix)
	if !hasInfix || !isCaptureBodyDigest(d) || partStr == "" {
		return "", 0, false
	}
	part, err := strconv.Atoi(partStr)
	if err != nil || part <= 0 {
		return "", 0, false
	}
	return d, part, true
}

type captureBodyResolver struct {
	limit  int
	bodies map[string]string
	order  []string
}

func (r *captureBodyResolver) resolve(s string) string {
	if body, digest, ok := parseCaptureBodyFirst(s); ok {
		if r.bodies == nil {
			r.bodies = make(map[string]string)
		}
		limit := r.limit
		if limit <= 0 {
			limit = maxCaptureBodyRefs
		}
		if _, exists := r.bodies[digest]; !exists {
			if len(r.order) >= limit {
				delete(r.bodies, r.order[0])
				r.order = r.order[1:]
			}
			r.order = append(r.order, digest)
		}
		r.bodies[digest] = body
		return body
	}
	if digest, sourcePart, ok := parseCaptureBodyRefWithPart(s); ok {
		if body, found := r.bodies[digest]; found {
			return body
		}
		if sourcePart > 0 {
			return fmt.Sprintf("[capture-body %s — missing: first appearance in part %d is not present]", digest, sourcePart)
		}
		return fmt.Sprintf("[capture-body %s — missing: first appearance is not present]", digest)
	}
	return s
}

func (r *captureBodyResolver) resolveJSON(raw json.RawMessage) json.RawMessage {
	if len(raw) == 0 || !bytes.Contains(raw, []byte(captureBodyRefPrefix)) {
		return raw
	}
	var v any
	if err := json.Unmarshal(raw, &v); err != nil {
		return raw
	}
	resolved, changed := r.resolveJSONValue(v)
	if !changed {
		return raw
	}
	encoded, err := json.Marshal(resolved)
	if err != nil {
		return raw
	}
	return encoded
}

func (r *captureBodyResolver) resolveJSONValue(v any) (any, bool) {
	switch val := v.(type) {
	case string:
		res := r.resolve(val)
		return res, res != val
	case []any:
		changed := false
		for i, item := range val {
			if next, ok := r.resolveJSONValue(item); ok {
				val[i] = next
				changed = true
			}
		}
		return val, changed
	case map[string]any:
		changed := false
		for k, item := range val {
			if next, ok := r.resolveJSONValue(item); ok {
				val[k] = next
				changed = true
			}
		}
		return val, changed
	default:
		return v, false
	}
}

func expandCaptureBodyRefs(recs []LLMRecord) []LLMRecord {
	if len(recs) == 0 {
		return recs
	}
	var resolver captureBodyResolver
	out := make([]LLMRecord, len(recs))
	for i, rec := range recs {
		if len(rec.Messages) > 0 {
			msgs := make([]LLMMessage, len(rec.Messages))
			for j, m := range rec.Messages {
				m.Content = resolver.resolveJSON(m.Content)
				if len(m.ToolCalls) > 0 {
					calls := make([]LLMToolCall, len(m.ToolCalls))
					for k, tc := range m.ToolCalls {
						tc.Args = resolver.resolveJSON(tc.Args)
						calls[k] = tc
					}
					m.ToolCalls = calls
				}
				msgs[j] = m
			}
			rec.Messages = msgs
		}
		out[i] = rec
	}
	return out
}

func stripCaptureBodyTag(s string) string {
	if body, _, ok := parseCaptureBodyFirst(s); ok {
		return body
	}
	return strings.TrimSpace(s)
}

func parseObj(s string) map[string]any {
	s = stripCaptureBodyTag(s)
	if !strings.HasPrefix(s, "{") {
		return nil
	}
	var m map[string]any
	if json.Unmarshal([]byte(s), &m) != nil {
		return nil
	}
	return m
}

// stripToolTag removes a leading "[tool#N]" marker (and any newline) from a result.
func stripToolTag(result string) string {
	r := strings.TrimSpace(result)
	if strings.HasPrefix(r, "[") {
		if i := strings.IndexByte(r, ']'); i >= 0 {
			return strings.TrimSpace(r[i+1:])
		}
	}
	return r
}

func argStr(m map[string]any, keys ...string) string {
	for _, k := range keys {
		if v, ok := m[k].(string); ok && v != "" {
			return v
		}
	}
	return ""
}

func quoteArg(m map[string]any, keys ...string) string {
	if s := argStr(m, keys...); s != "" {
		return "'" + truncate(s, 40) + "'"
	}
	return "—"
}

func exitCodeFromObj(m map[string]any) (int, bool) {
	for _, k := range []string{"ExitCode", "exit_code"} {
		if v, ok := m[k].(float64); ok {
			return int(v), true
		}
	}
	return 0, false
}

func toolExitCode(result string) (int, bool) {
	cleaned := stripCaptureBodyTag(stripToolTag(result))
	if m := parseObj(cleaned); m != nil {
		return exitCodeFromObj(m)
	}
	return scanTopLevelExitCode(cleaned)
}

// scanTopLevelExitCode reads a top-level "ExitCode" or "exit_code" integer from
// a JSON object that was shortened before its closing brace.
func scanTopLevelExitCode(s string) (int, bool) {
	s = strings.TrimSpace(s)
	if !strings.HasPrefix(s, "{") {
		return 0, false
	}
	dec := json.NewDecoder(strings.NewReader(s))
	tok, err := dec.Token()
	if err != nil || tok != json.Delim('{') {
		return 0, false
	}
	depth := 1
	expectKey := true
	var pendingKey string
	for {
		tok, err := dec.Token()
		if err != nil {
			return 0, false
		}
		if d, ok := tok.(json.Delim); ok {
			switch d {
			case '{', '[':
				depth++
				if depth == 2 {
					pendingKey = ""
					expectKey = false
				}
			case '}', ']':
				depth--
				if depth == 0 {
					return 0, false
				}
				if depth == 1 {
					expectKey = true
				}
			}
			continue
		}
		if depth != 1 {
			continue
		}
		if expectKey {
			if key, ok := tok.(string); ok {
				pendingKey = key
			}
			expectKey = false
			continue
		}
		if pendingKey == "ExitCode" || pendingKey == "exit_code" {
			if v, ok := tok.(float64); ok {
				return int(v), true
			}
		}
		pendingKey = ""
		expectKey = true
	}
}

func arrLen(m map[string]any, key string) (int, bool) {
	if v, ok := m[key].([]any); ok {
		return len(v), true
	}
	return 0, false
}

func countLabel(m map[string]any, key string) string {
	if n, ok := arrLen(m, key); ok {
		return fmt.Sprintf("%d %s", n, key)
	}
	return ""
}

func anyCountLabel(m map[string]any, keys ...string) string {
	for _, k := range keys {
		if n, ok := arrLen(m, k); ok {
			return fmt.Sprintf("%d %s", n, k)
		}
	}
	return ""
}

func dimDot(s string) string {
	if s == "" {
		return ""
	}
	return " · " + s
}

// receiptStr pulls a field out of a result's "receipt" object (tools echo their
// inputs there, so an unpaired result can still name the path it acted on).
func receiptStr(r map[string]any, key string) string {
	if rec, ok := r["receipt"].(map[string]any); ok {
		if v, ok := rec[key].(string); ok {
			return v
		}
	}
	return ""
}

// contentLines counts lines in a read-style result's content field.
func contentLines(r map[string]any) int {
	if c, ok := r["content"].(string); ok {
		return textfile.CountLines(c)
	}
	return 0
}

func scanSummary(r map[string]any) string {
	if n, ok := arrLen(r, "findings"); ok {
		return fmt.Sprintf("%d findings", n)
	}
	if n, ok := arrLen(r, "scans"); ok {
		return fmt.Sprintf("%d scans", n)
	}
	if s := argStr(r, "status"); s != "" {
		return "scan " + s
	}
	return "scan"
}

// progressSummary renders an update_progress receipt as what it changed and left open.
func progressSummary(a, r map[string]any) string {
	if open, ok := arrLen(r, "open_rows"); ok {
		changed, _ := arrLen(r, "changed_rows")
		return fmt.Sprintf("progress %d changed, %d open", changed, open)
	}
	if rows, ok := arrLen(a, "replace"); ok {
		return fmt.Sprintf("progress %d steps", rows)
	}
	return "progress"
}
