package toolexecution

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/howl/shell"
	"github.com/lycaon/lycaon/internal/progress"
	"github.com/lycaon/lycaon/internal/recordcommits"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
)

// RecordWrites is what the executor makes record relations writable with.
type RecordWrites struct {
	Store *recordcommits.Store
	// Preparers make the preparer of a tool call, by service.
	Preparers map[string]func(tools.ToolContext) recordcommits.Preparer
	// Minters allocate the IDs of the relations whose service numbers its own
	// rows. The others get a UUID.
	Minters map[recordrelations.Name]func(ctx context.Context, sessionID string) (int64, error)
	// Relations replaces the compiled catalog. Production leaves it nil.
	Relations []recordrelations.Relation
}

// SetRecordWrites makes record relations writable for the calls that run here.
func (e *Executor) SetRecordWrites(writes RecordWrites) { e.recordWrites = writes }

// recordRequests is the host of the record writes that one tool call asks for.
// The entry point that runs the SQL adds what kind of execution it is.
func (e *Executor) recordRequests(tc tools.ToolContext) *shell.RecordRequestHost {
	session := strings.TrimSpace(tc.Identity.SessionID)
	if e.recordWrites.Store == nil || session == "" {
		return nil
	}
	host := &shell.RecordRequestHost{
		Store: e.recordWrites.Store, Relations: e.recordWrites.Relations, SessionID: session, Principal: session, Mode: recordrelations.WriteModeNormal,
		IDMinter: func(ctx context.Context, relation, _ string) (any, error) {
			if mint := e.recordWrites.Minters[recordrelations.Name(relation)]; mint != nil {
				return mint(ctx, session)
			}
			id, err := uuid.NewV7()
			return id.String(), err
		},
		Preparers: make(map[string]recordcommits.Preparer, len(e.recordWrites.Preparers)),
		Approve: func(ctx context.Context, requests []recordrelations.WriteRequest) (string, error) {
			return e.approveRecordRequests(ctx, tc, requests)
		},
		Applied: func(record recordcommits.Record) { notePlanProgress(tc.Effects.Out, record) },
	}
	// A read scope is about files. A worker that has one still writes its records.
	if tc.Source.AskMode {
		host.Mode = recordrelations.WriteModeAsk
	}
	for service, preparer := range e.recordWrites.Preparers {
		host.Preparers[service] = preparer(tc)
	}
	return host
}

// notePlanProgress states what a commit did for the plan, as update_progress
// states it for its own call.
func notePlanProgress(out *tools.ToolInvocationOut, record recordcommits.Record) {
	if out == nil || record.CommitOutcome == nil {
		return
	}
	for _, row := range record.CommitOutcome.Rows {
		switch row.Relation {
		case recordrelations.Plan, recordrelations.ResultAcknowledgements:
		default:
			continue
		}
		switch row.Outcome {
		case string(progress.WriteCompleted):
			out.MarkPlanItemCompleted()
		case string(progress.WriteStateChanged), string(progress.WriteAccounted):
		default:
			continue
		}
		advanced := true
		out.Facts.WorkflowAdvanced = &advanced
	}
}

// approveRecordRequests applies the person's approval rules to each request as
// the tool call it stands for. The requests of one commit that need a person are
// one card, which accepts or declines all of them. It returns the resolved card.
func (e *Executor) approveRecordRequests(ctx context.Context, tc tools.ToolContext, requests []recordrelations.WriteRequest) (string, error) {
	if e.Approvals.approvalGate == nil {
		return "", nil
	}
	reviews := make([]*hitl.PreparedApproval, 0, len(requests))
	for _, r := range requests {
		tool, args, err := e.recordWrites.Store.Act(r)
		if err != nil {
			return "", err
		}
		if tool == "" {
			continue
		}
		review, err := e.reviewRecordRequest(hitl.WithApprovalPreparation(ctx), requestContext(tc, tool), tool, args)
		if err != nil {
			return "", refusedRequest(r, err)
		}
		if review != nil {
			reviews = append(reviews, review)
		}
	}
	if len(reviews) == 0 {
		return "", nil
	}
	approval, err := e.reviewRecordCommit(ctx, tc, reviews)
	if err != nil {
		return "", refusedRequest(requests[0], err)
	}
	return approval, nil
}

// requestContext is the tool call's context without what belongs to the command
// that ran the SQL.
func requestContext(tc tools.ToolContext, tool string) tools.ToolContext {
	entry := tc.Invocation.EntryTool
	tc.Invocation = tools.Invocation{EntryTool: entry}
	if contract, ok := toolcontract.Lookup(tool); ok {
		tc.Invocation.Contract = contract
	}
	return tc
}

// reviewRecordRequest returns the review that one request needs, or nil.
func (e *Executor) reviewRecordRequest(ctx context.Context, tc tools.ToolContext, tool string, args map[string]any) (*hitl.PreparedApproval, error) {
	eval := e.Boundary.preInvokePolicyContext(tool, tc.ProfileID(), args, tc, confine.Request{})
	action := proposedActionFromPolicy(eval)
	approval, err := e.Approvals.approvalGate.Evaluate(ctx, action)
	if err != nil {
		return nil, err
	}
	if approval.Denied {
		decision, err := ruleDenyDecision(eval, approval)
		if err != nil {
			return nil, err
		}
		return nil, e.Approvals.rejectBlockedDecision(ctx, eval, decision, approval)
	}
	if !approval.Required() {
		return nil, nil
	}
	_, err = e.Approvals.awaitApproval(ctx, tool, args, &tc, approval, confine.Request{})
	var review *hitl.PreparedApproval
	if errors.As(err, &review) {
		return review, nil
	}
	return nil, err
}

func (e *Executor) reviewRecordCommit(ctx context.Context, tc tools.ToolContext, reviews []*hitl.PreparedApproval) (string, error) {
	first := reviews[0].Request.ProposedAction
	action := hitl.ProposedAction{
		Invocation: hitl.ActionInvocation{Tool: first.Invocation.Tool, ToolCallID: tc.Identity.ToolCallID, ActionID: first.Invocation.ActionID},
		Scope:      first.Scope, Resources: first.Resources,
	}
	acts := make([]any, len(reviews))
	for i, review := range reviews {
		acts[i] = review.Request.ProposedAction.Invocation.Args
	}
	action.Invocation.Args = map[string]any{"requests": acts}
	plan, decision, err := hitl.ComposeActionApprovals(action, reviews)
	if err != nil {
		return "", fmt.Errorf("compose the approval of a record commit: %w", err)
	}
	final, err := e.Approvals.raiseAndWaitToolApproval(ctx, buildComposedApprovalRaise(action, plan, decision, preparedPreInvokeCollection{reviews: reviews}, tc))
	if err != nil {
		return "", err
	}
	if !hitl.CheckpointAuthorizes(final) {
		return "", toolPolicyDeclineErr(e, final)
	}
	for _, review := range reviews {
		recordAuthorizedCheckpoint(ctx, *review.Request.ProposedAction, final)
	}
	return final.CheckpointID, nil
}

// refusedRequest makes a decision of the approval one about the request. An
// error that decides nothing stays as it is.
func refusedRequest(r recordrelations.WriteRequest, err error) error {
	reject := toolrejection.AsToolReject(err)
	if reject == nil {
		return err
	}
	return &recordrelations.RequestRefusedError{Relation: r.Relation, Position: r.Position, Code: reject.Code, Data: reject.Data}
}
