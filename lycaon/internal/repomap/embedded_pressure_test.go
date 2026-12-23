package repomap

import (
	"strings"
	"sync/atomic"
	"testing"

	"github.com/lycaon/lycaon/internal/tsparse"
	"github.com/odvcencio/gotreesitter"
	"github.com/odvcencio/gotreesitter/grammars"
)

func TestStructuralBudgetDoesNotHideLateScript(t *testing.T) {
	for _, n := range []int{maxStructuralUnits - 1, maxStructuralUnits, maxStructuralUnits + 1} {
		src := []byte(strings.Repeat("<div>\nbody\n</div>\n", n) + "<script>late()</script>")
		out := navigationTags(t.Context(), "example.html", src)
		if n > maxStructuralUnits {
			if out.Failure == nil || !out.Failure.Incomplete() || out.Failure.ResourceLimit != maxStructuralUnits || len(out.Calls)+len(out.Units) != 0 {
				t.Fatalf("overflow reported a successful or partial capture: %v", out.Failure)
			}
			continue
		}
		if out.Failure != nil || len(out.Units) != n || len(out.Calls) != 1 || out.Calls[0].Name != "late" || out.Calls[0].Line != n*3+1 {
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
		{"html", "<h2>Group</h2><script>render()</script>\n", "h2", maxEmbeddedElements, 1},
	} {
		t.Run(tc.language, func(t *testing.T) {
			entry := grammars.DetectLanguageByName(tc.language)
			for _, n := range []int{tc.limit, tc.limit + 1} {
				src := []byte(strings.Repeat(tc.unit, n))
				for _, scope := range []FactScope{DefinitionFacts, NavigationFacts, DefinitionFacts} {
					var count atomic.Int32
					ctx := tsparse.WithParseObserver(t.Context(), func(*gotreesitter.Language, []byte) { count.Add(1) })
					out, tree := TagsFromBytesWithGrammar(ctx, "fixture", src, entry, scope)
					if tree != nil {
						tree.Release()
					}
					want := tc.parses
					if scope == NavigationFacts && tc.language == "html" {
						want += min(n, tc.limit)
					}
					if int(count.Load()) != want {
						t.Fatalf("scope=%d count=%d want=%d", scope, count.Load(), want)
					}
					if scope == NavigationFacts && n > tc.limit {
						if out.Skip.ParseIncomplete != 1 || out.Failure == nil || out.Failure.ResourceLimit != int64(tc.limit) || tree != nil || len(out.Definitions)+len(out.Units)+len(out.Calls) != 0 {
							t.Fatalf("budget loss not reported: %v", out.Failure)
						}
						continue
					}
					if out.Failure != nil || len(out.Definitions) != n || (tree != nil) != (tc.parses != 0) {
						t.Fatalf("definitions=%d want=%d failure=%v", len(out.Definitions), n, out.Failure)
					}
					for i, d := range out.Definitions {
						if d.Name != tc.name || d.FirstLine != i+1 || d.StartByte != i*len(tc.unit) {
							t.Fatalf("heading %d has wrong span: %+v", i, d)
						}
					}
					if scope == DefinitionFacts && len(out.Units)+len(out.Calls) != 0 || scope == NavigationFacts && len(out.Units) != n {
						t.Fatalf("scope=%d units=%d calls=%d", scope, len(out.Units), len(out.Calls))
					}
				}
			}
		})
	}
}
