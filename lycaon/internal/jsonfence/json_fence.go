// Package jsonfence extracts JSON payloads from LLM markdown output.
package jsonfence

import (
	"encoding/json"
	"regexp"
	"strings"
)

var fenceRE = regexp.MustCompile("(?is)```\\s*(?:json\\s*)?([\\s\\S]*?)```")

// Candidates returns deduped candidate JSON text from raw LLM output: the trimmed
// body, each markdown fence interior, the outermost {...} slice, and the first
// complete JSON value of each (recovers early-closed objects with trailing junk).
func Candidates(content string) []string {
	seen := map[string]struct{}{}
	var out []string
	add := func(raw string) {
		raw = strings.TrimSpace(raw)
		if raw == "" {
			return
		}
		if _, ok := seen[raw]; ok {
			return
		}
		seen[raw] = struct{}{}
		out = append(out, raw)
	}
	addWithFirst := func(raw string) {
		add(raw)
		if first, ok := FirstJSONValue(raw); ok {
			add(first)
		}
	}
	addWithFirst(content)
	for _, match := range fenceRE.FindAllStringSubmatch(content, -1) {
		if len(match) > 1 {
			addWithFirst(match[1])
		}
	}
	if idx := strings.IndexByte(content, '{'); idx >= 0 {
		if end := strings.LastIndexByte(content, '}'); end > idx {
			addWithFirst(content[idx : end+1])
		}
	}
	return out
}

// FirstJSONValue returns the first complete JSON value and ignores trailing bytes.
func FirstJSONValue(content string) (string, bool) {
	trimmed := strings.TrimSpace(content)
	if trimmed == "" {
		return "", false
	}
	dec := json.NewDecoder(strings.NewReader(trimmed))
	var raw json.RawMessage
	if err := dec.Decode(&raw); err != nil {
		return "", false
	}
	out := strings.TrimSpace(string(raw))
	if out == "" {
		return "", false
	}
	return out, true
}

// singleEnvelopePayload extracts the sole JSON value when content is either a
// single bare JSON value or a single markdown code fence covering the entire
// trimmed input. Multiple blocks, surrounding prose, or multiple JSON values
// inside one fence are rejected.
func singleEnvelopePayload(content string) (string, bool) {
	trimmed := strings.TrimSpace(content)
	if trimmed == "" {
		return "", false
	}
	if json.Valid([]byte(trimmed)) {
		return trimmed, true
	}
	matches := fenceRE.FindAllStringSubmatchIndex(trimmed, 2)
	if len(matches) != 1 || matches[0][0] != 0 || matches[0][1] != len(trimmed) {
		return "", false
	}
	inner := strings.TrimSpace(trimmed[matches[0][2]:matches[0][3]])
	if inner == "" || !json.Valid([]byte(inner)) {
		return "", false
	}
	return inner, true
}

// EnvelopeOnly reports whether content is exclusively one JSON payload — bare JSON
// or a single markdown fence with no surrounding prose. valid parses a candidate;
// callers supply domain-specific decode.
func EnvelopeOnly(content string, valid func(candidate string) bool) bool {
	if valid == nil {
		return false
	}
	payload, ok := singleEnvelopePayload(content)
	if !ok {
		return false
	}
	return valid(payload)
}
