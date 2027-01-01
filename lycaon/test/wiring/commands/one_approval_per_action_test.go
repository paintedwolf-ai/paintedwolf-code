package commands

import (
	"testing"

	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/testutil"
	wire "github.com/lycaon/lycaon/pkg/api"
)

// answerCards gives the approval of each tool call the option that choose names;
// none declines.
func answerCards(t *testing.T, s *commandProgramSession, choose func(call string, plan wire.ApprovalPlan) string, whileOpen func()) []wire.ApprovalPlan {
	t.Helper()
	done := make(chan error, 1)
	go func() { done <- s.prompt(t.Context()) }()
	kind := wire.CheckpointKindToolApproval
	var plans []wire.ApprovalPlan
	testutil.WaitFor(t, "the action ends, allowing its approvals", func() bool {
		select {
		case err := <-done:
			testutil.FailErr(t, "run the action", err)
			return true
		default:
		}
		pending, err := s.h.Sessions.Checkpoints.ListPending(t.Context(), s.session, &kind)
		if err != nil {
			return false
		}
		for _, checkpoint := range pending {
			plan := checkpoint.ToolApproval.Plan
			if plans = append(plans, plan); len(plans) == 1 {
				whileOpen()
			}
			option := choose(checkpoint.ToolApproval.ToolCallID, plan)
			if option == "" {
				_, err := s.h.Sessions.Checkpoints.ResolveCheckpoint(s.h.OwnerCtx(t, t.Context()), s.session, checkpoint.ID, kind, &hitl.DecisionResult{Approved: false}, nil)
				testutil.FailErr(t, "decline approval", err)
				continue
			}
			_, err := s.h.Sessions.Checkpoints.(*hitl.Checkpoints).Authority.ResolveApprovalOptionBy(s.h.OwnerCtx(t, t.Context()), s.session, checkpoint.ID,
				option, hitl.HumanApproval().WithPathRungs(chosenPathRungs(plan, false)))
			testutil.FailErr(t, "answer approval", err)
		}
		return false
	})
	return plans
}
