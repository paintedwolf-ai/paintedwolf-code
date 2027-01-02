package detectionpack

import (
	"fmt"
	"slices"
	"strings"
	"testing"
)

func TestProjectToolArgsScalarsAndNesting(t *testing.T) {
	t.Parallel()
	got := projectToolArgs(map[string]any{
		"query":     "aws credentials",
		"limit":     float64(10),
		"recursive": true,
		"nested":    map[string]any{"url": "https://example.test"},
		"list":      []any{"one", "two"},
	})
	want := []string{
		"limit=10",
		"list=one",
		"list=two",
		"nested.url=https://example.test",
		"query=aws credentials",
		"recursive=true",
	}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("ProjectToolArgs = %v, want %v", got, want)
	}
}

// Long values are dropped, not truncated: a prefix would place the head of every
// written file into a matchable field.
func TestProjectToolArgsDropsOversizeValues(t *testing.T) {
	t.Parallel()
	body := strings.Repeat("x", maxToolArgBytes+1)
	got := projectToolArgs(map[string]any{"path": "src/main.go", "content": body})
	if len(got) != 1 || got[0] != "path=src/main.go" {
		t.Fatalf("ProjectToolArgs = %v, want only the short path arg", got)
	}
	atCap := strings.Repeat("x", maxToolArgBytes)
	if got := projectToolArgs(map[string]any{"content": atCap}); len(got) != 1 {
		t.Fatalf("value exactly at cap must project, got %d entries", len(got))
	}
}

func TestProjectToolArgsBounded(t *testing.T) {
	t.Parallel()
	total := maxToolArgs * 2
	args := make(map[string]any, total)
	eligible := make(map[string]bool, total)
	for i := range total {
		k := fmt.Sprintf("key%02d", i)
		v := fmt.Sprintf("val%02d", i)
		args[k] = v
		eligible[k+"="+v] = true
	}
	got := projectToolArgs(args)
	if len(got) != maxToolArgs {
		t.Fatalf("len = %d, want %d", len(got), maxToolArgs)
	}
	seen := make(map[string]bool, len(got))
	for _, entry := range got {
		if !eligible[entry] {
			t.Fatalf("unexpected projected entry %q", entry)
		}
		if seen[entry] {
			t.Fatalf("duplicate projected entry %q", entry)
		}
		seen[entry] = true
	}

	reversed := make(map[string]any, total)
	for i := total - 1; i >= 0; i-- {
		reversed[fmt.Sprintf("key%02d", i)] = fmt.Sprintf("val%02d", i)
	}
	if gotReversed := projectToolArgs(reversed); !slices.Equal(got, gotReversed) {
		t.Fatalf("projection varied by insertion order: %v vs %v", got, gotReversed)
	}
}

func TestProjectToolArgsDepthBounded(t *testing.T) {
	t.Parallel()
	deep := map[string]any{
		"shallow": "top",
		"a": map[string]any{
			"keep": "visible",
			"b": map[string]any{
				"at_cap": "ok",
				"c":      map[string]any{"d": "buried"},
			},
		},
	}
	got := projectToolArgs(deep)
	want := []string{"a.b.at_cap=ok", "a.keep=visible", "shallow=top"}
	if !slices.Equal(got, want) {
		t.Fatalf("projectToolArgs(deep) = %v, want %v", got, want)
	}
	for _, entry := range got {
		if strings.Contains(entry, "buried") {
			t.Fatalf("value past the depth cap projected: %q", entry)
		}
	}
}

// An argv-less tool must still reach rules with matchable content.
func TestToolArgRuleMatchesArgvLessTool(t *testing.T) {
	t.Parallel()
	ev := NewEvent(ActionObservation{
		Tool:        "web_search",
		ToolArgs:    projectToolArgs(map[string]any{"query": "instance metadata 169.254.169.254"}),
		TargetFiles: []string{"src/main.go"},
	})
	if ev.CommandLine != "" {
		t.Fatalf("CommandLine = %q, want empty for an argv-less tool", ev.CommandLine)
	}
	rule := mustRule(t, `
title: Metadata endpoint named in a tool argument
description: A tool argument names a cloud metadata endpoint.
id: 6f1f4d3a-4f5f-4a3e-9f1a-2b7c9d0e5a11
level: high
logsource:
  product: lycaon
  service: tool_exec
detection:
  selection:
    Tool: 'web_search'
    ToolArg|contains: '169.254.169.254'
  condition: selection
`)
	if !rule.Matches(ev) {
		t.Fatalf("ToolArg rule did not match %+v", ev.ToolArg)
	}

	targeted := mustRule(t, `
title: Target file named
description: The action names a Go source file.
id: 6f1f4d3a-4f5f-4a3e-9f1a-2b7c9d0e5a12
level: high
logsource:
  product: lycaon
  service: tool_exec
detection:
  selection:
    TargetFile|endswith: '.go'
  condition: selection
`)
	if !targeted.Matches(ev) {
		t.Fatalf("TargetFile rule did not match %+v", ev.TargetFile)
	}
}
