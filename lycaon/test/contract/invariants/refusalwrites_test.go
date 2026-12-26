package invariants_test

import (
	"testing"

	"github.com/lycaon/lycaon/test/contract/invariants"
	"github.com/lycaon/lycaon/test/contract/invariants/invariantstest"
	"github.com/lycaon/lycaon/test/contract/invariants/refusalwrites"
)

const refusalFixture = `package toolrejection

import "errors"

type Hop struct {
	URL   string
	Notes []string
}

type Hops []Hop

type Redirect struct {
	Target     string
	References []string
	Hops       Hops
}

type ToolReject struct {
	Code     string
	Data     map[string]any
	Redirect *Redirect
}

func (e *ToolReject) Error() string { return e.Code }

func cloneValue(v any) any {
	switch v := v.(type) {
	case map[string]any:
		if v == nil {
			return nil
		}
		out := make(map[string]any, len(v))
		for k, val := range v {
			out[k] = cloneValue(val)
		}
		return out
	case []any:
		if v == nil {
			return nil
		}
		out := make([]any, len(v))
		for i, val := range v {
			out[i] = cloneValue(val)
		}
		return out
	case []string:
		return append([]string(nil), v...)
	case [][]string:
		if v == nil {
			return nil
		}
		out := make([][]string, len(v))
		for i, inner := range v {
			out[i] = append([]string(nil), inner...)
		}
		return out
	default:
		return v
	}
}

func (e *ToolReject) Clone() *ToolReject {
	clone := *e
	if e.Data != nil {
		clone.Data = cloneValue(e.Data).(map[string]any)
	}
	if e.Redirect != nil {
		cp := *e.Redirect
		cp.References = append([]string(nil), e.Redirect.References...)
		if e.Redirect.Hops != nil {
			hops := make(Hops, len(e.Redirect.Hops))
			for i, hop := range e.Redirect.Hops {
				hop.Notes = append([]string(nil), hop.Notes...)
				hops[i] = hop
			}
			cp.Hops = hops
		}
		clone.Redirect = &cp
	}
	return &clone
}

func Amend(err error) (*ToolReject, error) {
	var reject *ToolReject
	if !errors.As(err, &reject) {
		return nil, err
	}
	clone := reject.Clone()
	return clone, clone
}
`

