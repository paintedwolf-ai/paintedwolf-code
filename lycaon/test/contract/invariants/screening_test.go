package invariants_test

import (
	"strings"
	"testing"

	"github.com/lycaon/lycaon/test/contract/invariants"
	"github.com/lycaon/lycaon/test/contract/invariants/failclosed"
	"github.com/lycaon/lycaon/test/contract/invariants/invariantstest"
)

var screeningFixture = map[string]string{
	"lycaon/internal/secretmatch/secretmatch.go": `package secretmatch

import "context"

type Match struct{ Start, End int }

type Matcher struct{}

func (m *Matcher) ScreenContext(ctx context.Context, s string) []Match { return m.scan(s) }

func (m *Matcher) scan(s string) []Match { return nil }
`,
	"lycaon/internal/send/send.go": `package send

import (
	"context"

	"github.com/lycaon/lycaon/internal/secretmatch"
)

func walk(value any, visit func(string)) {
	if text, ok := value.(string); ok {
		visit(text)
	}
}

func Clean(ctx context.Context, m *secretmatch.Matcher, values []any) (bool, error) {
	found := 0
	for _, value := range values {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		walk(value, func(text string) { found += len(m.ScreenContext(ctx, text)) })
	}
	return found == 0, nil
}
`,
}

func TestScreeningFamilySeesAStopWithoutAnError(t *testing.T) {
	const matcher, send = "lycaon/internal/secretmatch/secretmatch.go", "lycaon/internal/send/send.go"
	rule := invariantstest.Rule(t, failclosed.Family, "screening-reports-an-early-stop")
	check := func(want invariantstest.Outcome, violations int, file string, edits ...string) {
		t.Helper()
		source := strings.NewReplacer(edits...).Replace(screeningFixture[file])
		if len(edits) > 0 && source == screeningFixture[file] {
			t.Fatal("the edit changed nothing")
		}
		res := invariants.Evaluate(invariantstest.Fixture(t, invariantstest.With(screeningFixture, map[string]string{file: source})), invariantstest.Bare(rule))
		invariantstest.Expect(t, res, want, violations)
	}
	check(invariantstest.Passes, 0, send)
	// The scan itself, the walk over the value, and the caller.
	check(invariantstest.Violates, 1, matcher,
		"m.scan(s) }", "m.scan(ctx, s) }", "scan(s string) []Match { return nil }", "scan(ctx context.Context, s string) []Match { _ = ctx.Err(); return nil }")
	check(invariantstest.Violates, 1, send,
		"func walk(value", "func walk(ctx context.Context, value", "	if text, ok", "	if ctx.Err() != nil {\n		return\n	}\n	if text, ok", "		walk(value", "		walk(ctx, value")
	check(invariantstest.Violates, 1, send,
		"(bool, error)", "bool", "return false, err", "return found == 0", "found == 0, nil", "found == 0")
}
