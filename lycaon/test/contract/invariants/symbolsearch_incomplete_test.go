package invariants_test

import (
	"testing"

	"github.com/lycaon/lycaon/test/contract/invariants"
	"github.com/lycaon/lycaon/test/contract/invariants/failclosed"
	"github.com/lycaon/lycaon/test/contract/invariants/invariantstest"
)

func TestSymbolSearchIncompleteFollowsGaps(t *testing.T) {
	t.Parallel()
	rule := invariantstest.Rule(t, failclosed.Family, "symbolsearch-incomplete-follows-gaps")

	base := map[string]string{
		"lycaon/internal/symbolsearch/search.go": `package symbolsearch

type Coverage struct{ Gaps []string }
func (c Coverage) Incomplete() bool { return len(c.Gaps) > 0 }
type Pass struct{ Partial bool }
type Result struct {
	Coverage Coverage
	Passes   []Pass
}
func (r Result) Incomplete() bool { return r.Coverage.Incomplete() }

func timedOut() Result {
	return Result{
		Coverage: Coverage{Gaps: []string{"time_budget"}},
		Passes:   []Pass{{Partial: true}},
	}
}
`,
	}

	for name, tc := range map[string]struct {
		override string
		want     invariantstest.Outcome
		line     int
		key      string
	}{
		"derived from coverage gaps": {want: invariantstest.Passes},
		"stored Incomplete bool field on Result": {
			override: `package symbolsearch

type Coverage struct{ Gaps []string }
type Pass struct{ Partial bool }
type Result struct {
	Incomplete bool
	Coverage   Coverage
	Passes     []Pass
}
`,
			want: invariantstest.Violates,
		},
		"partial pass without coverage": {
			override: `package symbolsearch

type Coverage struct{ Gaps []string }
func (c Coverage) Incomplete() bool { return len(c.Gaps) > 0 }
type Pass struct{ Partial bool }
type Result struct {
	Coverage Coverage
	Passes   []Pass
}
func (r Result) Incomplete() bool { return r.Coverage.Incomplete() }

func timedOut() Result {
	return Result{
		Passes: []Pass{{Partial: true}},
	}
}
`,
			want: invariantstest.Violates, line: 13, key: "Result.PartialWithoutCoverage",
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			tree := map[string]string{"lycaon/internal/symbolsearch/search.go": base["lycaon/internal/symbolsearch/search.go"]}
			if tc.override != "" {
				tree["lycaon/internal/symbolsearch/search.go"] = tc.override
			}
			res := invariants.Evaluate(invariantstest.Fixture(t, tree), rule)
			invariantstest.Expect(t, res, tc.want, 1)
			if tc.key != "" {
				invariantstest.ExpectSite(t, res.Violations, "lycaon/internal/symbolsearch/search.go", tc.line, 9, invariants.ID{Call: "check", Finding: "violation", Key: tc.key})
			}
		})
	}
}