// Each kind of way a refusal reaches a function has a form that changes the
// original and one that changes a copy.
func TestRefusalsAreChangedOnlyAsCopies(t *testing.T) {
	t.Parallel()
	const head = `package owner

import (
	"errors"
	"maps"

	"github.com/lycaon/lycaon/internal/toolrejection"
)

var _, _ = errors.New, maps.Clone[map[string]any]

type keeper struct{ kept *toolrejection.ToolReject }

func given(reject *toolrejection.ToolReject) *toolrejection.ToolReject { return reject }
func fresh() *toolrejection.ToolReject {
	return &toolrejection.ToolReject{Data: map[string]any{}}
}
func note(facts map[string]any) { facts["place"] = 1 }

type noter interface{ note(map[string]any) }
type writer struct{}

func (writer) note(facts map[string]any) { facts["place"] = 1 }
`
	rule := invariantstest.Rule(t, refusalwrites.Family, "refusals-are-changed-only-as-copies")
	const ownerFile = "internal/owner/owner.go"
	const defaultFuncKey = "github.com/lycaon/lycaon/internal/owner.f"
	for name, tc := range map[string]struct {
		source string
		sites  int
		line   int
		key    string
	}{
		"made here":                            {source: `func f() { r := fresh(); r.Data["place"] = 1 }`},
		"cloned here":                          {source: `func f(r *toolrejection.ToolReject) { r = r.Clone(); r.Data["place"] = 1; r.Code = "x" }`},
		"a parameter":                          {source: `func f(r *toolrejection.ToolReject) { r.Data["place"] = 1 }`, sites: 1},
		"a parameter's field":                  {source: `func f(r *toolrejection.ToolReject) { r.Code = "x" }`, sites: 1},
		"taken from an error":                  {source: `func f(err error) { var r *toolrejection.ToolReject; if errors.As(err, &r) { r.Data["place"] = 1 } }`, sites: 1},
		"amended from an error":                {source: `func f(err error) { if r, _ := toolrejection.Amend(err); r != nil { r.Data["place"] = 1 } }`},
		"passed on by a helper":                {source: `func f(r *toolrejection.ToolReject) { given(r).Data["place"] = 1 }`, sites: 1},
		"a copy passed on by a helper":         {source: `func f(r *toolrejection.ToolReject) { given(r.Clone()).Data["place"] = 1 }`},
		"kept in a field":                      {source: `func (k *keeper) f() { k.kept.Data["place"] = 1 }`, sites: 1, key: "(*github.com/lycaon/lycaon/internal/owner.keeper).f"},
		"a copy of a kept one":                 {source: `func (k *keeper) f() { r := k.kept.Clone(); r.Data["place"] = 1 }`},
		"a shallow copy":                       {source: `func f(r *toolrejection.ToolReject) { s := *r; s.Data["place"] = 1 }`, sites: 1},
		"a shallow copy with a map of its own": {source: `func f(r *toolrejection.ToolReject) { s := *r; s.Data = maps.Clone(r.Data); s.Data["place"] = 1 }`},
		"a nested map of a shallow copy": {source: `func f(r *toolrejection.ToolReject) {
	s := *r
	s.Data = maps.Clone(r.Data)
	if inner, ok := s.Data["inner"].(map[string]any); ok {
		inner["place"] = 1
	}
}`, sites: 1, line: 29},
		"facts given to a function that writes": {source: `func f(r *toolrejection.ToolReject) { note(r.Data) }`, sites: 1},
		"facts given through an interface":      {source: `func f(n noter, r *toolrejection.ToolReject) { n.note(r.Data) }`, sites: 1},
		"a function value":                      {source: `func f(g func(map[string]any), r *toolrejection.ToolReject) { g(r.Data) }`, sites: 1},
		"returned by a function value":          {source: `func f(g func() *toolrejection.ToolReject) { g().Data["place"] = 1 }`, sites: 1},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			outcome := invariantstest.Passes
			if tc.sites > 0 {
				outcome = invariantstest.Violates
			}
			corpus := invariantstest.Fixture(t, map[string]string{
				"lycaon/internal/toolrejection/tool_reject.go": refusalFixture,
				"lycaon/" + ownerFile:                          head + "\n" + tc.source + "\n",
			})
			defer corpus.Close()
			result := invariants.Evaluate(corpus, rule)
			invariantstest.Expect(t, result, outcome, tc.sites)
			if outcome == invariantstest.Violates {
				line := tc.line
				if line == 0 {
					line = 25
				}
				key := tc.key
				if key == "" {
					key = defaultFuncKey
				}
				invariantstest.ExpectSite(t, result.Violations, ownerFile, line, key)
			}
		})
	}
}

func TestRefusalsWrittenThroughExternalHelperPackage(t *testing.T) {
	t.Parallel()
	rule := invariantstest.Rule(t, refusalwrites.Family, "refusals-are-changed-only-as-copies")
	const helperPkg = `package helper

func Mutate(facts map[string]any) { facts["place"] = 1 }
func Read(facts map[string]any) any { return facts["place"] }
`
	const ownerFile = "internal/owner/owner.go"
	for name, tc := range map[string]struct {
		body    string
		outcome invariantstest.Outcome
		sites   int
	}{
		"mutating helper in package without toolrejection import": {
			body:    `func f(r *toolrejection.ToolReject) { helper.Mutate(r.Data) }`,
			outcome: invariantstest.Violates,
			sites:   1,
		},
		"read-only helper in package without toolrejection import": {
			body:    `func f(r *toolrejection.ToolReject) any { return helper.Read(r.Data) }`,
			outcome: invariantstest.Passes,
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			corpus := invariantstest.Fixture(t, map[string]string{
				"lycaon/internal/toolrejection/tool_reject.go": refusalFixture,
				"lycaon/internal/helper/helper.go":             helperPkg,
				"lycaon/" + ownerFile: `package owner

import (
	"github.com/lycaon/lycaon/internal/helper"
	"github.com/lycaon/lycaon/internal/toolrejection"
)

` + tc.body + "\n",
			})
			defer corpus.Close()
			result := invariants.Evaluate(corpus, rule)
			invariantstest.Expect(t, result, tc.outcome, tc.sites)
			if tc.outcome == invariantstest.Violates {
				invariantstest.ExpectSite(t, result.Violations, ownerFile, 8, "github.com/lycaon/lycaon/internal/owner.f")
			}
		})
	}
}

