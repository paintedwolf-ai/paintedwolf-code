package tsparse

import (
	"context"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/odvcencio/gotreesitter/grammars"
)

// TestParseBoundedRecoveryAcrossGrammars exercises tsparse.Parse for Go
// (#409-#413), C# (#401,#402,#405,#406), PHP (#414), Rust (#415-#417),
// SQL (#418), and Swift (#419) on both valid and malformed/recovery inputs.
//
// Structural proof for #401-#419: every gotreesitter recovery slice capacity
// is computed from byte spans start < end <= len(src) on an already-resident
// 64-bit src []byte slice, so end-start and len(src)+const cannot overflow
// int64 math.MaxInt, and callers like repomap additionally enforce
// DefaultWalkMaxFileBytes (256 KiB).
func TestParseBoundedRecoveryAcrossGrammars(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name        string
		langName    string
		validSrc    string
		recoverySrc string
	}{
		{
			name:        "go (#409-#413)",
			langName:    "go",
			validSrc:    "package p\nfunc Demo(xs []int) int { total := 0; for i := 0; i < len(xs); i++ { total += xs[i] }; return total }\n",
			recoverySrc: "package p\nfunc Broken(xs []int) {\n\tfor i := 0; i < len(xs) {\n\t\tx := 1 +\n",
		},
		{
			name:        "csharp (#401,#402,#405,#406)",
			langName:    "c_sharp",
			validSrc:    "namespace Demo { public class Widget { public int Run() { int x = 1; int Local() => x; return Local(); } } }\n",
			recoverySrc: "namespace Demo { public class Widget { public int Broken() { var x = ; int Local( }\n",
		},
		{
			name:        "php (#414)",
			langName:    "php",
			validSrc:    "<?php\nfunction demo($x) { return $x + 1; }\n",
			recoverySrc: "<?php\nfunction broken($x) { if ($x > 0) { return $x +\n",
		},
		{
			name:        "rust (#415-#417)",
			langName:    "rust",
			validSrc:    "pub fn demo(v: i32) -> i32 { let f = |x: i32| x + v; match v { 0 => 0, n => f(n) } }\n",
			recoverySrc: "pub fn broken(v: i32) { let f = |x: i32, | x + ; match v { (a, => a }\n",
		},
		{
			name:        "sql (#418)",
			langName:    "sql",
			validSrc:    "CREATE TABLE items (id INT PRIMARY KEY, name TEXT);\nSELECT id, name FROM items WHERE id > 0;\n",
			recoverySrc: "SELECT id, name FROM items WHERE id > AND ORDER BY\n",
		},
		{
			name:        "swift (#419)",
			langName:    "swift",
			validSrc:    "struct Widget { func run(flag: Bool) -> Int { if (flag) { return 1 }; return 0 } }\n",
			recoverySrc: "struct Widget { func broken(flag: Bool) { if (flag && ) { return }\n",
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

			// Negative: canceled context refuses parsing cleanly without returning a tree.
			canceledCtx, cancel := context.WithCancel(t.Context())
			cancel()
			if tree, err := Parse(canceledCtx, lang, []byte(tc.validSrc), Analysis); err == nil || tree != nil {
				if tree != nil {
					tree.Release()
				}
				t.Fatalf("canceled Parse(%s) = (%v, %v), want nil tree + error", tc.langName, tree, err)
			}

			// Positive & recovery: both valid and malformed/recovery inputs actually run
			// the grammar and return non-empty AST roots bounded within len(src).
			for _, sample := range []struct {
				kind string
				src  string
			}{
				{"valid", tc.validSrc},
				{"recovery", tc.recoverySrc},
			} {
				raw := []byte(sample.src)
				tree, err := Parse(t.Context(), lang, raw, Analysis)
				testutil.FailErr(t, "Parse "+tc.langName+" "+sample.kind, err)
				root := tree.RootNode()
				if root == nil || root.ChildCount() == 0 || root.Type(lang) == "" || int(root.EndByte()) > len(raw) {
					tree.Release()
					t.Fatalf("%s %s root invalid: root=%v end=%d len=%d", tc.langName, sample.kind, root, root.EndByte(), len(raw))
				}
				tree.Release()
			}
		})
	}
}
