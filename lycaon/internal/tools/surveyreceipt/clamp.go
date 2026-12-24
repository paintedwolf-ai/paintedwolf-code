package surveyreceipt

import (
	"encoding/json"
	"maps"
	"strings"

	"github.com/lycaon/lycaon/internal/hostmarker"
	"github.com/lycaon/lycaon/internal/jsonvalue"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/pkg/literaljson"
)

var paginatedPageKeys = []string{"results", "matches", "entries", "tags"}

// SessionClamp is a byte-capped survey tool payload plus template vars for TOOL_SURVEY_BYTE_CLAMPED.
type SessionClamp struct {
	Output string
	Vars   map[string]any
	// KeptEntries is how many leading entries of a paginated page remained; nil for content reads.
	KeptEntries *int
	// KeptThroughLine is the last numbered line a content read kept; zero when unknown.
	KeptThroughLine int
}

// ClampSessionToolOutput keeps the longest beginning of a survey page or a read
// that fits accepts, as valid JSON with its own continuation. It reports false
// when content is neither, or when no beginning of it fits.
func ClampSessionToolOutput(content string, fits func(SessionClamp) bool) (SessionClamp, bool) {
	var obj map[string]any
	if err := json.Unmarshal([]byte(content), &obj); err != nil {
		return SessionClamp{}, false
	}
	if key, page, ok := paginatedPage(obj); ok && len(page) > 0 {
		whole := clampPage(obj, key, page, len(page))
		if fits(whole) {
			return whole, true
		}
		return longestFitting(0, len(page)-1, func(kept int) SessionClamp { return clampPage(obj, key, page, kept) }, fits)
	}
	text, _ := obj["content"].(string)
	lines := strings.Split(strings.TrimLeft(text, "\n"), "\n")
	if text == "" || len(lines) < 2 {
		return SessionClamp{}, false
	}
	return longestFitting(1, len(lines)-1, func(kept int) SessionClamp { return clampRead(obj, lines[:kept]) }, fits)
}

// longestFitting halves its way to the largest kept count whose view fits:
// keeping more only adds bytes.
func longestFitting(low, high int, view func(kept int) SessionClamp, fits func(SessionClamp) bool) (SessionClamp, bool) {
	var best SessionClamp
	found := false
	for low <= high {
		kept := low + (high-low)/2
		if clamp := view(kept); fits(clamp) {
			best, found, low = clamp, true, kept+1
		} else {
			high = kept - 1
		}
	}
	return best, found
}

func clampPage(original map[string]any, key string, page []any, kept int) SessionClamp {
	obj := cloneSurvey(original)
	obj[key] = page[:kept]
	if kept < len(page) {
		markTruncated(obj)
		obj["next_offset"] = jsonvalue.Int(obj["offset"]) + kept
	}
	out := string(marshalReceiptBytes(obj))
	return SessionClamp{Output: out, Vars: hintVarsFromObject(obj), KeptEntries: &kept}
}

// clampRead keeps whole lines and reports the last line number among them.
func clampRead(original map[string]any, lines []string) SessionClamp {
	obj := cloneSurvey(original)
	obj["content"] = strings.Join(lines, "\n")
	markTruncated(obj)
	endLine := 0
	for i := len(lines) - 1; i >= 0 && endLine == 0; i-- {
		if n, _, numbered := hostmarker.ParseNumberedLine(lines[i]); numbered && n > 0 {
			endLine = n
		}
	}
	if endLine > 0 {
		obj["end_line"], obj["next_offset"] = endLine, endLine+1
	} else {
		delete(obj, "end_line")
		delete(obj, "next_offset")
	}
	out := string(marshalReceiptBytes(obj))
	return SessionClamp{Output: out, Vars: hintVarsFromObject(obj), KeptThroughLine: endLine}
}

func cloneSurvey(original map[string]any) map[string]any {
	obj := maps.Clone(original)
	if receipt, ok := obj["receipt"].(map[string]any); ok {
		obj["receipt"] = maps.Clone(receipt)
	}
	return obj
}

func paginatedPage(obj map[string]any) (string, []any, bool) {
	for _, key := range paginatedPageKeys {
		raw, ok := obj[key]
		if !ok {
			continue
		}
		page, ok := raw.([]any)
		if !ok {
			continue
		}
		return key, page, true
	}
	return "", nil, false
}

func markTruncated(obj map[string]any) {
	obj["truncated"] = true
	prev, _ := obj["truncation_banner"].(string)
	notice := policycode.ToolSurveyByteClamped.String()
	if strings.TrimSpace(prev) == "" {
		obj["truncation_banner"] = notice
	} else if !strings.Contains(prev, notice) {
		obj["truncation_banner"] = prev + "\n" + notice
	}
	if receipt, ok := obj["receipt"].(map[string]any); ok {
		receipt["truncated"] = true
	}
}

// marshalReceiptBytes includes the receipt's own decimal byte count.
func marshalReceiptBytes(obj map[string]any) []byte {
	receipt, ok := obj["receipt"].(map[string]any)
	if !ok {
		return mustMarshal(obj)
	}
	receipt["bytes_returned"] = 0
	for {
		out := mustMarshal(obj)
		if jsonvalue.Int(receipt["bytes_returned"]) == len(out) {
			return out
		}
		receipt["bytes_returned"] = len(out)
	}
}

func hintVarsFromObject(obj map[string]any) map[string]any {
	offset := jsonvalue.Int(obj["offset"])
	next := jsonvalue.Int(obj["next_offset"])
	if next <= offset {
		next = 0
	}
	if pageKey, page, ok := paginatedPage(obj); ok {
		return map[string]any{
			"kept": len(page), "kept_unit": "entries", "page_key": pageKey, "offset": offset, "next_offset": next,
		}
	}
	content, _ := obj["content"].(string)
	return map[string]any{
		"kept": len(content), "kept_unit": "bytes", "page_key": "content", "offset": offset, "next_offset": next,
	}
}

func mustMarshal(v any) []byte {
	out, err := literaljson.Marshal(v)
	if err != nil {
		return []byte("{}")
	}
	return out
}
