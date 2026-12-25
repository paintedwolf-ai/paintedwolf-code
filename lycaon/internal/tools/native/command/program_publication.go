package command

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"sync"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/invocation"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolexecution"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
)

// programPublication is one program's accepted-document publication and
// redirected output admission. Each write it starts is a child with its own
// receipt, prepared and settled through children; the first typed refusal
// any of them meets is recorded in the program's shared dispatch state.
type programPublication struct {
	run      *programRun
	children childReceipts
	shared   *dispatchShared
}

// programDocuments publishes a program's accepted documents once, however many
// of its operations wait for them.
type programDocuments struct {
	once    sync.Once
	err     error
	publish func(context.Context, tools.ToolContext, *toolcontract.ProgramMemory, tools.EditorDocumentPublication) (tools.EditorDocumentApplied, error)
}

// childReceipts prepares and settles the receipt of one reached child.
type childReceipts interface {
	prepareInvocation(ctx context.Context, definition toolcontract.OperationDefinition, invocation toolcontract.OperationInvocation, display string, inputs map[string]any, gap *toolcontract.NativeGap) (programChild, error)
	settle(ctx context.Context, child programChild, result toolcontract.ProducerResult, ownerInvoked bool, hostStop string) error
	settleWith(ctx context.Context, child programChild, settlement toolcontract.ProgramChildSettlement) error
}

// publishAccepted is entered only by an admitted program owner. Its
// preparation writes use separate native admission and receipts, not the read's
// permission. The direct InvokeNative below does not reenter this once barrier.
func (p *programPublication) publishAccepted(ctx context.Context, parent toolcontract.OperationInvocation) error {
	p.run.documents.once.Do(func() {
		p.run.documents.err = preparationFailure(p.publishDocuments(ctx, parent), toolcontract.EffectNone)
	})
	return p.run.documents.err
}

func (p *programPublication) publishDocuments(ctx context.Context, parent toolcontract.OperationInvocation) error {
	documents, ok := tools.ProjectDocuments(p.run.tc)
	if !ok {
		return nil
	}
	mutation, _ := toolcontract.NewCommandEffects(toolcontract.CommandMutation)
	if !p.run.surface.AllowsEffects(mutation) {
		return nil
	}
	write, ok := p.run.registry.Operation("write")
	if !ok {
		return fmt.Errorf("accepted document publication requires the write owner")
	}
	definition := write.Operation
	bound, err := toolcontract.BindPublication(definition, parent, toolcontract.AcceptedDocumentPublication, "")
	if err != nil {
		return err
	}
	if err := p.run.surface.ValidateOperation(bound); err != nil {
		//nolint:nilerr // Surfaces without write authority skip accepted-document publication.
		return nil
	}
	seen := map[string]bool{}
	for _, root := range p.run.tc.Source.Roots {
		branch, err := p.run.tc.SourceBranch(root.ID)
		if err != nil {
			return err
		}
		if seen[branch.String()] {
			continue
		}
		seen[branch.String()] = true
		err = documents.VisitAgentPublications(ctx, p.run.tc.Identity.ProjectID, branch, p.run.tc.Identity.SessionID, p.run.tc.Identity.UserTurn, p.run.tc.Identity.ToolCallID, func(candidate tools.EditorDocumentPublicationCandidate) error {
			release, err := p.run.memory.ReserveProgramState(ctx, candidate.DraftBytes+candidate.BaseBytes+2048)
			if err != nil {
				return commandDocumentBudgetError(err)
			}
			defer release()
			publication, err := candidate.Load(ctx)
			if err != nil {
				return err
			}
			for _, attached := range p.run.tc.Source.Roots {
				if attached.ID == publication.RootID {
					publication.Path = filepath.Join(attached.Path, filepath.FromSlash(publication.Path))
					break
				}
			}
			return p.publishDocument(ctx, parent, definition, publication)
		})
		if err != nil {
			return err
		}
	}
	return nil
}

