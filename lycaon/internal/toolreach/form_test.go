package toolreach

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/lycaon/lycaon/internal/toolcontract"
)

func TestFormArgvMapsEveryShippedArgument(t *testing.T) {
	cases := []struct {
		name string
		argv func(map[string]any) []string
		args map[string]any
		want []string
	}{
		{"summarize paths", SummarizeArgv,
			map[string]any{"paths": []any{"a", "b"}, "task": "why", "pattern": "x+", "cursor": "c"},
			[]string{"summarize", "--path", "a", "--path", "b", "--focus", "why", "--pattern", "x+", "--cursor", "c"}},
		{"summarize content", SummarizeArgv, map[string]any{"content": "text"}, []string{"summarize", "--content", "text"}},
		{"survey_repo", SurveyRepoArgv, map[string]any{"bundle": "api_routes", "path": "src"},
			[]string{"repo-map", "--path", "src", "--bundle", "api_routes"}},
		{"code_rewrite", CodeRewriteArgv,
			map[string]any{"pattern": "f($A)", "rewrite": "g($A)", "paths": []any{"a"}, "recursive": true, "dry_run": true, "lang": "go", "syntax_override_reason": "r"},
			[]string{"code-rewrite", "--pattern", "f($A)", "--rewrite", "g($A)", "--path", "a", "--recursive", "--dry-run", "--lang", "go", "--syntax-override-reason", "r"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.argv(tc.args); !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("argv = %q", got)
			}
		})
	}
}

func TestFormCommandQuotesTheFormAndRefusesOtherTools(t *testing.T) {
	got, ok := FormCommand("survey_repo", map[string]any{"path": "my dir"})
	if !ok || got != "repo-map --path 'my dir'" {
		t.Fatalf("form command = %q, %v", got, ok)
	}
	for _, nonHistorical := range []string{"command", "verify", "read", "write", "grep", "unknown_tool"} {
		if _, ok := FormCommand(nonHistorical, map[string]any{"command": "ls", "path": "a"}); ok {
			t.Fatalf("non-historical tool %q unexpectedly produced a form command", nonHistorical)
		}
	}
	for name := range historicalFormArgv {
		if !toolcontract.HistoricalCommandFormTool(name) {
			t.Errorf("historicalFormArgv entry %q is not an authoritative HistoricalCommandFormTool", name)
		}
	}
	raw, err := os.ReadFile(filepath.Join("..", "..", "..", "schemas", "agent-public-retirements.json"))
	if err != nil {
		t.Fatalf("read retirement catalog: %v", err)
	}
	var catalog struct {
		Vocabularies struct {
			Tools map[string]json.RawMessage `json:"tools"`
		} `json:"vocabularies"`
	}
	if err := json.Unmarshal(raw, &catalog); err != nil {
		t.Fatalf("parse retirement catalog: %v", err)
	}
	for name := range catalog.Vocabularies.Tools {
		if toolcontract.HistoricalCommandFormTool(name) {
			if _, ok := historicalFormArgv[name]; !ok {
				t.Errorf("authoritative HistoricalCommandFormTool %q is missing a replay formatter", name)
			}
		}
	}
}
