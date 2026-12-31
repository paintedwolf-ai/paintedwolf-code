// Package jsonfence extracts JSON payloads from LLM markdown output.
package jsonfence

import (
	"encoding/json"
	"strings"
)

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
