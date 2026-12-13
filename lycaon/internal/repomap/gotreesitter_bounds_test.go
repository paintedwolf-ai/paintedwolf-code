package repomap

import (
	"bytes"
	"testing"
)

// TestGotreesitterProductionCallerByteBounds covers the repomap 256 KiB
// source-size boundary guarding gotreesitter parser calls for Go (#409-#413),
// C# (#401,#402,#405,#406), PHP (#414), Rust (#415-#417), SQL (#418), and
// Swift (#419). (#400 gotreesitter.Highlighter is unreachable in lycaon/.)
func TestGotreesitterProductionCallerByteBounds(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name     string
		rel      string
		validSrc string
	}{
		{
			name:     "go (#409-#413)",
			rel:      "sample.go",
			validSrc: "package p\nfunc Demo(xs []int) int { total := 0; for i := 0; i < len(xs); i++ { total += xs[i] }; return total }\n",
		},
		{
			name:     "csharp (#401,#402,#405,#406)",
			rel:      "Sample.cs",
			validSrc: "namespace Demo { public class Widget { public int Run() { int x = 1; int Local() => x; return Local(); } } }\n",
		},
		{
			name:     "php (#414)",
			rel:      "sample.php",
			validSrc: "<?php\nfunction demo($x) { return $x + 1; }\n",
		},
		{
			name:     "rust (#415-#417)",
			rel:      "sample.rs",
			validSrc: "pub fn demo(v: i32) -> i32 { let f = |x: i32| x + v; match v { 0 => 0, n => f(n) } }\n",
		},
		{
			name:     "sql (#418)",
			rel:      "sample.sql",
			validSrc: "CREATE TABLE items (id INT PRIMARY KEY, name TEXT);\nSELECT id, name FROM items WHERE id > 0;\n",
		},
		{
			name:     "swift (#419)",
			rel:      "Sample.swift",
			validSrc: "struct Widget { func run(flag: Bool) -> Int { if (flag) { return 1 }; return 0 } }\n",
		},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			// Negative: one byte past DefaultWalkMaxFileBytes (256 KiB) is skipped before gotreesitter is invoked.
			oversized := bytes.Repeat([]byte(" "), DefaultWalkMaxFileBytes+1)
			overOut := TagsFromBytes(t.Context(), tc.rel, oversized)
			if overOut.Skip.Oversized != 1 || len(overOut.Tags) != 0 || len(overOut.Definitions) != 0 {
				t.Fatalf("oversized %s outcome = %+v, want Skip.Oversized=1 and zero tags", tc.rel, overOut)
			}

			// Positive control: valid source within the 256 KiB cap detects a real grammar and parses cleanly.
			okOut := TagsFromBytes(t.Context(), tc.rel, []byte(tc.validSrc))
			if okOut.Skip.Oversized != 0 || okOut.Skip.NoGrammar != 0 || okOut.Failure != nil || okOut.Language == "" {
				t.Fatalf("valid %s outcome = %+v, want real grammar parsed with zero skips/failures", tc.rel, okOut)
			}
		})
	}
}
