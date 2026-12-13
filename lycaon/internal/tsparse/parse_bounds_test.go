package tsparse

import (
	"bytes"
	"errors"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/odvcencio/gotreesitter/grammars"
)

// TestParseEnforcesSourceByteBoundAcrossGrammars verifies the centralized
// tsparse.Parse / ParseWithin byte bound (MaxSourceBytes) guarding all
// gotreesitter production callers (repomap, filekind, search, syntaxhealth,
// scan/sourceview, structrewrite) for Go (#409-#413), C# (#401,#402,#405,#406),
// PHP (#414), Rust (#415-#417), SQL (#418), and Swift (#419).
func TestParseEnforcesSourceByteBoundAcrossGrammars(t *testing.T) {
	t.Parallel()

	oversized := bytes.Repeat([]byte(" "), MaxSourceBytes+1)

	cases := []struct {
		name     string
		langName string
		src      string
	}{
		{
			name:     "go (#409-#413)",
			langName: "go",
			src:      "package p\nfunc Demo(xs []int) int { total := 0; for i := 0; i < len(xs); i++ { total += xs[i] }; return total }\n",
		},
		{
			name:     "csharp (#401,#402,#405,#406)",
			langName: "c_sharp",
			src:      "namespace Demo { public class Widget { public int Run() { int x = 1; int Local() => x; return Local(); } } }\n",
		},
		{
			name:     "php (#414)",
			langName: "php",
			src:      "<?php\nfunction demo($x) { return $x + 1; }\n",
		},
		{
			name:     "rust (#415-#417)",
			langName: "rust",
			src:      "pub fn demo(v: i32) -> i32 { let f = |x: i32| x + v; match v { 0 => 0, n => f(n) } }\n",
		},
		{
			name:     "sql (#418)",
			langName: "sql",
			src:      "CREATE TABLE items (id INT PRIMARY KEY, name TEXT);\nSELECT id, name FROM items WHERE id > 0;\n",
		},
		{
			name:     "swift (#419)",
			langName: "swift",
			src:      "struct Widget { func run(flag: Bool) -> Int { if (flag) { return 1 }; return 0 } }\n",
		},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			entry := grammars.DetectLanguageByName(tc.langName)
			if entry == nil || entry.Language == nil {
				t.Fatalf("grammar %q unavailable", tc.langName)
			}
			lang := entry.Language()

			// Negative: source exceeding MaxSourceBytes is rejected before gotreesitter is invoked.
			tree, err := Parse(t.Context(), lang, oversized, Analysis)
			if tree != nil {
				tree.Release()
				t.Fatalf("oversized %s returned non-nil tree", tc.langName)
			}
			var fail *Failure
			if !errors.As(err, &fail) || fail.Reason != "oversized" {
				t.Fatalf("oversized %s err = %v, want *Failure{Reason: oversized}", tc.langName, err)
			}

			// Positive control: bounded source actually runs the grammar and parses non-empty AST nodes.
			tree, err = Parse(t.Context(), lang, []byte(tc.src), Analysis)
			testutil.FailErr(t, "Parse "+tc.langName, err)
			defer tree.Release()
			root := tree.RootNode()
			if root == nil || root.ChildCount() == 0 || root.Type(lang) == "" {
				t.Fatalf("valid %s produced empty root: root=%v", tc.langName, root)
			}
		})
	}
}