func TestRefusalsThroughReturnedFactsAndNestedLists(t *testing.T) {
	t.Parallel()
	rule := invariantstest.Rule(t, refusalwrites.Family, "refusals-are-changed-only-as-copies")
	const head = `package owner

import (
	"maps"

	"github.com/lycaon/lycaon/internal/toolrejection"
)

var _ = maps.Clone[map[string]any]

func facts(r *toolrejection.ToolReject) map[string]any { return r.Data }
`
	const ownerFile = "internal/owner/owner.go"
	const funcKey = "github.com/lycaon/lycaon/internal/owner.f"
	for name, tc := range map[string]struct {
		source string
		sites  int
		line   int
	}{
		"returned facts shared": {
			source: `func f(r *toolrejection.ToolReject) { facts(r)["place"] = 1 }`,
			sites:  1,
			line:   13,
		},
		"returned facts copied with Clone": {
			source: `func f(r *toolrejection.ToolReject) { facts(r.Clone())["place"] = 1 }`,
		},
		"returned facts copied only on the outside": {
			source: `func f(r *toolrejection.ToolReject) {
	s := *r
	s.Data = maps.Clone(r.Data)
	if inner, ok := facts(&s)["inner"].(map[string]any); ok {
		inner["place"] = 1
	}
}`,
			sites: 1,
			line:  17,
		},
		"nested list element shared": {
			source: `func f(r *toolrejection.ToolReject) { r.Redirect.References[0] = "x" }`,
			sites:  1,
			line:   13,
		},
		"nested list element copied with Clone": {
			source: `func f(r *toolrejection.ToolReject) { r = r.Clone(); r.Redirect.References[0] = "x" }`,
		},
		"nested list element on shallow refusal copy": {
			source: `func f(r *toolrejection.ToolReject) { s := *r; s.Redirect.References[0] = "x" }`,
			sites:  1,
			line:   13,
		},
		"nested list element on shallow nested struct copy": {
			source: `func f(r *toolrejection.ToolReject) { s := *r; p := *r.Redirect; s.Redirect = &p; s.Redirect.References[0] = "x" }`,
			sites:  1,
			line:   13,
		},
		"named slice of structs field write shared": {
			source: `func f(r *toolrejection.ToolReject) { r.Redirect.Hops[0].URL = "x" }`,
			sites:  1,
			line:   13,
		},
		"named slice of structs nested slice write shared": {
			source: `func f(r *toolrejection.ToolReject) { r.Redirect.Hops[0].Notes[0] = "x" }`,
			sites:  1,
			line:   13,
		},
		"named slice of structs copied with Clone": {
			source: `func f(r *toolrejection.ToolReject) { r = r.Clone(); r.Redirect.Hops[0].URL = "x"; r.Redirect.Hops[0].Notes[0] = "y" }`,
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			outcome := invariantstest.Passes
			if tc.sites > 0 {
				outcome = invariantstest.Violates
			}
			corpus := invariantstest.Fixture(t, map[string]string{
				"lycaon/internal/toolrejection/tool_reject.go": refusalFixture,
				"lycaon/" + ownerFile:                          head + "\n" + tc.source + "\n",
			})
			defer corpus.Close()
			result := invariants.Evaluate(corpus, rule)
			invariantstest.Expect(t, result, outcome, tc.sites)
			if outcome == invariantstest.Violates {
				invariantstest.ExpectSite(t, result.Violations, ownerFile, tc.line, funcKey)
			}
		})
	}
}

