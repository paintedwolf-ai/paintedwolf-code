// Package toolpolicytest supplies the project rule answers of policy doubles.
package toolpolicytest

import (
	"context"

	"github.com/lycaon/lycaon/internal/rules"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/pkg/api"
)

// NoProjectRules completes a toolpolicy.Engine double whose project has no rules.
type NoProjectRules struct{}

// EvaluateNativeOperation allows every operation.
func (NoProjectRules) EvaluateNativeOperation(context.Context, *api.Session, toolcontract.BoundOperation, map[string]any) error {
	return nil
}

// EvaluateReachedEffect allows every effect.
func (NoProjectRules) EvaluateReachedEffect(context.Context, *api.Session, toolcontract.ReachedEffect) error {
	return nil
}

// NoProjectOverlay completes a toolpolicy.RuleEvaluator double whose project
// has no rules.
type NoProjectOverlay struct{}

// EvaluateProjectOverlay has no rule to apply.
func (NoProjectOverlay) EvaluateProjectOverlay(context.Context, rules.EvalContext) (*rules.RuleOutcome, error) {
	return nil, nil
}
