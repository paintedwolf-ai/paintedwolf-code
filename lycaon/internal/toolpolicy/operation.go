package toolpolicy

import (
	"context"
	"errors"

	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/pkg/api"
)

// ErrRulesUnavailable reports an act that no rule could be asked about.
var ErrRulesUnavailable = errors.New("the rules for a change of records are not available")

// OperationRules judges rows of a session's records by the same rules as calls.
type OperationRules interface {
	EvaluateOperation(ctx context.Context, sess *api.Session, op recordrelations.WriteOperation, row map[string]any) error
}

// NewOperationRules constructs the policy's answer for rows.
func NewOperationRules(deps EngineDeps) OperationRules { return &engine{deps: deps} }

// EvaluateOperation applies to a row of the session's records what
// EvaluateInvoke applies to a tool call. Rules know the operation by its lasting
// name and its declared facts, and read the row's columns as arguments. An act
// that the rules cannot be asked about does not run.
//
// It reads the workflow as it is now: an earlier statement of the same call may
// have moved it since the turn began.
func (e *engine) EvaluateOperation(ctx context.Context, sess *api.Session, op recordrelations.WriteOperation, row map[string]any) error {
	if e == nil || sess == nil || e.deps.Rules == nil {
		return ErrRulesUnavailable
	}
	ctx = WithCoordinatorTurnFrame(ctx, nil)
	for _, tool := range op.ReleasedTools {
		if err := e.evaluatePreInvoke(ctx, sess, tool, row); err != nil {
			return err
		}
	}
	if op.Is(recordrelations.FactStartsWorker) {
		if err := e.refuseUnavailable(ctx, sess, op.ID, row); err != nil {
			return err
		}
	}
	return e.EvaluateInvoke(ctx, sess, op.ID, row)
}
