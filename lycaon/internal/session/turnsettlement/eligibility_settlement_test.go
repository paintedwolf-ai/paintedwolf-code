package turnsettlement

import (
	"context"
	"testing"

	"github.com/lycaon/lycaon/internal/coordinator"
	"github.com/lycaon/lycaon/internal/events"
	"github.com/lycaon/lycaon/internal/promptresult"
	"github.com/lycaon/lycaon/internal/session/batchcontrol"
	"github.com/lycaon/lycaon/internal/session/execution"
	"github.com/lycaon/lycaon/internal/session/promptstate"
	"github.com/lycaon/lycaon/internal/session/store/storetest"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

type spyWorkflowPhases struct{ called int }

func (s *spyWorkflowPhases) ReconcileTurnCompletion(context.Context, string) error {
	s.called++
	return nil
}

type spyWorkflowReports struct{ called int }

func (s *spyWorkflowReports) MaybeDeliverTopologyReport(context.Context, string, string) error {
	s.called++
	return nil
}

type spyWorkflowPolicy struct{ assertCalled int }

func (s *spyWorkflowPolicy) AssertSessionCompletion(context.Context, string) error {
	s.assertCalled++
	return nil
}
func (*spyWorkflowPolicy) CurrentPhase(context.Context, string) string { return "execute" }

func TestFinishAndSettlePending_SideReplyPreservesAssignmentAndDeferredEligibility(t *testing.T) {
	sessionStore := storetest.New(t, "proj-1")
	sess, err := sessionStore.Sessions.Create(t.Context(), api.CreateSessionRequest{}, "proj-1")
	testutil.FailErr(t, "create session", err)
	testutil.FailErr(t, "mark session busy", sessionStore.Sessions.SetSessionStatus(t.Context(), sess.ID, api.SessionStatusBusy))

	status := execution.NewStatus(sessionStore.Sessions, sessionStore.Transcript)
	status.SetPublisher(&events.Publisher{Hub: events.NewMemoryHub()})
	rt := coordinator.NewRuntime(coordinator.RuntimeDeps{})
	phases := &spyWorkflowPhases{}
	reports := &spyWorkflowReports{}
	policy := &spyWorkflowPolicy{}

	svc := New(sessionStore.Sessions, stubGate{}, &promptstate.MutexRegistry{}, status, nil, &batchcontrol.Service{})
	svc.SetRuntime(rt)
	svc.SetWorkflow(&WorkflowDomains{
		Phases:  phases,
		Policy:  policy,
		Reports: reports,
	})

	svc.Begin(sess.ID)
	sideReply := &promptresult.EligibilityDisposition{
		Status:               promptresult.EligibilityStatusSideReply,
		WorkerGeneration:     10,
		ProgressVersion:      3,
		RunID:                "run-1",
		IntentID:             "u2",
		PendingProgressCount: 2,
		HasActiveWorkers:     true,
	}
	svc.NoteEligibility(sess.ID, sideReply)
	if got := svc.Eligibility(sess.ID); !got.IsSideReply() {
		t.Fatalf("Eligibility before Finish = %+v, want side_reply", got)
	}

	testutil.FailErr(t, "finish side reply turn", svc.Finish(t.Context(), sess.ID, false, false, ""))
	if phases.called != 0 || reports.called != 0 || policy.assertCalled != 0 {
		t.Fatalf("side reply must not reconcile/deliver/assert workflow completion: phases=%d reports=%d assert=%d",
			phases.called, reports.called, policy.assertCalled)
	}
	// Deferred eligibility remains readable until SettlePending consumes it.
	if got := svc.Eligibility(sess.ID); !got.IsSideReply() {
		t.Fatalf("deferred Eligibility after Finish = %+v, want side_reply", got)
	}

	testutil.FailErr(t, "settle pending side reply turn", svc.SettlePending(t.Context(), sess.ID))
	if policy.assertCalled != 0 {
		t.Fatalf("SettlePending for side reply must not call AssertSessionCompletion, got %d", policy.assertCalled)
	}
	if got := svc.Eligibility(sess.ID); got != nil {
		t.Fatalf("Eligibility after SettlePending must be cleared, got %+v", got)
	}
}
