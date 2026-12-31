package toolreach

import "testing"

func TestFormRegistryDisplaysEveryRegisteredFormCommand(t *testing.T) {
	cases := map[string]struct {
		args map[string]any
		want string
	}{
		"summarize": {
			args: map[string]any{"path": "my dir/a.go", "task": "explain flow"},
			want: "summarize --path 'my dir/a.go' --focus 'explain flow'",
		},
		"survey_repo": {
			args: map[string]any{"path": "my dir", "bundle": "api_routes"},
			want: "repo-map --path 'my dir' --bundle api_routes",
		},
		"code_rewrite": {
			args: map[string]any{"pattern": "f($A)", "rewrite": "g($A)", "path": "my dir", "dry_run": true},
			want: "code-rewrite --pattern 'f($A)' --rewrite 'g($A)' --path 'my dir' --dry-run",
		},
	}

	forms := FormTools()
	if len(forms) != len(cases) {
		t.Fatalf("FormTools() returned %d entries, want %d", len(forms), len(cases))
	}
	seen := make(map[string]bool, len(forms))
	for _, entry := range forms {
		if entry.Argv == nil {
			t.Fatalf("form %q has nil Argv", entry.Name)
		}
		if seen[entry.Name] {
			t.Fatalf("duplicate form %q in FormTools()", entry.Name)
		}
		seen[entry.Name] = true
		tc, ok := cases[entry.Name]
		if !ok {
			t.Fatalf("registered form %q has no display test case", entry.Name)
		}
		got, ok := FormCommand(entry.Name, tc.args)
		if !ok || got != tc.want {
			t.Fatalf("FormCommand(%q) = (%q, %v), want (%q, true)", entry.Name, got, ok, tc.want)
		}
	}
	if _, ok := FormCommand("command", map[string]any{"command": "ls"}); ok {
		t.Fatal("non-form tool unexpectedly produced a form command")
	}
}
