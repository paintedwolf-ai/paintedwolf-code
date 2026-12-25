package toolexecution

import (
	"context"

	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
)

// coordinationAsk returns the ask of a rule on coordination records, or nil when
// no rule asks.
func (e *Approvals) coordinationAsk(ctx context.Context, tc tools.ToolContext) (*hitl.ApprovalResult, error) {
	if e.approvalGate == nil {
		return nil, nil
	}
	// The action names no tool: a rule on the tool is no rule on the records.
	result, err := e.approvalGate.Evaluate(ctx, hitl.ProposedAction{
		Scope: coordinationScope(tc),
		Resources: hitl.ActionResources{
			ApprovalCategory: recordrelations.ApprovalCategory,
			ApprovalSubject:  string(recordrelations.CoordinationKind),
		},
	})
	if err != nil || !result.Required() {
		return nil, err
	}
	return result, nil
}

// approveCoordination raises one card for a call that starts or instructs a
// worker. The answer holds for this call alone; no grant is offered.
func (e *Approvals) approveCoordination(ctx context.Context, tc tools.ToolContext, tool string, args map[string]any) error {
	result, err := e.coordinationAsk(ctx, tc)
	if err != nil {
		return err
	}
	if result == nil || e.checkpointMgr == nil {
		return &toolrejection.ToolReject{Code: policycode.SandboxApprovalUnavailable, BeforeEffect: true}
	}
	action := hitl.ProposedAction{
		Invocation: hitl.ActionInvocation{Tool: tool, EntryTool: tc.Invocation.EntryTool, Args: args, ActionID: tc.EffectActionID()},
		Scope:      coordinationScope(tc),
		Resources: hitl.ActionResources{
			ApprovalCategory:   recordrelations.ApprovalCategory,
			ApprovalSubject:    string(recordrelations.CoordinationKind),
			ReadsWorkerRecords: true,
		},
	}
	final, err := e.raiseAndWaitToolApproval(ctx, toolApprovalRaise{
		Action:                 action,
		Title:                  approvalTitle(tool, result.MatchedRules),
		ToolCallID:             tc.Identity.ToolCallID,
		ProjectID:              tc.Identity.ProjectID,
		ApprovalMatches:        result.MatchedRules,
		Explanation:            e.explain(action, result.Decision),
		Decision:               result.Decision,
		SkipGrantOfferAutofill: true,
		Presence:               tc.Effects.Presence,
	})
	if err != nil {
		return err
	}
	return e.settleApproval(ctx, action, final)
}

func coordinationScope(tc tools.ToolContext) hitl.ActionScope {
	return hitl.ActionScope{
		ProjectID:     tc.Identity.ProjectID,
		ProjectDir:    tc.ActiveRootPath(),
		SessionID:     tc.Identity.SessionID,
		RootSessionID: tc.ChatSessionID(),
	}
}
