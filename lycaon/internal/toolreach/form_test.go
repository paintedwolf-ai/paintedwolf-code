package toolreach

import (
	"reflect"
	"testing"
)

func TestFormArgvMapsEveryShippedArgument(t *testing.T) {
	cases := []struct {
		name string
		argv func(map[string]any) []string
		args map[string]any
		want []string
	}{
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
	got, ok := FormCommand("code_rewrite", map[string]any{"pattern": "a b", "path": "my dir"})
	if !ok || got != "code-rewrite --pattern 'a b' --rewrite '' --path 'my dir'" {
		t.Fatalf("form command = %q, %v", got, ok)
	}
	if _, ok := FormCommand("command", map[string]any{"command": "ls"}); ok {
		t.Fatal("a tool without a form produced one")
	}
}