func (p *programPublication) publishDocument(ctx context.Context, parent toolcontract.OperationInvocation, definition toolcontract.OperationDefinition, publication tools.EditorDocumentPublication) error {
	if p.run.documents.publish == nil {
		return fmt.Errorf("accepted document publication requires the write owner")
	}
	invocationID := parent
	invocationID.Identity.ExecutionID = uuid.NewString()
	invocationID.Identity.ParentExecutionID = parent.Identity.ExecutionID
	invocationID.Scope.RootID = publication.RootID
	branch, err := p.run.tc.SourceBranch(publication.RootID)
	if err != nil {
		return err
	}
	invocationID.Scope.BranchID = branch.String()
	bound, err := toolcontract.BindPublication(definition, invocationID, toolcontract.AcceptedDocumentPublication, "")
	if err != nil {
		return err
	}
	arguments := map[string]any{"path": publication.Path, "content": publication.Document.Text}
	recorded := map[string]any{"path": publication.Path, "content": publication.Document.Text, "preparation_kind": "accepted_document_publication", "document_id": publication.Document.ID, "accepted_revision": publication.Document.Revision}
	child, err := p.children.prepareInvocation(ctx, definition, invocationID, publication.Path, recorded, nil)
	if err != nil {
		return err
	}
	defer child.release()
	var saved tools.EditorDocumentApplied
	effect := toolexecution.NativeEffect{Operation: bound, Arguments: arguments, Inspection: p.run.capture,
		Stage: toolcontract.ExecutionStage{ExecutionID: invocationID.Identity.ExecutionID, OperationID: definition.Facts().Identity, Argv: []string{definition.Facts().Identity, publication.Path}},
		PrepareReviewed: func(_ context.Context, values map[string]any, _ tools.ToolContext) (toolexecution.PreparedNativeEffect, error) {
			if values["path"] != publication.Path || values["content"] != publication.Document.Text {
				return toolexecution.PreparedNativeEffect{}, &toolrejection.ToolReject{Code: policycode.ToolOwnerFailed, FailureClass: "owner_error", OwnerRef: definition.Facts().Contract.Owner, Data: map[string]any{"tool": definition.Facts().Identity, "path": publication.Path, "reviewed_inputs_changed": true}}
			}
			return toolexecution.PreparedNativeEffect{Operation: bound, InvokeOwner: func(ctx context.Context, tc tools.ToolContext, _ commandprogram.Streams) (toolcontract.ProducerResult, error) {
				var err error
				saved, err = p.run.documents.publish(ctx, tc, p.run.memory, publication)
				if err != nil {
					certainty := toolcontract.EffectUnknown
					if errors.Is(err, tools.ErrEditorDocumentMoved) || errors.Is(err, tools.ErrEditorExecutionConflict) {
						certainty = toolcontract.EffectNone
					}
					err = preparationFailure(err, certainty)
					return ownerFailure(err), err
				}
				return toolcontract.ProducerResult{Status: 0, Terminal: toolcontract.ProducerCompleted, Complete: true, PublicationEligible: true, EffectCertainty: toolcontract.EffectCompleted}, nil
			}}, nil
		},
	}
	marker := &invocation.ProgramAdmissionRecorder{Recorder: p.run.recorder, Inputs: p.run.capture}
	result, runErr := p.run.executor.InvokeNative(ctx, p.run.frame, p.run.surface, p.run.memory, p.run.progress, marker, effect, p.run.tc)
	p.noteRefusal(bound, runErr)
	settlement := toolcontract.ProgramChildSettlement{Result: result.Producer, OwnerInvoked: result.OwnerInvoked || marker.OwnerStartRecorded, HostStopCode: result.HostStopCode}
	if saved.Saved {
		settlement.AcceptedRevision = fmt.Sprintf("document:%s@%d", publication.Document.ID, publication.Document.Revision)
		settlement.PublishedRevision = "sha256:" + saved.Document.BaseSHA256
	}
	return errors.Join(runErr, p.children.settleWith(ctx, child, settlement))
}

// A preparation error prevents the reached producer, even when a lower owner
// has no typed refusal. Its own receipt retains any uncertain save effect.
type publicationFailure struct {
	cause     error
	reject    *toolrejection.ToolReject
	certainty toolcontract.EffectCertainty
}

func (e *publicationFailure) Error() string   { return policycode.ToolOwnerFailed.String() }
func (e *publicationFailure) Unwrap() []error { return []error{e.cause, e.reject} }
func (e *publicationFailure) ProducerResult() toolcontract.ProducerResult {
	return toolcontract.ProducerResult{Status: 2, Terminal: toolcontract.ProducerRefused, StopCode: policycode.ToolOwnerFailed, EffectCertainty: e.certainty}
}

func preparationFailure(err error, certainty toolcontract.EffectCertainty) error {
	if err == nil {
		return nil
	}
	var domain toolcontract.ProducerFailure
	if errors.As(err, &domain) || toolrejection.AsToolReject(err) != nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	return &publicationFailure{cause: err, certainty: certainty, reject: &toolrejection.ToolReject{Code: policycode.ToolOwnerFailed, FailureClass: "owner_error", Data: map[string]any{"tool": "write", "preparation_kind": "accepted_document_publication"}}}
}

// commandDocumentBudgetError reports an exhausted program state budget as the command limit it is.
func commandDocumentBudgetError(err error) error {
	var limit *toolcontract.ProgramMemoryLimitError
	if errors.As(err, &limit) {
		return toolrejection.RejectInvalidArguments(policycode.CommandLimitExceeded, map[string]any{"limit_id": "program_state_bytes", "resource_unit": "bytes", "maximum": limit.Maximum, "observed": limit.Observed})
	}
	return err
}
