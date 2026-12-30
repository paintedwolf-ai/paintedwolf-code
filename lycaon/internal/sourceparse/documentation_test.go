package sourceparse

import (
	"strings"
	"testing"
)

func TestComparisonCommentEvidence(t *testing.T) {
	const query = `SELECT x.kind,x.match_state,coalesce(d.line,0),coalesce(d.col,0)
 FROM changes x LEFT JOIN diagnostics d ON d.entity_id=x.change_id AND d.reason='documentation_only'
 AND d.stage='comparison' AND d.relation='changes' AND d.path=x.path;`
	for _, tc := range []struct{ name, path, body, before, after, want string }{
		{"function", "a.py", "def f():\n    %s\n    return 4\n", "# Original explanation.", "# Corrected explanation.", "2|5"},
		{"module", "a.py", "%s\ndef f(): return 4\n", "# Original explanation.", "# New explanation.", "1|1"},
		{"go function", "a.go", "package p\nfunc F() int {\n %s\n return 1\n}\n", "// Original explanation.", "// Revised remarks.", "3|2"},
		{"docstring", "a.py", "def f():\n    %s\n    return 4\n", "'Original explanation.'", "'New explanation.'", ""},
		{"literal", "a.py", "def f(): return %s\n", "'# Original explanation.'", "'# Corrected explanation.'", ""},
		{"encoding", "a.py", "%s\ndef f(): return 4\n", "# coding: utf-8", "# New explanation.", ""},
		{"shebang", "a.py", "%s\ndef f(): return 4\n", "#!/usr/bin/python", "# New explanation.", ""},
		{"tool", "a.py", "%s\ndef f(): return 4\n", "# New explanation.", "# type: ignore", ""},
		{"mixed behavior", "a.py", "def f():\n    %s\n", "# Original word\n    return 1", "# Updated word\n    return 2", ""},
		{"spacing", "a.py", "def f():\n    %s\n", "# Original word\n    return 1", "# Updated word\n    return  1", ""},
		{"build", "a.go", "%s\n\npackage p\n", "//go:build linux", "// New explanation.", ""},
		{"line", "a.go", "package p\n%s\nvar X int\n", "// New explanation.", "//line source.go:3", ""},
		{"cgo", "a.go", "package p\n%s\nimport \"C\"\n", "// Original explanation.", "// New explanation.", ""},
		{"example", "a.go", "package p\nfunc Example() {\n %s\n}\n", "// Original output.", "// New result.", ""},
		{"annotation", "a.go", "package p\n%s\nvar X int\n", "// Original explanation.", "//nolint:all", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, reverse := range []bool{false, true} {
				a, b := tc.before, tc.after
				if reverse {
					a, b = b, a
				}
				c := managed(t, workspace{tc.path: strings.Replace(tc.body, "%s", b, 1)})
				c.base = workspace{tc.path: strings.Replace(tc.body, "%s", a, 1)}
				want := tc.want
				if want == "" {
					want = "0|0"
				}
				for range 2 {
					if got := c.query(t, query, 0); got != "modified|matched|"+want+"\n" {
						t.Fatalf("prose evidence reverse=%t %q", reverse, got)
					}
					if tc.want != "" {
						if got := c.query(t, "SELECT count(*) FROM changed_values;", 0); got != "0\n" {
							t.Fatalf("invented change %q", got)
						}
					}
				}
			}
		})
	}
}
