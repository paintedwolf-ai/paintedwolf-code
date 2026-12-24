package repomap

import (
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/tsparse/tsparsetest"
	"github.com/lycaon/lycaon/internal/workcount"
	"github.com/odvcencio/gotreesitter/grammars"
)

func TestStructuralBudgetDoesNotHideLateScript(t *testing.T) {
	for _, n := range []int{maxStructuralUnits - 1, maxStructuralUnits, maxStructuralUnits + 1} {
		src := []byte(strings.Repeat("<div>\nbody\n</div>\n", n) + "<script>late()</script>")
		out := navigationTags(t.Context(), "example.html", src)
		if out.Failure != nil || len(out.Units) != min(n, maxStructuralUnits) || out.UnitsTruncated != (n > maxStructuralUnits) || len(out.Calls) != 1 || out.Calls[0].Name != "late" || out.Calls[0].Line != n*3+1 {
			t.Fatalf("failed boundary %d: units=%d calls=%v failure=%v", n, len(out.Units), out.Calls, out.Failure)
		}
	}
}

func TestScopedGrammarHonorsDistinctProjectionBudgets(t *testing.T) {
	for _, tc := range []struct {
		language, unit, name string
		limit, parses        int
	}{
		{"markdown", "# Group\n", "Group", maxStructuralUnits, 0},
		{"html", "<h2>Group</h2><script>render()</script>\n", "h2", MaxEmbeddedRegions, 1},
	} {
		t.Run(tc.language, func(t *testing.T) {
			entry := grammars.DetectLanguageByName(tc.language)
			for _, n := range []int{tc.limit, tc.limit + 1} {
				src := []byte(strings.Repeat(tc.unit, n))
				for _, scope := range []FactScope{DefinitionFacts, NavigationFacts, DefinitionFacts} {
					operation := uuid.NewString()
					ctx := workcount.Operation(t.Context(), operation)
					out, tree := TagsFromBytesWithGrammar(ctx, "fixture", src, entry, scope)
					if tree != nil {
						tree.Release()
					}
					want := tc.parses
					if scope == NavigationFacts && tc.language == "html" {
						want += min(n, tc.limit)
					}
					if got := int(tsparsetest.Total(operation)); got != want {
						t.Fatalf("scope=%d count=%d want=%d", scope, got, want)
					}
					// A limit marks its own facts as cut and nothing else.
					cut := scope == NavigationFacts && n > tc.limit
					if (out.UnitsTruncated || len(out.Gaps) != 0) != cut {
						t.Fatalf("scope=%d n=%d: truncated=%v gaps=%v", scope, n, out.UnitsTruncated, out.Gaps)
					}
					if out.Failure != nil || len(out.Definitions) != n || (tree != nil) != (tc.parses != 0) {
						t.Fatalf("definitions=%d want=%d failure=%v", len(out.Definitions), n, out.Failure)
					}
					for i, d := range out.Definitions {
						if d.Name != tc.name || d.FirstLine != i+1 || d.StartByte != i*len(tc.unit) {
							t.Fatalf("heading %d has wrong span: %+v", i, d)
						}
					}
					if scope == DefinitionFacts && len(out.Units)+len(out.Calls) != 0 || scope == NavigationFacts && len(out.Units) != min(n, maxStructuralUnits) {
						t.Fatalf("scope=%d units=%d calls=%d", scope, len(out.Units), len(out.Calls))
					}
				}
			}
		})
	}
}
