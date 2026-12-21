package toolvocabtest

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/hostsyntax/hostsyntaxtest"
)

func TestParsedCallIssuesValidAndInvalid(t *testing.T) {
	schema := map[string]any{
		"type":     "object",
		"required": []any{"path", "limit"},
		"properties": map[string]any{
			"path":  map[string]any{"type": "string"},
			"limit": map[string]any{"type": "integer", "minimum": float64(5)},
			"ratio": map[string]any{"type": "number", "minimum": 2},
			"tags": map[string]any{
				"type":  "array",
				"items": map[string]any{"type": "string"},
			},
			"meta": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"note": map[string]any{"type": "string"},
				},
			},
		},
	}

	// Valid complete call with placeholders, json.Number (int & float), nested map and slice.
	validCall := hostsyntaxtest.ParsedCall{
		Tool: "read",
		Args: map[string]any{
			"path":  hostsyntaxtest.Placeholder("path"),
			"limit": json.Number("10"),
			"ratio": json.Number("2.5"),
			"tags":  []any{"a", hostsyntaxtest.Placeholder("tag")},
			"meta":  map[string]any{"note": "ok"},
		},
	}
	if issues := ParsedCallIssues(schema, validCall); len(issues) != 0 {
		t.Fatalf("valid call issues = %v, want none", issues)
	}

	// Partial call skips whole-call required-field validation.
	partialCall := hostsyntaxtest.ParsedCall{
		Tool:    "read",
		Partial: true,
		Args: map[string]any{
			"path": "a.go",
		},
	}
	if issues := ParsedCallIssues(schema, partialCall); len(issues) != 0 {
		t.Fatalf("partial call issues = %v, want none", issues)
	}

	// Complete call missing required field reports schema failure.
	missingRequired := hostsyntaxtest.ParsedCall{
		Tool: "read",
		Args: map[string]any{
			"path": "a.go",
		},
	}
	issues := ParsedCallIssues(schema, missingRequired)
	if len(issues) != 1 || !strings.Contains(issues[0], "complete call fails read schema") {
		t.Fatalf("missing required issues = %v, want complete call schema failure", issues)
	}

	// Undeclared argument reports path issue.
	undeclared := hostsyntaxtest.ParsedCall{
		Tool: "read",
		Args: map[string]any{
			"path":    "a.go",
			"limit":   json.Number("5"),
			"unknown": true,
		},
	}
	if got := ParsedCallIssues(schema, undeclared); len(got) == 0 {
		t.Fatalf("undeclared arg reported no issues")
	}
}

func TestDummyValueAndNumberForNodes(t *testing.T) {
	if got := dummyNumberForNodes([]map[string]any{{"minimum": float64(7)}, {"minimum": 12}}); got != 12 {
		t.Fatalf("dummyNumberForNodes = %v, want 12", got)
	}
	if got := dummyValueForNodes([]map[string]any{{"type": "integer", "minimum": float64(3)}}, false); got != int64(3) {
		t.Fatalf("integer dummy = %#v, want int64(3)", got)
	}
	if got := dummyValueForNodes([]map[string]any{{"type": "number", "minimum": 4}}, false); got != int64(4) {
		t.Fatalf("number dummy = %#v, want int64(4)", got)
	}
	if got := dummyValueForNodes([]map[string]any{{"type": "boolean"}}, false); got != true {
		t.Fatalf("boolean dummy = %#v, want true", got)
	}
	if got := dummyValueForNodes([]map[string]any{{"type": "array", "items": map[string]any{"type": "string"}}}, false); len(got.([]any)) != 1 {
		t.Fatalf("array dummy = %#v, want len 1", got)
	}
	if got := dummyValueForNodes([]map[string]any{{"type": "object"}}, false); got == nil {
		t.Fatal("object dummy = nil")
	}
	if got := dummyValueForNodes([]map[string]any{{"type": "string"}}, false); got != "sample" {
		t.Fatalf("string dummy = %#v, want sample", got)
	}
}
