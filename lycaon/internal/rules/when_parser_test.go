package rules

import (
	"errors"
	"testing"

	"github.com/lycaon/lycaon/internal/boolexpr"
	"github.com/lycaon/lycaon/internal/conditions"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestWhenParserParenthesesOverridePrecedence(t *testing.T) {
	grouped, err := boolexpr.Parse("(a or b) and c")
	testutil.FailErr(t, "boolexpr.Parse grouped failed", err)
	ungrouped, err := boolexpr.Parse("a or b and c")
	testutil.FailErr(t, "boolexpr.Parse ungrouped failed", err)

	// Discriminating case: (true or false) and false is false, while
	// ungrouped true or (false and false) is true.
	discriminating := map[string]bool{"a": true, "b": false, "c": false}
	if boolexpr.Eval(grouped, func(name string) bool { return discriminating[name] }) {
		t.Fatal("expected (a or b) and c to be false for {a:true, b:false, c:false}")
	}
	if !boolexpr.Eval(ungrouped, func(name string) bool { return discriminating[name] }) {
		t.Fatal("expected ungrouped a or b and c to be true for {a:true, b:false, c:false}")
	}

	env := map[string]bool{"a": false, "b": true, "c": true}
	if !boolexpr.Eval(grouped, func(name string) bool { return env[name] }) {
		t.Fatal("expected (a or b) and c to be true")
	}
	env["b"] = false
	if boolexpr.Eval(grouped, func(name string) bool { return env[name] }) {
		t.Fatal("expected false when b is false and a is false")
	}
}

func TestWhenParserAndOrNotPrecedence(t *testing.T) {
	node, err := boolexpr.Parse("a and b or c")
	testutil.FailErr(t, "boolexpr.Parse failed", err)
	env := map[string]bool{"a": false, "b": true, "c": true}
	got := boolexpr.Eval(node, func(name string) bool { return env[name] })
	if !got {
		t.Fatal("expected (a and b) or c to be true")
	}
}

func TestWhenParserUnknownIdentifierFailsAtEval(t *testing.T) {
	reg := conditions.NewRegistry()
	node, err := boolexpr.Parse("unknown_leaf")
	testutil.FailErr(t, "boolexpr.Parse failed", err)
	ok, err := reg.Evaluate("unknown_leaf", conditions.EvalContext{})
	if err == nil || ok {
		t.Fatalf("ok=%v err=%v", ok, err)
	}
	_ = boolexpr.Eval(node, func(name string) bool {
		v, _ := reg.Evaluate(name, conditions.EvalContext{})
		return v
	})
}

func TestMatchWhenExprViaRegistry(t *testing.T) {
	reg := conditions.NewRegistry()
	_ = reg.Register("workflow_active", func(_ conditions.EvalContext) (bool, error) { return true, nil })
	ok, err := MatchWhenExpr(reg, "workflow_active and workflow_active", EvalContext{})
	if err != nil || !ok {
		t.Fatalf("ok=%v err=%v", ok, err)
	}
}

// A when map with one falsy key is the negation of that condition, and its
// canonical form carries no operator to scan for.
func TestMatchWhenSingleFalsyKeyNegates(t *testing.T) {
	reg := conditions.NewRegistry()
	_ = reg.Register("workflow_active", func(_ conditions.EvalContext) (bool, error) { return true, nil })
	_ = reg.Register("workflow_paused", func(_ conditions.EvalContext) (bool, error) { return false, nil })

	ok, err := MatchWhen(reg, map[string]any{"workflow_active": false}, EvalContext{})
	if err != nil {
		t.Fatalf("negated true condition errored: %v", err)
	}
	if ok {
		t.Fatal("when {workflow_active: false} must not match while workflow_active holds")
	}

	ok, err = MatchWhen(reg, map[string]any{"workflow_paused": false}, EvalContext{})
	if err != nil {
		t.Fatalf("negated false condition errored: %v", err)
	}
	if !ok {
		t.Fatal("when {workflow_paused: false} must match while workflow_paused is false")
	}
}

// A parameterized id carries characters no expression grammar bounds, so the
// map form must never round-trip through rendered text.
func TestMatchWhenParameterizedIdSurvivesNegation(t *testing.T) {
	reg := conditions.NewRegistry()
	_ = reg.RegisterParameterized("var_equals:", func(_ conditions.EvalContext) (bool, error) {
		return false, nil
	})
	ok, err := MatchWhen(reg, map[string]any{"var_equals:plan.status,draft": false}, EvalContext{})
	if err != nil {
		t.Fatalf("parameterized negation errored: %v", err)
	}
	if !ok {
		t.Fatal("negation of a false parameterized condition must match")
	}
}

// An unregistered condition can never match, so it is an authoring error.
func TestMatchWhenUnknownConditionIsAnError(t *testing.T) {
	reg := conditions.NewRegistry()
	if _, err := MatchWhen(reg, map[string]any{"nope": true}, EvalContext{}); err == nil {
		t.Fatal("unknown condition must surface as an error")
	}
	if err := ValidateWhen(reg, map[string]any{"nope": true}); err == nil {
		t.Fatal("validation must reject an unknown condition")
	}
}

func TestEvaluateOrderedRulesRetainsReadErrorUnlessLaterRuleDenies(t *testing.T) {
	readErr := errors.New("state store unavailable")
	reg := conditions.NewRegistry()
	testutil.FailErr(t, "register broken", reg.Register("scan_stale", func(conditions.EvalContext) (bool, error) {
		return false, readErr
	}))
	testutil.FailErr(t, "register unmatched", reg.Register("tool_is_write", func(conditions.EvalContext) (bool, error) {
		return false, nil
	}))
	testutil.FailErr(t, "register matched", reg.Register("workflow_active", func(conditions.EvalContext) (bool, error) {
		return true, nil
	}))

	// When no later rule denies, the remembered read error must surface instead of allowing.
	outcome, err := evaluateOrderedRules(t.Context(), reg, []RuleEntry{
		{When: map[string]any{"scan_stale": true}},
		{When: map[string]any{"tool_is_write": true}},
	}, EvalContext{})
	if !errors.Is(err, readErr) || outcome != nil {
		t.Fatalf("evaluateOrderedRules(error + unmatched) = (%+v, %v), want (nil, %v)", outcome, err, readErr)
	}

	// When a later rule denies, that denial wins over the earlier read error.
	denyRule := RuleEntry{When: map[string]any{"workflow_active": true}}
	denyRule.Then.Deny.Message = "blocked by later rule"
	outcome, err = evaluateOrderedRules(t.Context(), reg, []RuleEntry{
		{When: map[string]any{"scan_stale": true}},
		denyRule,
	}, EvalContext{})
	if err != nil || outcome == nil || outcome.Allowed || outcome.Message != "blocked by later rule" {
		t.Fatalf("evaluateOrderedRules(error + deny) = (%+v, %v), want denial", outcome, err)
	}

	// Control: unmatched rules without any read error allow the call.
	outcome, err = evaluateOrderedRules(t.Context(), reg, []RuleEntry{{When: map[string]any{"tool_is_write": true}}}, EvalContext{})
	if err != nil || outcome == nil || !outcome.Allowed {
		t.Fatalf("evaluateOrderedRules(unmatched) = (%+v, %v), want Allowed=true", outcome, err)
	}
}
