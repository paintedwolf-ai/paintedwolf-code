package rules

import (
	"fmt"
	"strings"

	"github.com/lycaon/lycaon/internal/boolexpr"
	"github.com/lycaon/lycaon/internal/conditions"
)

// MatchWhen evaluates a rule map through the condition registry. Every leaf must
// hold: a when map is a conjunction. It returns an error when a leaf could not
// be read and no other leaf settles the rule.
func MatchWhen(reg *conditions.ConditionRegistry, when map[string]any, eval EvalContext) (bool, error) {
	if len(when) == 0 {
		return false, nil
	}
	if err := ValidateWhen(reg, when); err != nil {
		return false, err
	}
	leaves, err := CanonicalWhenLeaves(when)
	if err != nil {
		return false, err
	}
	var node boolexpr.Node
	for _, leaf := range leaves {
		var next boolexpr.Node = boolexpr.Ident{Name: leaf.Name}
		if leaf.Negated {
			next = boolexpr.Not{Expr: next}
		}
		if node != nil {
			next = boolexpr.And{Left: node, Right: next}
		}
		node = next
	}
	matched, err := reg.EvaluateExpression(node, eval.EvalContext)
	if err != nil {
		return false, fmt.Errorf("when %q: %w", renderLeaves(leaves), err)
	}
	return matched, nil
}

// ValidateWhen reports whether a rule's when map resolves in the registry.
func ValidateWhen(reg *conditions.ConditionRegistry, when map[string]any) error {
	if len(when) == 0 {
		return fmt.Errorf("empty when map")
	}
	if reg == nil {
		return fmt.Errorf("nil condition registry")
	}
	leaves, err := CanonicalWhenLeaves(when)
	if err != nil {
		return err
	}
	for _, leaf := range leaves {
		if err := reg.Resolve(leaf.Name); err != nil {
			return fmt.Errorf("when %q: %w", renderLeaves(leaves), err)
		}
	}
	return nil
}

func renderLeaves(leaves []WhenLeaf) string {
	parts := make([]string, 0, len(leaves))
	for _, l := range leaves {
		parts = append(parts, l.String())
	}
	return strings.Join(parts, " and ")
}

// MatchWhenExpr evaluates a boolean when expression string via the registry.
// Every expression is parsed; a lone condition name is a one-node tree. It
// returns an error when a condition that could not be read decides the answer.
func MatchWhenExpr(reg *conditions.ConditionRegistry, expr string, eval EvalContext) (bool, error) {
	expr = strings.TrimSpace(expr)
	if expr == "" {
		return false, fmt.Errorf("empty when expression")
	}
	if reg == nil {
		return false, fmt.Errorf("nil condition registry")
	}
	node, err := reg.ParseExpression(expr)
	if err != nil {
		return false, fmt.Errorf("parse when %q: %w", expr, err)
	}
	matched, err := reg.EvaluateExpression(node, eval.EvalContext)
	if err != nil {
		return false, fmt.Errorf("when %q: %w", expr, err)
	}
	return matched, nil
}

// ValidateWhenExpr reports whether every condition an expression names resolves.
// It checks name resolution rather than evaluating: a registered condition may
// fail against an empty context without the rule being wrong.
func ValidateWhenExpr(reg *conditions.ConditionRegistry, expr string) error {
	expr = strings.TrimSpace(expr)
	if expr == "" {
		return fmt.Errorf("empty when expression")
	}
	if reg == nil {
		return fmt.Errorf("nil condition registry")
	}
	_, err := reg.ParseExpression(expr)
	return err
}
