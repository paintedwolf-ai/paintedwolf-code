package turnsettlement

import (
	"context"
	"errors"
	"testing"

	"github.com/lycaon/lycaon/internal/actionoutcome"
	"github.com/lycaon/lycaon/internal/coordinator"
	"github.com/lycaon/lycaon/internal/coordinator/loopwake"
	"github.com/lycaon/lycaon/internal/events"
	"github.com/lycaon/lycaon/internal/progress"
	"github.com/lycaon/lycaon/internal/promptresult"
	"github.com/lycaon/lycaon/internal/session/batchcontrol"
	"github.com/lycaon/lycaon/internal/session/execution"
	"github.com/lycaon/lycaon/internal/session/promptstate"
	"github.com/lycaon/lycaon/internal/session/store/storetest"
	"github.com/lycaon/lycaon/internal/session/turnclock"
	"github.com/lycaon/lycaon/internal/session/workeroutcomes"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

type stubGate struct{ inProgress bool }

func (g stubGate) InProgress(context.Context, string) (bool, error) { return g.inProgress, nil }

type stubWorkflowPhases struct{}

func (stubWorkflowPhases) ReconcileTurnCompletion(context.Context, string) error { return nil }

type stubWorkflowReports struct{}

func (stubWorkflowReports) MaybeDeliverTopologyReport(context.Context, string, string) error {
	return nil
}

type stubWorkflowPolicy struct{}

func (stubWorkflowPolicy) AssertSessionCompletion(context.Context, string) error {
	return errors.New("workflow incomplete")
}
func (stubWorkflowPolicy) CurrentPhase(context.Context, string) string { return "plan" }

// idleWorkersRuntime builds a coordinator runtime whose parent reading reports
// no outstanding workers.
func idleWorkersRuntime(sessions loopwakeSessions) *coordinator.Runtime {
	return coordinator.NewRuntime(coordinator.RuntimeDeps{
		LoopWakeDeps: func() loopwake.LoopDeps {
			return loopwake.LoopDeps{
				GetSession: sessions.Get,
				ParentWorkerReading: func(context.Context, *api.Session) (workeroutcomes.ParentReading, error) {
					return workeroutcomes.ParentReading{Known: true}, nil
				},
			}
		},
	})
}

type loopwakeSessions interface {
	Get(context.Context, string) (*api.Session, error)
}

func TestFinishAndSettlePendingPreservesCloseoutBlockedWithoutFailingTurn(t *testing.T) {
	sessionStore := storetest.New(t, "proj-1")
	sess, err := sessionStore.Sessions.Create(t.Context(), api.CreateSessionRequest{}, "proj-1")
	testutil.FailErr(t, "create session", err)
	testutil.FailErr(t, "mark session busy", sessionStore.Sessions.SetSessionStatus(t.Context(), sess.ID, api.SessionStatusBusy))

	status := execution.NewStatus(sessionStore.Sessions, sessionStore.Transcript)
	status.SetPublisher(&events.Publisher{Hub: events.NewMemoryHub()})
	rt := coordinator.NewRuntime(coordinator.RuntimeDeps{})
	svc := New(sessionStore.Sessions, stubGate{}, &promptstate.MutexRegistry{}, status, nil, &batchcontrol.Service{})
	svc.SetRuntime(rt)
	svc.SetWorkflow(&WorkflowDomains{
		Phases:  stubWorkflowPhases{},
		Policy:  stubWorkflowPolicy{},
		Reports: stubWorkflowReports{},
	})

	svc.Begin(sess.ID)
	blocked := &promptresult.CloseoutBlocked{
		Code:           "WORKFLOW_GATES_OPEN_BEFORE_CLOSEOUT",
		Phase:          "plan",
		OpenGateLeaves: []string{"plan_approved"},
		Notice:         "Workflow phase plan is waiting on open gate(s): plan_approved (WORKFLOW_GATES_OPEN_BEFORE_CLOSEOUT).",
	}
	svc.NoteCloseoutBlocked(sess.ID, blocked)
	testutil.FailErr(t, "finish closeout_blocked turn", svc.Finish(t.Context(), sess.ID, false, false, ""))
	if !svc.Pending(sess.ID) {
		t.Fatal("expected deferred closeout_blocked settlement")
	}
	testutil.FailErr(t, "settle pending closeout_blocked turn", svc.SettlePending(t.Context(), sess.ID))
	updated, err := sessionStore.Sessions.Get(t.Context(), sess.ID)
	testutil.FailErr(t, "read settled session", err)
	if updated.Status != api.SessionStatusIdle {
		t.Fatalf("session status = %s, want idle", updated.Status)
	}
}

type unreadGate struct{ err error }

func (g *unreadGate) InProgress(context.Context, string) (bool, error) { return false, g.err }

// A finished turn whose chat may be stopping is neither dropped as stopped nor
// settled: it stays pending until the store can say.
func TestAFinishedTurnWaitsWhileItsStopIsNotKnown(t *testing.T) {
	ctx := t.Context()
	sessionStore := storetest.New(t, "proj-1")
	sess, err := sessionStore.Sessions.Create(ctx, api.CreateSessionRequest{}, "proj-1")
	testutil.FailErr(t, "create session", err)
	testutil.FailErr(t, "mark session busy", sessionStore.Sessions.SetSessionStatus(ctx, sess.ID, api.SessionStatusBusy))
	gate := &unreadGate{err: errors.New("store cannot be read")}
	status := execution.NewStatus(sessionStore.Sessions, sessionStore.Transcript)
	status.SetPublisher(&events.Publisher{Hub: events.NewMemoryHub()})
	svc := New(sessionStore.Sessions, gate, &promptstate.MutexRegistry{}, status, nil, &batchcontrol.Service{})
	svc.SetRuntime(coordinator.NewRuntime(coordinator.RuntimeDeps{}))

	svc.Begin(sess.ID)
	testutil.FailErr(t, "finish turn", svc.Finish(ctx, sess.ID, false, false, ""))
	if err := svc.SettlePending(ctx, sess.ID); !errors.Is(err, gate.err) || !svc.Pending(sess.ID) {
		t.Fatalf("settle while the stop is not known: %v, pending %v", err, svc.Pending(sess.ID))
	}
	held, err := sessionStore.Sessions.Get(ctx, sess.ID)
	testutil.FailErr(t, "read held session", err)
	if held.Status != api.SessionStatusBusy {
		t.Fatalf("session is %s before the store could be read", held.Status)
	}

	gate.err = nil
	testutil.FailErr(t, "settle once the store works", svc.SettlePending(ctx, sess.ID))
	settled, err := sessionStore.Sessions.Get(ctx, sess.ID)
	testutil.FailErr(t, "read settled session", err)
	if settled.Status == api.SessionStatusBusy || svc.Pending(sess.ID) {
		t.Fatalf("session is %s, pending %v", settled.Status, svc.Pending(sess.ID))
	}
}

// Settling a session idle ends every wait it held on the turn clock, whether or
// not the wait published its done edge.
func TestSettlingIdleReleasesTheSessionsWaitsFromTheTurnClock(t *testing.T) {
	for _, doneEdge := range []bool{true, false} {
		sessionStore := storetest.New(t, "proj-1")
		sess, err := sessionStore.Sessions.Create(t.Context(), api.CreateSessionRequest{}, "proj-1")
		testutil.FailErr(t, "create session", err)
		t.Cleanup(func() { progress.ForgetClock(sess.ID) })
		status := execution.NewStatus(sessionStore.Sessions, sessionStore.Transcript)
		svc := New(sessionStore.Sessions, stubGate{}, &promptstate.MutexRegistry{}, status, nil, &batchcontrol.Service{})
		svc.Clocks = turnclock.New(sessionStore.Sessions, sessionStore.Turns)

		svc.Clocks.Lease(t.Context(), sess.ID, "parked", true)
		if doneEdge {
			svc.Clocks.Lease(t.Context(), sess.ID, "parked", false)
		}
		testutil.FailErr(t, "settle", svc.Settle(t.Context(), sess.ID, api.SessionIdleDispositionCompleted))
		if progress.Clock(sess.ID).Running() {
			t.Fatalf("done edge %v: the clock outlived the settled turn", doneEdge)
		}
	}
}

type stubProgressReader struct {
	snap progress.Snapshot
	err  error
}

func (s stubProgressReader) Snapshot(context.Context, string) (progress.Snapshot, error) {
	return s.snap, s.err
}

func TestFinishHostTurnWithOpenOrUnknownProgressDoesNotArmUserSleep(t *testing.T) {
	cases := []struct {
		name string
		prog stubProgressReader
	}{
		{
			name: "open required progress row",
			prog: stubProgressReader{snap: progress.NewSnapshot("run-1",
				progress.Row{ID: "p1", Label: "done work", State: progress.ProgressStateDone},
				progress.Row{ID: "p2", Label: "pending work", State: progress.ProgressStatePending},
			)},
		},
		{
			name: "progress read failure",
			prog: stubProgressReader{err: errors.New("progress db unavailable")},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sessionStore := storetest.New(t, "proj-1")
			sess, err := sessionStore.Sessions.Create(t.Context(), api.CreateSessionRequest{}, "proj-1")
			testutil.FailErr(t, "create session", err)

			status := execution.NewStatus(sessionStore.Sessions, sessionStore.Transcript)
			status.SetPublisher(&events.Publisher{Hub: events.NewMemoryHub()})
			rt := idleWorkersRuntime(sessionStore.Sessions)
			svc := New(sessionStore.Sessions, stubGate{}, &promptstate.MutexRegistry{}, status, nil, &batchcontrol.Service{})
			svc.SetRuntime(rt)
			svc.SetProgress(tc.prog)

			svc.Begin(sess.ID)
			testutil.FailErr(t, "finish host turn", svc.Finish(t.Context(), sess.ID, false, true, ""))
			if rt.CoordinatorLoop().Waits.IsSleeping(sess.ID) {
				t.Fatal("ineligible host turn armed awaiting-user sleep")
			}
			if svc.Pending(sess.ID) {
				t.Fatal("ineligible host turn should keep visible turn open, not queue idle settlement")
			}
		})
	}
}

