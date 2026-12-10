package invocation

import (
	"context"
	"database/sql"
	_ "embed"
	"encoding/json"
	"fmt"

	"github.com/lycaon/lycaon/internal/toolcontract"
)

// preparedNativeStart holds the reviewed facts encoded before writer admission.
type preparedNativeStart struct {
	operation      toolcontract.BoundOperation
	inputs         toolcontract.ReviewedOperationInputs
	modelCallID    string
	scope, classes []byte
}

func prepareNativeStart(operation toolcontract.BoundOperation, modelCallID string, inputs toolcontract.ReviewedOperationInputs) (preparedNativeStart, error) {
	start := preparedNativeStart{operation: operation, inputs: inputs, modelCallID: modelCallID}
	in := operation.Invocation()
	if err := in.Validate(); err != nil {
		return start, err
	}
	if in.Kind != toolcontract.ProgramChildInvocation || modelCallID == "" || !validDigest(inputs.ArgumentsDigest()) {
		return start, fmt.Errorf("native child requires actual outer model call")
	}
	var err error
	start.classes, err = json.Marshal(operation.Effects().Classes())
	if err != nil {
		return start, err
	}
	start.scope, err = json.Marshal(in.Scope)
	return start, err
}

// A committed start marker requires recovery if no owner result is recorded.
func (s preparedNativeStart) record(ctx context.Context, tx *sql.Tx, reference string) error {
	operation := s.operation
	in := operation.Invocation()
	digest, representation := s.inputs.ArgumentsDigest(), s.inputs.Representation()
	if err := chargeProgramTrace(ctx, tx, in.Identity.ProgramID, 1, int64(len(digest)+len(reference)+len(representation)+len(operation.Command())+len(operation.Mode())+len(s.classes)), traceChargeNonTerminal); err != nil {
		return err
	}
	result, err := tx.ExecContext(ctx, startNativeExecutionSQL, digest, reference, representation, operation.Command(), operation.Mode(), string(s.classes), in.Identity.ExecutionID, in.Identity.ProgramID, in.Identity.NodeID, in.Identity.ParentExecutionID, in.ActorID, string(s.scope), operation.Definition().Digest(), in.SessionID, s.modelCallID)
	if err != nil {
		return err
	}
	return oneProgramTransition(result)
}

//go:embed start_native_execution.sql
var startNativeExecutionSQL string
