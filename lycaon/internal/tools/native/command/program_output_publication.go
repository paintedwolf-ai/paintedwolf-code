package command

import (
	"context"
	"fmt"
	"sync"

	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/invocation"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolexecution"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
)

func (p *programPublication) admission() tools.CommandOutputAdmission {
	return tools.CommandOutputAdmission{Check: p.checkOutput, Begin: p.beginOutput}
}

func (p *programPublication) checkOutput(ctx context.Context, destination commandprogram.OutputDestination, target tools.CommandOutputTarget) error {
	definition, ok := p.run.registry.Operation("write")
	if !ok {
		return fmt.Errorf("output publication requires write owner")
	}
	if err := p.checkOutputProgress(ctx, definition.Operation, destination, target); err != nil {
		_, err = p.prepareOutput(ctx, destination, target, err)
		return err
	}
	return nil
}

func (p *programPublication) checkOutputProgress(ctx context.Context, operation toolcontract.OperationDefinition, destination commandprogram.OutputDestination, target tools.CommandOutputTarget) error {
	return toolexecution.CheckReachedMutationProgress(ctx, p.run.progress, operation, destination.Invocation, target.AttachedRootID, target.Path)
}

func (p *programPublication) beginOutput(ctx context.Context, destination commandprogram.OutputDestination, target tools.CommandOutputTarget) (tools.CommandOutputWrite, error) {
	return p.prepareOutput(ctx, destination, target, nil)
}

func (p *programPublication) prepareOutput(ctx context.Context, destination commandprogram.OutputDestination, target tools.CommandOutputTarget, refusal error) (tools.CommandOutputWrite, error) {
	definition, ok := p.run.registry.Operation("write")
	if !ok {
		return tools.CommandOutputWrite{}, fmt.Errorf("output publication requires write owner")
	}
	operation := definition.Operation
	checkProgress := func(ctx context.Context) error {
		return p.checkOutputProgress(ctx, operation, destination, target)
	}
	path := target.Path
	bound, err := toolcontract.BindPublication(operation, destination.Invocation, toolcontract.RedirectPublication, destination.Redirect.Operator)
	if err != nil {
		return tools.CommandOutputWrite{}, err
	}
	review := commandprogram.ArgvReview{OperationID: operation.Facts().Identity, Command: destination.Redirect.Operator, Operands: []string{path}, Options: []commandprogram.ReviewedOption{}}
	child, err := p.children.prepareInvocation(ctx, operation, destination.Invocation, destination.Redirect.Operator+" "+target.DisplayPath, review.Arguments(), nil)
	if err != nil {
		return tools.CommandOutputWrite{}, err
	}
	child.bound = bound
	if refusal == nil {
		refusal = checkProgress(ctx)
	}
	if refusal != nil {
		defer child.release()
		return tools.CommandOutputWrite{}, p.children.settleAndNote(ctx, child, commandprogram.CallOutcome{Producer: ownerFailure(refusal)}.Settlement(false), refusal, nil)
	}
	var once sync.Once
	var published commandprogram.OutputPublished
	var finalErr error
	settle := func(ctx context.Context, apply func(context.Context, tools.ToolContext) (commandprogram.OutputPublished, error), cause error) {
		defer child.release()
		if apply == nil {
			result := toolcontract.ProducerResult{Status: 1, Terminal: toolcontract.ProducerFailed, EffectCertainty: toolcontract.EffectNone}
			if cause != nil {
				result = ownerFailure(cause)
			} else {
				result.Evidence = toolcontract.OperationEvidence{Owner: operation.Facts().Contract.Owner, Kind: toolcontract.OutputWithheld}
			}
			settlement := commandprogram.CallOutcome{Producer: result, HostStop: result.StopCode}.Settlement(false)
			settlement.Conflict = revisionConflict(cause)
			finalErr = p.children.settleWith(ctx, child, settlement)
			return
		}
		effect := toolexecution.NativeEffect{Operation: bound, Argv: &review, Inspection: p.run.capture, Check: destination.Check,
			Stage: toolcontract.ExecutionStage{ExecutionID: destination.Invocation.Identity.ExecutionID, OperationID: definition.Operation.Facts().Identity, Argv: []string{destination.Redirect.Operator, path}, Directory: p.run.tc.ActiveRootPath()},
			PrepareReviewed: func(ctx context.Context, values map[string]any, tc tools.ToolContext) (toolexecution.PreparedNativeEffect, error) {
				reviewed, err := tc.Invocation.NativeInputs.Reviewed()
				if err != nil {
					return toolexecution.PreparedNativeEffect{}, err
				}
				if reviewed.ArgumentsDigest() != child.review.ArgumentsDigest() {
					return toolexecution.PreparedNativeEffect{}, &toolrejection.ToolReject{Code: policycode.ToolOwnerFailed, FailureClass: "owner_error", OwnerRef: definition.Operation.Facts().Contract.Owner, Data: map[string]any{"tool": definition.Operation.Facts().Identity, "path": path, "reviewed_inputs_changed": true}}
				}
				resolved, release, err := toolcontract.NewReviewedOperationInputs(ctx, p.run.memory, values)
				if err != nil {
					return toolexecution.PreparedNativeEffect{}, err
				}
				defer release()
				if resolved.ArgumentsDigest() != child.review.ArgumentsDigest() {
					return toolexecution.PreparedNativeEffect{}, &toolrejection.ToolReject{Code: policycode.ToolOwnerFailed, FailureClass: "owner_error", OwnerRef: definition.Operation.Facts().Contract.Owner, Data: map[string]any{"tool": definition.Operation.Facts().Identity, "path": path, "reviewed_inputs_changed": true}}
				}
				return toolexecution.PreparedNativeEffect{Operation: bound, CheckAdmission: checkProgress, InvokeOwner: func(ctx context.Context, tc tools.ToolContext, _ commandprogram.Streams) (toolcontract.ProducerResult, error) {
					var err error
					published, err = apply(ctx, tc)
					if err != nil {
						return ownerFailure(err), err
					}
					return toolcontract.ProducerResult{Status: 0, Terminal: toolcontract.ProducerCompleted, Complete: true, PublicationEligible: true, EffectCertainty: toolcontract.EffectCompleted}, nil
				}}, nil
			},
		}
		tc := p.run.tc
		tc.Files.ApprovedFileAccess, tc.Files.OutputApproval = target.Approved, target.Approval
		marker := &invocation.ProgramAdmissionRecorder{Recorder: p.run.recorder, Inputs: p.run.capture}
		result, err := p.run.executor.InvokeNative(ctx, p.run.frame, p.run.surface, p.run.memory, p.run.progress, marker, effect, tc)
		settlement := result.Outcome().Checked(err).Settlement(result.OwnerInvoked || marker.OwnerStartRecorded)
		settlement.AcceptedRevision, settlement.PublishedRevision = published.AcceptedRevision, published.PublishedRevision
		settlement.Conflict = revisionConflict(err)
		finalErr = p.children.settleAndNote(ctx, child, settlement, err, nil)
	}
	return tools.CommandOutputWrite{Publish: func(ctx context.Context, apply func(context.Context, tools.ToolContext) (commandprogram.OutputPublished, error)) (commandprogram.OutputPublished, error) {
		once.Do(func() { settle(ctx, apply, nil) })
		return published, finalErr
	}, Abandon: func(ctx context.Context, cause error) error {
		once.Do(func() { settle(ctx, nil, cause) })
		return finalErr
	}}, nil
}
