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

// unwrapOuterFence strips one outer markdown code fence (with optional json
// info tag) covering the entire trimmed input without stopping at literal
// triple backticks embedded inside a JSON string.
func unwrapOuterFence(trimmed string) (string, bool) {
	if len(trimmed) < 6 || !strings.HasPrefix(trimmed, "```") || !strings.HasSuffix(trimmed, "```") {
		return "", false
	}
	rest := strings.TrimLeft(trimmed[3:len(trimmed)-3], " \t\r\n")
	if len(rest) >= 4 && strings.EqualFold(rest[:4], "json") && (len(rest) == 4 || rest[4] == ' ' || rest[4] == '\t' || rest[4] == '\r' || rest[4] == '\n') {
		rest = strings.TrimLeft(rest[4:], " \t\r\n")
	}
	inner := strings.TrimSpace(rest)
	if inner == "" {
		return "", false
	}
	return inner, true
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
	inner, ok := unwrapOuterFence(trimmed)
	if !ok || !json.Valid([]byte(inner)) {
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
