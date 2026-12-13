package recall

import (
	"testing"

	"github.com/lycaon/lycaon/internal/search"
)

// Self-referential hits are kept only when a structured filter targets this
// tool; free-text terms never decide it, whatever they contain.
func TestSelfReferentialHitsFollowStructuredFiltersOnly(t *testing.T) {
	t.Parallel()
	hits := []search.Hit{
		{Tool: ToolName},
		{Kind: ToolName},
		{Handle: ToolName + "#3"},
		{Tool: "read", Handle: "read#1"},
	}
	termSets := [][]string{nil, {ToolName}, {"pre" + ToolName + "ed"}, {"other"}}
	filters := []struct {
		filter  *search.InterpretedFilter
		targets bool
	}{
		{nil, false},
		{&search.InterpretedFilter{Field: "tool", Value: ToolName}, true},
		{&search.InterpretedFilter{Field: "kind", Value: ToolName}, true},
		{&search.InterpretedFilter{Field: "handle", Value: ToolName + "#7"}, true},
		{&search.InterpretedFilter{Field: "id", Value: "7"}, true},
		{&search.InterpretedFilter{Field: "ref", Value: "7"}, true},
		{&search.InterpretedFilter{Field: "tool", Value: "read"}, false},
		{&search.InterpretedFilter{Field: "tool", Value: ToolName, Negated: true}, false},
	}
	for _, terms := range termSets {
		for _, f := range filters {
			in := search.SearchInterpretation{FTSTerms: terms}
			if f.filter != nil {
				in.Filters = []search.InterpretedFilter{*f.filter}
			}
			kept := hits
			if !queryTargetsRecall(in) {
				kept = filterSelfReferentialRecallHits(hits)
			}
			want := 1
			if f.targets {
				want = len(hits)
			}
			if len(kept) != want {
				t.Fatalf("terms %v, filter %+v: kept %d hits, want %d", terms, f.filter, len(kept), want)
			}
		}
	}
}