func TestFinishSettledHostTurnRecordsHostDerivedReasonAndNoFabricatedToolID(t *testing.T) {
	sessionStore := storetest.New(t, "proj-1")
	sess, err := sessionStore.Sessions.Create(t.Context(), api.CreateSessionRequest{}, "proj-1")
	testutil.FailErr(t, "create session", err)

	status := execution.NewStatus(sessionStore.Sessions, sessionStore.Transcript)
	status.SetPublisher(&events.Publisher{Hub: events.NewMemoryHub()})
	rt := idleWorkersRuntime(sessionStore.Sessions)
	svc := New(sessionStore.Sessions, stubGate{}, &promptstate.MutexRegistry{}, status, nil, &batchcontrol.Service{})
	svc.SetRuntime(rt)
	svc.SetProgress(stubProgressReader{snap: progress.NewSnapshot("run-1",
		progress.Row{ID: "p1", Label: "all done", State: progress.ProgressStateDone},
	)})

	records := rt.CoordinatorLoop().Outcomes.For(sess.ID)
	turnCtx, _ := actionoutcome.BeginTurn(t.Context(), records.Turns, sess.ID, "turn-real-42")
	svc.Begin(sess.ID)
	testutil.FailErr(t, "finish settled host turn", svc.Finish(turnCtx, sess.ID, false, true, "closeout-1"))

	rec, ok := rt.CoordinatorLoop().Waits.ActiveSleepRecord(sess.ID)
	if !ok {
		t.Fatal("expected idle-after-host sleep record")
	}
	if rec.Kind != loopwake.SleepHoldIdleAfterHost || rec.Origin != loopwake.TurnOriginHost ||
		rec.HoldOwner != loopwake.SleepMoverUser || rec.Trigger != "turn_settlement" {
		t.Fatalf("unexpected sleep record metadata: %+v", rec)
	}
	if rec.TurnID != "turn-real-42" {
		t.Fatalf("TurnID = %q, want turn-real-42", rec.TurnID)
	}
	if rec.Tool != "" || rec.ToolCallID != "" || rec.LeaseID != "" {
		t.Fatalf("host turn settlement must not fabricate tool/lease IDs: %+v", rec)
	}
	if rec.DecisionReason != "awaiting user after idle host turn" {
		t.Fatalf("DecisionReason = %q", rec.DecisionReason)
	}
}
