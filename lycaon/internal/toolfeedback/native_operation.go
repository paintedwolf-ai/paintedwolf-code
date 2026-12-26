package toolfeedback

import (
	"context"

	"github.com/lycaon/lycaon/internal/curationctx"
	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolrejection"
)

// RejectNativeObservation renders a reached native operation beneath the actual
// program model call. submitted is the frozen outer argument object; native
// operation inputs never replace the standard tool_args observation.
func (bp *BlockPlane) RejectNativeObservation(ctx context.Context, tool, profile string, submitted map[string]any, operation toolcontract.BoundOperation, rejection *toolrejection.ToolReject) error {
	return bp.rejectFromObservation(ctx, oar.AnchorToolRejected, tool, profile, submitted, rejection, func(gc *oar.GuardContext) error {
		return gc.ObserveNativeOperation(operation)
	})
}

// EvaluateProgram retains a typed native policy block without rendering or
// re-evaluating it. The actual frame supplies retention through delivery.
func (bp *BlockPlane) EvaluateProgram(ctx context.Context, anchor, tool, profile string, submitted map[string]any, operation *toolcontract.BoundOperation, retain func(context.Context, int64) error) error {
	var observe func(*oar.GuardContext) error
	if operation != nil {
		observe = func(gc *oar.GuardContext) error { return gc.ObserveNativeOperation(*operation) }
	}
	decision, err := bp.evaluateBlock(ctx, anchor, tool, profile, submitted, observe)
	if err != nil || decision == nil {
		return err
	}
	return freezeProgramPolicyBlock(ctx, anchor, decision, operation, retain)
}

// EvaluateRetiredTool judges an operation by the rules that select the retired
// tool which did its work, as the call that tool would have been. A nil
// operation is a call of a structured tool.
func (bp *BlockPlane) EvaluateRetiredTool(ctx context.Context, name, profile string, args map[string]any, operation *toolcontract.BoundOperation, retain func(context.Context, int64) error) error {
	if bp == nil || !bp.Pipeline.SelectsTool(ctx, curationctx.SessionFrom(ctx).SessionID, oar.AnchorToolPreInvoke, name) {
		return nil
	}
	decision, err := bp.evaluateBlock(ctx, oar.AnchorToolPreInvoke, name, profile, args, func(gc *oar.GuardContext) error {
		gc.Invocation.RetiredTool = name
		return nil
	})
	if err != nil || decision == nil {
		return err
	}
	if operation == nil {
		return bp.renderBlock(ctx, oar.AnchorToolPreInvoke, decision)
	}
	return freezeProgramPolicyBlock(ctx, oar.AnchorToolPreInvoke, decision, operation, retain)
}
