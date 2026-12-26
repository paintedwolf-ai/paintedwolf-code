package invariants_test

import (
	"testing"

	"github.com/lycaon/lycaon/test/contract/invariants"
	"github.com/lycaon/lycaon/test/contract/invariants/invariantstest"
	"github.com/lycaon/lycaon/test/contract/invariants/refusalwrites"
)

const refusalFixture = `package toolrejection

import "errors"

type ToolReject struct {
	Count int
	Data  map[string]any
}

func (e *ToolReject) Error() string { return "rejected" }

func (e *ToolReject) Clone() *ToolReject {
	clone := *e
	clone.Data = map[string]any{}
	for k, v := range e.Data {
		clone.Data[k] = v
	}
	return &clone
}

func AsToolReject(err error) *ToolReject {
	var tr *ToolReject
	if errors.As(err, &tr) && tr != nil {
		return tr.Clone()
	}
	return nil
}
`

func TestRefusalsExtractedOnlyThroughAsToolReject(t *testing.T) {
	t.Parallel()
	rule := invariantstest.Rule(t, refusalwrites.Family, "refusals-are-changed-only-as-copies")
	const head = `package owner

import (
	"errors"
	"maps"

	"github.com/lycaon/lycaon/internal/toolrejection"
)

var (
	_ = errors.As
	_ = maps.Copy[map[string]any, map[string]any]
)

type myRejectPtr *toolrejection.ToolReject
type aliasRejectPtr = *toolrejection.ToolReject
type rejectConstraint interface {
	*toolrejection.ToolReject
}
type rejectValueConstraint interface {
	toolrejection.ToolReject
}
`
	const ownerFile = "internal/owner/owner.go"
	const funcKey = "github.com/lycaon/lycaon/internal/owner.f"
	for name, tc := range map[string]struct {
		source string
		sites  int
	}{
		"AsToolReject passes": {
			source: `func f(err error) *toolrejection.ToolReject { return toolrejection.AsToolReject(err) }`,
		},
		"errors.As with ToolReject violates": {
			source: `func f(err error) bool { var tr *toolrejection.ToolReject; return errors.As(err, &tr) }`,
			sites:  1,
		},
		"errors.AsType with ToolReject violates": {
			source: `func f(err error) bool { _, ok := errors.AsType[*toolrejection.ToolReject](err); return ok }`,
			sites:  1,
		},
		"type assertion to ToolReject violates": {
			source: `func f(err error) bool { _, ok := err.(*toolrejection.ToolReject); return ok }`,
			sites:  1,
		},
		"type switch on ToolReject violates": {
			source: `func f(err error) bool { switch err.(type) { case *toolrejection.ToolReject: return true }; return false }`,
			sites:  1,
		},
		"named pointer type in type assertion violates": {
			source: `func f(err any) bool { _, ok := err.(myRejectPtr); return ok }`,
			sites:  1,
		},
		"alias pointer type in errors.As violates": {
			source: `func f(err error) bool { var tr aliasRejectPtr; return errors.As(err, &tr) }`,
			sites:  1,
		},
		"generic type parameter matching *ToolReject in type assertion violates": {
			source: `func f[T rejectConstraint](err error) bool { _, ok := err.(T); return ok }`,
			sites:  1,
		},
		"generic pointer type parameter *T matching ToolReject in errors.As violates": {
			source: `func f[T rejectValueConstraint](err error) bool { var tr *T; return errors.As(err, &tr) }`,
			sites:  1,
		},
		"errors.As implementation target.(**ToolReject) passes": {
			source: `func f(target any) bool { _, ok := target.(**toolrejection.ToolReject); return ok }`,
		},
		"direct field assignment on *ToolReject parameter violates": {
			source: `func f(r *toolrejection.ToolReject) { r.Data = map[string]any{} }`,
			sites:  1,
		},
		"direct Data map write on *ToolReject parameter violates": {
			source: `func f(r *toolrejection.ToolReject) { r.Data["k"] = 1 }`,
			sites:  1,
		},
		"delete on *ToolReject parameter Data violates": {
			source: `func f(r *toolrejection.ToolReject) { delete(r.Data, "k") }`,
			sites:  1,
		},
		"clear on *ToolReject parameter Data violates": {
			source: `func f(r *toolrejection.ToolReject) { clear(r.Data) }`,
			sites:  1,
		},
		"conditional clone then write through parameter violates": {
			source: `func f(r *toolrejection.ToolReject, copyFirst bool) { if copyFirst { r = r.Clone() }; r.Data["k"] = 1 }`,
			sites:  1,
		},
		"else branch after clone write through parameter violates": {
			source: `func f(r *toolrejection.ToolReject, copyFirst bool) { if copyFirst { r = r.Clone() } else { r.Data["k"] = 1 } }`,
			sites:  1,
		},
		"copy under its own name passes": {
			source: `func f(r *toolrejection.ToolReject) { own := r.Clone(); own.Data["k"] = 1 }`,
		},
		"write through outer parameter inside closure violates": {
			source: `func f(r *toolrejection.ToolReject) { func() { r.Data["k"] = 1 }() }`,
			sites:  1,
		},
		"dereference assignment on *ToolReject parameter violates": {
			source: `func f(r *toolrejection.ToolReject) { *r = toolrejection.ToolReject{} }`,
			sites:  1,
		},
		"increment on *ToolReject parameter field violates": {
			source: `func f(r *toolrejection.ToolReject) { r.Count++ }`,
			sites:  1,
		},
		"maps.Copy into *ToolReject parameter Data violates": {
			source: `func f(r *toolrejection.ToolReject) { maps.Copy(r.Data, map[string]any{"k": 1}) }`,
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
				invariantstest.ExpectSite(t, result.Violations, ownerFile, 24, funcKey)
			}
		})
	}
}