func TestRefusalsThroughHelperNestedPhiAndAppend(t *testing.T) {
	t.Parallel()
	rule := invariantstest.Rule(t, refusalwrites.Family, "refusals-are-changed-only-as-copies")
	const head = `package owner

import (
	"maps"
	"slices"

	"github.com/lycaon/lycaon/internal/toolrejection"
)

var _, _ = maps.Clone[map[string]any], slices.Clone[[]string]

func mutateNested(facts map[string]any) {
	if list, ok := facts["items"].([]string); ok {
		list[0] = "x"
	}
}

func copyNested(facts map[string]any) {
	if list, ok := facts["items"].([]string); ok {
		cp := slices.Clone(list)
		cp[0] = "x"
	}
}

func mutateNestedThroughShallowClone(facts map[string]any) {
	cp := maps.Clone(facts)
	if list, ok := cp["items"].([]string); ok {
		list[0] = "x"
	}
}

func writeChosen(cond bool, a, b map[string]any) {
	m := a
	if cond {
		m = b
	}
	m["place"] = 1
}

func resetList(list []string, x string) []string {
	return append(list[:0], x)
}
`
	const ownerFile = "internal/owner/owner.go"
	const funcKey = "github.com/lycaon/lycaon/internal/owner.f"
	for name, tc := range map[string]struct {
		source string
		sites  int
	}{
		"nested list written through helper": {
			source: `func f(r *toolrejection.ToolReject) { mutateNested(r.Data) }`,
			sites:  1,
		},
		"nested list copied before write in helper": {
			source: `func f(r *toolrejection.ToolReject) { copyNested(r.Data) }`,
		},
		"nested list written through helper on cloned refusal": {
			source: `func f(r *toolrejection.ToolReject) { mutateNested(r.Clone().Data) }`,
		},
		"nested list written through shallow clone in helper": {
			source: `func f(r *toolrejection.ToolReject) { mutateNestedThroughShallowClone(r.Data) }`,
			sites:  1,
		},
		"second parameter of phi written through helper": {
			source: `func f(cond bool, r *toolrejection.ToolReject) { writeChosen(cond, map[string]any{}, r.Data) }`,
			sites:  1,
		},
		"second parameter of phi copied before helper": {
			source: `func f(cond bool, r *toolrejection.ToolReject) { writeChosen(cond, map[string]any{}, maps.Clone(r.Data)) }`,
		},
		"append overwrites resliced refusal list": {
			source: `func f(r *toolrejection.ToolReject) { _ = append(r.Redirect.References[:0], "x") }`,
			sites:  1,
		},
		"append on cloned refusal list": {
			source: `func f(r *toolrejection.ToolReject) { _ = append(slices.Clone(r.Redirect.References)[:0], "x") }`,
		},
		"append through helper overwrites refusal list": {
			source: `func f(r *toolrejection.ToolReject) { _ = resetList(r.Redirect.References, "x") }`,
			sites:  1,
		},
		"append through helper on cloned refusal list": {
			source: `func f(r *toolrejection.ToolReject) { _ = resetList(slices.Clone(r.Redirect.References), "x") }`,
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			outcome := invariantstest.Passes
			if tc.sites > 0 {
				outcome = invariantstest.Violates
			}
			corpus := invariantstest.Fixture(t, map[string]string{
				"lycaon/internal/toolrejection/tool_reject.go": refusalFixture,
				"lycaon/" + ownerFile:                          head + "\n" + tc.source + "\n",
			})
			defer corpus.Close()
			result := invariants.Evaluate(corpus, rule)
			invariantstest.Expect(t, result, outcome, tc.sites)
			if outcome == invariantstest.Violates {
				invariantstest.ExpectSite(t, result.Violations, ownerFile, 44, funcKey)
			}
		})
	}
}

