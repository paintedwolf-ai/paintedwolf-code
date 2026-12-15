package turnsettlement

import (
	"context"
	"sync/atomic"
	"testing"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/coordinator"
	"github.com/lycaon/lycaon/internal/coordinator/loopwake"
	"github.com/lycaon/lycaon/internal/events"
	"github.com/lycaon/lycaon/internal/progress"
	"github.com/lycaon/lycaon/internal/promptresult"
	"github.com/lycaon/lycaon/internal/session/batchcontrol"
	"github.com/lycaon/lycaon/internal/session/execution"
	"github.com/lycaon/lycaon/internal/session/promptstate"
	"github.com/lycaon/lycaon/internal/session/store/storetest"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestContinuationSettlement_PersistedBusyToIdleLifecycle(t *testing.T) {
	openSnap := progress.Snapshot{
		Rows: []progress.Row{{ID: "p1", State: progress.ProgressStatePending, Label: "Open step"}},
	}.WithDocumentVersion(1)

	t.Run("non-coordinator session settles persisted status to idle", func(t *testing.T) {
		ctx := t.Context()
		projectID := uuid.NewString()
		st := storetest.New(t, projectID)
		sess, err := st.Sessions.Create(ctx, api.CreateSessionRequest{AgentType: "implementer"}, projectID)
		testutil.FailErr(t, "create implementer session", err)
		testutil.FailErr(t, "mark session busy", st.Sessions.SetSessionStatus(ctx, sess.ID, api.SessionStatusBusy))

		status := execution.NewStatus(st.Sessions, st.Transcript)
		status.SetPublisher(&events.Publisher{Hub: events.NewMemoryHub()})
		rt := coordinator.NewRuntime(coordinator.RuntimeDeps{})
		svc := New(st.Sessions, stubGate{}, &promptstate.MutexRegistry{}, status, nil, &batchcontrol.Service{})
		svc.SetRuntime(rt)
		svc.SetProgress(stubProgressReader{snap: openSnap})

		wf := stubQuiescenceWorkflow{}
		rt.CoordinatorLoop().SetDeps(loopwake.LoopDeps{
			GetSession: func(c context.Context, id string) (*api.Session, error) {
				return st.Sessions.Get(c, id)
			},
			IsCoordinatorSession: func(_ context.Context, s *api.Session) bool {
				return s != nil && s.AgentType == "coordinator"
			},
			Limits: func(context.Context, *api.Session) settings.SessionLimits {
				limits := settings.DefaultSessionLimits()
				enabled := true
				limits.CoordinatorLoop = &enabled
				return limits
			},
			WorkflowSource: &loopwake.WorkflowDomains{Runs: wf, Approvals: wf, Obligations: wf},
			RunPrompt: func(context.Context, loopwake.HostWakeActionableInput) (*promptresult.Result, error) {
				t.Error("RunPrompt must not run for implementer session")
				return &promptresult.Result{}, nil
			},
			LoopProcessDeps: loopwake.LoopProcessDeps{
				OnLoopQuiescent: func(c context.Context, id string) {
					_ = svc.SettlePending(c, id)
				},
			},
		})

		svc.Begin(sess.ID)
		testutil.FailErr(t, "finish user turn", svc.Finish(ctx, sess.ID, false, false, ""))
		testutil.FailErr(t, "drain user turn", svc.Drain(ctx, sess.ID))
		rt.CoordinatorLoop().Turns.WaitForAsyncTurns(ctx)

		updated, err := st.Sessions.Get(ctx, sess.ID)
		testutil.FailErr(t, "read settled session", err)
		if updated.Status != api.SessionStatusIdle {
			t.Fatalf("persisted status = %q, want %q", updated.Status, api.SessionStatusIdle)
		}
	})

	t.Run("eligibility flip between scheduling and dispatch settles persisted status via SettleBlocked", func(t *testing.T) {
		ctx := t.Context()
		projectID := uuid.NewString()
		st := storetest.New(t, projectID)
		sess, err := st.Sessions.Create(ctx, api.CreateSessionRequest{AgentType: "coordinator"}, projectID)
		testutil.FailErr(t, "create coordinator session", err)
		testutil.FailErr(t, "mark session busy", st.Sessions.SetSessionStatus(ctx, sess.ID, api.SessionStatusBusy))

		status := execution.NewStatus(st.Sessions, st.Transcript)
		status.SetPublisher(&events.Publisher{Hub: events.NewMemoryHub()})
		rt := coordinator.NewRuntime(coordinator.RuntimeDeps{})
		svc := New(st.Sessions, stubGate{}, &promptstate.MutexRegistry{}, status, nil, &batchcontrol.Service{})
		svc.SetRuntime(rt)
		svc.SetProgress(stubProgressReader{snap: openSnap})

		var escalated atomic.Bool
		wf := stubQuiescenceWorkflow{}
		rt.CoordinatorLoop().SetDeps(loopwake.LoopDeps{
			GetSession: func(c context.Context, id string) (*api.Session, error) {
				return st.Sessions.Get(c, id)
			},
			IsCoordinatorSession: func(_ context.Context, s *api.Session) bool {
				return s != nil && s.AgentType == "coordinator"
			},
			IsEscalated: func(string) bool { return escalated.Load() },
			Limits: func(context.Context, *api.Session) settings.SessionLimits {
				limits := settings.DefaultSessionLimits()
				enabled := true
				limits.CoordinatorLoop = &enabled
				return limits
			},
			WorkflowSource: &loopwake.WorkflowDomains{Runs: wf, Approvals: wf, Obligations: wf},
			RunPrompt: func(context.Context, loopwake.HostWakeActionableInput) (*promptresult.Result, error) {
				t.Error("RunPrompt must not run after escalation")
				return &promptresult.Result{}, nil
			},
			LoopWakeSignalDeps: loopwake.LoopWakeSignalDeps{
				OnSettlementBlocked: func(c context.Context, id, reason string) {
					_ = svc.SettleBlocked(c, id, api.SessionIdleDispositionCompleted, "COORDINATOR_CONTINUATION_EXHAUSTED", reason)
				},
			},
			LoopProcessDeps: loopwake.LoopProcessDeps{
				OnLoopQuiescent: func(c context.Context, id string) {
					_ = svc.SettlePending(c, id)
				},
			},
		})

		endPrompt := rt.CoordinatorLoop().Admission.BeginPromptExecution(ctx, sess.ID)
		svc.Begin(sess.ID)
		testutil.FailErr(t, "finish user turn", svc.Finish(ctx, sess.ID, false, false, ""))
		// Flip eligibility while prompt execution holds the scheduled continuation wake.
		escalated.Store(true)
		endPrompt()
		testutil.FailErr(t, "drain user turn", svc.Drain(ctx, sess.ID))

		testutil.WaitFor(t, "persisted status transitions busy to idle after eligibility flip", func() bool {
			updated, getErr := st.Sessions.Get(ctx, sess.ID)
			return getErr == nil && updated != nil && updated.Status == api.SessionStatusIdle
		})
		rt.CoordinatorLoop().Turns.WaitForAsyncTurns(ctx)
	})
}
