package conditions

import (
	"errors"
	"fmt"

	"github.com/lycaon/lycaon/internal/boolexpr"
	"github.com/lycaon/lycaon/internal/session/posture"
	"github.com/lycaon/lycaon/internal/vocabulary"
	"github.com/lycaon/lycaon/pkg/api"
)

// ErrUnknownPosture distinguishes a misspelled posture from an unregistered predicate.
var ErrUnknownPosture = fmt.Errorf("%w: unknown posture", ErrUnknownCondition)

// CheckPostureArgument checks both supported spellings of a posture comparison.
func CheckPostureArgument(name string) error {
	for _, prefix := range []string{"posture_is:", "posture_is_"} {
		if arg, ok := strings.CutPrefix(name, prefix); ok && !posture.Valid(api.SessionPosture(arg)) {
			return fmt.Errorf("%w %q", ErrUnknownPosture, arg)
		}
	}
	return nil
}

// ParseExpression resolves every name before boolean evaluation can skip a branch.
func (r *ConditionRegistry) ParseExpression(expr string) (boolexpr.Node, error) {
	node, err := boolexpr.Parse(expr)
	if err != nil {
		return nil, err
	}
	// An unknown posture can invalidate one project rule. It must not
	// conceal a different condition error that invalidates the file.
	var postures error
	for _, name := range boolexpr.CollectIdents(node) {
		if err := r.Resolve(name); err != nil {
			if !errors.Is(err, ErrUnknownPosture) {
				return nil, err
			}
			postures = errors.Join(postures, err)
		}
	}
	if postures != nil {
		return nil, postures
	}
	return node, nil
}

func (r *ConditionRegistry) Resolve(name string) error {
	if vocabulary.IsForbidden(name) || vocabulary.IsHostOnlyCondition(name) {
		return fmt.Errorf("%w: %s", ErrForbiddenCondition, name)
	}
	if !r.Has(name) {
		if err := CheckPostureArgument(name); err != nil {
			return err
		}
		return fmt.Errorf("%w: %s", ErrUnknownCondition, name)
	}
	return nil
}

// EvaluateExpression returns an error when a condition that could not be read
// decides the answer.
func (r *ConditionRegistry) EvaluateExpression(node boolexpr.Node, ctx EvalContext) (bool, error) {
	return boolexpr.EvalKnown(node, func(name string) (bool, error) {
		return r.Evaluate(name, ctx)
	})
}