func TestRefusalsCallerShallowCloneDistinguishesNestedFromOuterHelperWrites(t *testing.T) {
	t.Parallel()
	rule := invariantstest.Rule(t, refusalwrites.Family, "refusals-are-changed-only-as-copies")
	const head = `package owner

import (
	"maps"
	"slices"

	"github.com/lycaon/lycaon/internal/toolrejection"
)

var _, _ = maps.Clone[map[string]any], slices.Clone[[][]string]

func mutateNested(facts map[string]any) {
	if items, ok := facts["items"].([]string); ok && len(items) > 0 {
		items[0] = "changed"
	}
}
func replaceOuter(facts map[string]any) {
	facts["items"] = []string{"fresh"}
}
func forwardNested(facts map[string]any) { mutateNested(facts) }
func forwardOuter(facts map[string]any)  { replaceOuter(facts) }

func mutateNestedMatrix(rows [][]string) {
	if len(rows) > 0 && len(rows[0]) > 0 {
		rows[0][0] = "changed"
	}
}
func replaceOuterMatrix(rows [][]string) {
	if len(rows) > 0 {
		rows[0] = []string{"fresh"}
	}
}
func forwardNestedMatrix(rows [][]string) { mutateNestedMatrix(rows) }
func forwardOuterMatrix(rows [][]string)  { replaceOuterMatrix(rows) }

func mutateNestedMapMap(m map[string]map[string]any) { m["facts"]["command"] = "changed" }
func replaceOuterMapMap(m map[string]map[string]any) { m["other"] = nil }
`
	const ownerFile = "internal/owner/owner.go"
	const funcKey = "github.com/lycaon/lycaon/internal/owner.f"
	for name, tc := range map[string]struct {
		source string
		sites  int
	}{
		"caller maps.Clone + nested write in helper": {
			source: `func f(r *toolrejection.ToolReject) { mutateNested(maps.Clone(r.Data)) }`,
			sites:  1,
		},
		"caller maps.Clone + outer replace in helper": {
			source: `func f(r *toolrejection.ToolReject) { replaceOuter(maps.Clone(r.Data)) }`,
		},
		"caller maps.Clone + nested write through two helpers": {
			source: `func f(r *toolrejection.ToolReject) { forwardNested(maps.Clone(r.Data)) }`,
			sites:  1,
		},
		"caller maps.Clone + outer replace through two helpers": {
			source: `func f(r *toolrejection.ToolReject) { forwardOuter(maps.Clone(r.Data)) }`,
		},
		"caller slices.Clone + nested write in list of lists": {
			source: `func f(r *toolrejection.ToolReject) { if rows, ok := r.Data["rows"].([][]string); ok { mutateNestedMatrix(slices.Clone(rows)) } }`,
			sites:  1,
		},
		"caller slices.Clone + outer replace in list of lists": {
			source: `func f(r *toolrejection.ToolReject) { if rows, ok := r.Data["rows"].([][]string); ok { replaceOuterMatrix(slices.Clone(rows)) } }`,
		},
		"caller slices.Clone + nested write through two helpers in list of lists": {
			source: `func f(r *toolrejection.ToolReject) { if rows, ok := r.Data["rows"].([][]string); ok { forwardNestedMatrix(slices.Clone(rows)) } }`,
			sites:  1,
		},
		"caller slices.Clone + outer replace through two helpers in list of lists": {
			source: `func f(r *toolrejection.ToolReject) { if rows, ok := r.Data["rows"].([][]string); ok { forwardOuterMatrix(slices.Clone(rows)) } }`,
		},
		"caller append copy + nested write in list of lists": {
			source: `func f(r *toolrejection.ToolReject) { if rows, ok := r.Data["rows"].([][]string); ok { mutateNestedMatrix(append([][]string(nil), rows...)) } }`,
			sites:  1,
		},
		"caller append copy + outer replace in list of lists": {
			source: `func f(r *toolrejection.ToolReject) { if rows, ok := r.Data["rows"].([][]string); ok { replaceOuterMatrix(append([][]string(nil), rows...)) } }`,
		},
		"caller append single element holding refusal list + nested write": {
			source: `func f(r *toolrejection.ToolReject) { mutateNestedMatrix(append([][]string(nil), r.Redirect.References)) }`,
			sites:  1,
		},
		"caller append single element holding refusal list + outer replace": {
			source: `func f(r *toolrejection.ToolReject) { replaceOuterMatrix(append([][]string(nil), r.Redirect.References)) }`,
		},
		"new map literal holding r.Data + nested write in helper": {
			source: `func f(r *toolrejection.ToolReject) { mutateNestedMapMap(map[string]map[string]any{"facts": r.Data}) }`,
			sites:  1,
		},
		"new map literal holding r.Clone().Data + nested write in helper": {
			source: `func f(r *toolrejection.ToolReject) { mutateNestedMapMap(map[string]map[string]any{"facts": r.Clone().Data}) }`,
		},
		"new map literal holding r.Data + outer replace in helper": {
			source: `func f(r *toolrejection.ToolReject) { replaceOuterMapMap(map[string]map[string]any{"facts": r.Data}) }`,
		},
		"append into zero-capacity three-index slice": {
			source: `func f(r *toolrejection.ToolReject) { _ = append(r.Redirect.References[:0:0], "x") }`,
		},
		"append into uncapped slice": {
			source: `func f(r *toolrejection.ToolReject) { _ = append(r.Redirect.References[:0], "x") }`,
			sites:  1,
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			outcome := invariantstest.Passes
			if tc.sites > 0 {
				outcome = invariantstest.Violates
			}
			corpus := invariantstest.Fixture(t, map[string]string{
				"lycaon/internal/toolrejection/tool_reject.go": refusalFixture,
				"lycaon/" + ownerFile:                          head + "\n" + tc.source + "\n",
			})
			defer corpus.Close()
			result := invariants.Evaluate(corpus, rule)
			invariantstest.Expect(t, result, outcome, tc.sites)
			if outcome == invariantstest.Violates {
				invariantstest.ExpectSite(t, result.Violations, ownerFile, 39, funcKey)
			}
		})
	}
}
