package repomap

import (
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/odvcencio/gotreesitter"
	"github.com/odvcencio/gotreesitter/grammars"
)

// A call counts as long as nothing on the way from its name up to it is broken.
func TestBrokenFileKeepsCallsWithAWholeCallee(t *testing.T) {
	for name, tc := range map[string]struct {
		lang, source string
		counts       bool
	}{
		"whole":                         {"javascript", "a.run(1);\n", true},
		"error in the receiver":         {"javascript", "f(1, = ).run(1);\n", true},
		"error in the arguments":        {"javascript", "a.run(1, = );\n", true},
		"error beside the call":         {"javascript", "a.run(1);\nlet = = ;\n", true},
		"missing closing bracket":       {"javascript", "a.run(1;\n", true},
		"error before the arguments":    {"javascript", "a.run = = (1);\n", false},
		"missing name":                  {"go", "package p\n\nfunc f() { a.(1) }\n", false},
		"call inside what was skipped":  {"python", "x = = run(\n", false},
		"error between name and call":   {"rust", "fn f() { a::<= >::run(1); }\n", false},
		"error in the receiver of Rust": {"rust", "fn f() { g(1, = ).run(1); }\n", true},
	} {
		t.Run(name, func(t *testing.T) {
			var calls []CallReference
			err := BorrowFacts(t.Context(), *grammars.DetectLanguageByName(tc.lang), []byte(tc.source), NavigationFacts, func(_ *gotreesitter.Tree, facts TreeFacts) error {
				calls = facts.Calls
				return nil
			})
			testutil.FailErr(t, "read calls", err)
			if got := slices.ContainsFunc(calls, func(c CallReference) bool { return c.Name == "run" }); got != tc.counts {
				t.Errorf("counts %v, want %v: %+v", got, tc.counts, calls)
			}
		})
	}
}
