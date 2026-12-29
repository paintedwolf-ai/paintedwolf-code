package oar

import (
	"context"
	"strings"
	"testing"
)

func TestDecodeFixtureRejectsMalformedExpectedCopyAndCounters(t *testing.T) {
	t.Parallel()

	const baseFixture = `{
  "id": "shape_check",
  "rule": {
    "spec_version": "1.0",
    "id": "SHAPE_RULE",
    "kind": "policy",
    "on": "tool.pre_invoke",
    "selector": { "tools": ["write"] },
    "when": "tool == \"write\"",
    "effect": "block",
    "copy": { "what": "blocked" }
  },
  "input": { "anchor": "tool.pre_invoke", "facts": { "tool": "write" } },
  "expected": %s
}`

	for _, tc := range []struct {
		name     string
		expected string
		wantErr  bool
	}{
		{"copy string rejected", `{"decision": "block", "copy": "blocked"}`, true},
		{"copy array rejected", `{"decision": "block", "copy": ["blocked"]}`, true},
		{"copy number rejected", `{"decision": "block", "copy": 123}`, true},
		{"copy explicit null valid", `{"decision": "block", "copy": null}`, false},
		{"copy object valid", `{"decision": "block", "copy": {"what": "blocked"}}`, false},
		{"counters string rejected", `{"decision": "block", "counters": "none"}`, true},
		{"counters array rejected", `{"decision": "block", "counters": []}`, true},
		{"counters null rejected", `{"decision": "block", "counters": null}`, true},
		{"counters nested non-object rejected", `{"decision": "block", "counters": {"SHAPE_RULE": 1}}`, true},
		{"counters nested object valid", `{"decision": "block", "counters": {"SHAPE_RULE": {"fired": 1}}}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			raw := []byte(strings.Replace(baseFixture, "%s", tc.expected, 1))
			_, err := decodeFixture(raw)
			if tc.wantErr && err == nil {
				t.Fatalf("decodeFixture accepted malformed expected %s", tc.expected)
			}
			if !tc.wantErr && err != nil {
				t.Fatalf("decodeFixture rejected valid expected %s: %v", tc.expected, err)
			}
		})
	}

	// Direct RunFixture callers must also see explicit null copy remain valid.
	runner, err := NewConformanceRunner("")
	if err != nil {
		t.Fatalf("NewConformanceRunner: %v", err)
	}
	noCopyRaw := []byte(`{
  "id": "null_copy_ok",
  "rule": {
    "spec_version": "1.0",
    "id": "NO_COPY_RULE",
    "kind": "policy",
    "on": "tool.pre_invoke",
    "selector": { "tools": ["write"] },
    "when": "tool == \"write\"",
    "effect": "block"
  },
  "input": { "anchor": "tool.pre_invoke", "facts": { "tool": "write" } },
  "expected": { "decision": "block", "copy": null }
}`)
	fx, err := decodeFixture(noCopyRaw)
	if err != nil {
		t.Fatalf("decode null-copy fixture: %v", err)
	}
	if err := runner.RunFixture(context.Background(), fx); err != nil {
		t.Fatalf("RunFixture(null copy): %v", err)
	}
}
