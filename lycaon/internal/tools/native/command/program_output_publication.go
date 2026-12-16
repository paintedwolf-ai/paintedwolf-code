package command

import (
	"context"
	"errors"
	"fmt"
	"sync"

	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/invocation"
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
	if refusal == nil {
		refusal = checkProgress(ctx)
	}
	if refusal != nil {
		defer child.release()
		if typed := toolrejection.OwnerFault(operation.Facts().Identity, operation.Facts().Contract.Owner, refusal); typed != nil {
			refusal = typed
		}
		p.noteRefusal(bound, refusal)
		return tools.CommandOutputWrite{}, joinSettle(refusal, p.children.settle(ctx, child, ownerFailure(refusal), false, ""))
	}
	var once sync.Once
	var published commandprogram.OutputPublished
	var finalErr error
	settle := func(ctx context.Context, apply func(context.Context, tools.ToolContext) (commandprogram.OutputPublished, error), cause error) {
		defer child.release()
		if apply == nil {
			result := toolcontract.ProducerResult{Status: 1, Terminal: toolcontract.ProducerFailed, EffectCertainty: toolcontract.NoEffect}
			if cause != nil {
				if typed := toolrejection.OwnerFault(operation.Facts().Identity, operation.Facts().Contract.Owner, cause); typed != nil {
					cause = typed
					p.noteRefusal(bound, typed)
				}
				result = ownerFailure(cause)
			} else {
				result.Evidence = toolcontract.OperationEvidence{Owner: operation.Facts().Contract.Owner, Kind: toolcontract.OutputWithheld}
			}
			finalErr = p.children.settleWith(ctx, child, toolcontract.ProgramChildSettlement{Result: result, HostStopCode: result.StopCode, Conflict: revisionConflict(cause)})
			return
		}
		effect := toolexecution.NativeEffect{Operation: bound, Argv: &review, Inspection: p.run.capture,
			Stage: toolcontract.ExecutionStage{ExecutionID: destination.Invocation.Identity.ExecutionID, OperationID: definition.Operation.Facts().Identity, Argv: []string{destination.Redirect.Operator, path}},
			PrepareReviewed: func(ctx context.Context, values map[string]any, tc tools.ToolContext) (toolexecution.PreparedNativeEffect, error) {
				reviewed, err := tc.Invocation.NativeInputs.Reviewed()
				if err != nil {
					return toolexecution.PreparedNativeEffect{}, err
				}
				if reviewed.ArgumentsDigest() != child.review.ArgumentsDigest() {
					return toolexecution.PreparedNativeEffect{}, &toolrejection.ToolReject{Code: toolrejection.ToolOwnerFailedCode, FailureClass: "owner_error", OwnerRef: definition.Operation.Facts().Contract.Owner, Data: map[string]any{"tool": definition.Operation.Facts().Identity, "path": path, "reviewed_inputs_changed": true}}
				}
				resolved, release, err := toolcontract.NewReviewedOperationInputs(ctx, p.run.memory, values)
				if err != nil {
					return toolexecution.PreparedNativeEffect{}, err
				}
				defer release()
				if resolved.ArgumentsDigest() != child.review.ArgumentsDigest() {
					return toolexecution.PreparedNativeEffect{}, &toolrejection.ToolReject{Code: toolrejection.ToolOwnerFailedCode, FailureClass: "owner_error", OwnerRef: definition.Operation.Facts().Contract.Owner, Data: map[string]any{"tool": definition.Operation.Facts().Identity, "path": path, "reviewed_inputs_changed": true}}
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
		marker := &invocation.ProgramAdmissionRecorder{Recorder: p.run.recorder, Inputs: p.run.capture}
		result, err := p.run.executor.InvokeNative(ctx, p.run.frame, p.run.surface, p.run.memory, p.run.progress, marker, effect, p.run.tc)
		p.noteRefusal(bound, err)
		finalErr = errors.Join(err, p.children.settleWith(ctx, child, toolcontract.ProgramChildSettlement{Result: result.Producer, OwnerInvoked: result.OwnerInvoked || marker.OwnerStartRecorded, HostStopCode: result.HostStopCode, AcceptedRevision: published.AcceptedRevision, PublishedRevision: published.PublishedRevision, Conflict: revisionConflict(err)}))
	}
	return tools.CommandOutputWrite{Publish: func(ctx context.Context, apply func(context.Context, tools.ToolContext) (commandprogram.OutputPublished, error)) (commandprogram.OutputPublished, error) {
		once.Do(func() { settle(ctx, apply, nil) })
		return published, finalErr
	}, Abandon: func(ctx context.Context, cause error) error {
		once.Do(func() { settle(ctx, nil, cause) })
		return finalErr
	}}, nil
}

func (p *programPublication) noteRefusal(bound toolcontract.BoundOperation, err error) {
	if toolrejection.AsToolReject(err) == nil {
		return
	}
	p.shared.mu.Lock()
	defer p.shared.mu.Unlock()
	if p.shared.rejected == nil {
		p.shared.rejected = &nativeRejection{operation: bound, cause: err}
	}
}
