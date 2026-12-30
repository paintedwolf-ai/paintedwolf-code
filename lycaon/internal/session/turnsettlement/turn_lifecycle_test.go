package turnsettlement

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/actionoutcome"
	"github.com/lycaon/lycaon/internal/coordinator"
	"github.com/lycaon/lycaon/internal/coordinator/loopwake"
	"github.com/lycaon/lycaon/internal/events"
	"github.com/lycaon/lycaon/internal/progress"
	"github.com/lycaon/lycaon/internal/promptresult"
	"github.com/lycaon/lycaon/internal/session/batchcontrol"
	"github.com/lycaon/lycaon/internal/session/execution"
	"github.com/lycaon/lycaon/internal/session/lifecycle"
	"github.com/lycaon/lycaon/internal/session/promptstate"
	"github.com/lycaon/lycaon/internal/session/store"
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
func (stubWorkflowPolicy) CurrentPhase(context.Context, string) (string, error) { return "plan", nil }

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

type unreadableChats struct {
	loopwakeSessions
	err error
}

func (c *unreadableChats) Get(ctx context.Context, id string) (*api.Session, error) {
	if c.err != nil {
		return nil, c.err
	}
	return c.loopwakeSessions.Get(ctx, id)
}

func busySettlement(t *testing.T, gate func(*store.Repositories) Gate) (*Service, *store.Repositories, string) {
	t.Helper()
	sessionStore := storetest.New(t, "proj-1")
	sess, err := sessionStore.Sessions.Create(t.Context(), api.CreateSessionRequest{}, "proj-1")
	testutil.FailErr(t, "create session", err)
	testutil.FailErr(t, "mark session busy", sessionStore.Sessions.SetSessionStatus(t.Context(), sess.ID, api.SessionStatusBusy))
	status := execution.NewStatus(sessionStore.Sessions, sessionStore.Transcript)
	status.SetPublisher(&events.Publisher{Hub: events.NewMemoryHub()})
	svc := New(sessionStore.Sessions, gate(sessionStore), &promptstate.MutexRegistry{}, status, nil, &batchcontrol.Service{})
	svc.SetRuntime(coordinator.NewRuntime(coordinator.RuntimeDeps{}))
	return svc, sessionStore, sess.ID
}

// A running turn knows its chat, so its own end settles it: whether it is
// stopping needs no read, also while another chat stops.
func TestARunningTurnSettlesWithoutReadingItsChat(t *testing.T) {
	ctx := t.Context()
	chats := &unreadableChats{}
	var gate *lifecycle.State
	svc, sessionStore, id := busySettlement(t, func(st *store.Repositories) Gate {
		chats.loopwakeSessions = st.Sessions
		gate = lifecycle.New(chats)
		return gate
	})
	sess, err := sessionStore.Sessions.Get(ctx, id)
	testutil.FailErr(t, "read session", err)
	(&execution.Lifetime{Gate: gate}).Know(sess)
	chats.err = errors.New("store cannot be read")
	gate.Begin("another chat")

	svc.Begin(id)
	testutil.FailErr(t, "finish turn", svc.Finish(ctx, id, false, false, ""))
	testutil.FailErr(t, "settle turn", svc.SettlePending(ctx, id))
	settled, err := sessionStore.Sessions.Get(ctx, id)
	testutil.FailErr(t, "read settled session", err)
	if settled.Status != api.SessionStatusIdle || svc.Pending(id) {
		t.Fatalf("session is %s, pending %v", settled.Status, svc.Pending(id))
	}
}

// A settlement that cannot learn whether its chat is stopping keeps its place
// through every stop that ends before the store works again. The blocked
// settlement of an exhausted read recovery waits the same way.
func TestTheEndOfAStopSettlesWhatWaitedForIt(t *testing.T) {
	ctx := t.Context()
	for name, settle := range map[string]func(*Service, string) error{
		"finished turn": func(svc *Service, id string) error {
			svc.Begin(id)
			return errors.Join(svc.Finish(ctx, id, false, false, ""), svc.SettlePending(ctx, id))
		},
		"exhausted recovery": func(svc *Service, id string) error {
			return svc.SettleBlocked(ctx, id, api.SessionIdleDispositionTurnError, ReadFailureCode)
		},
	} {
		t.Run(name, func(t *testing.T) {
			gate := &unreadGate{err: errors.New("store cannot be read")}
			svc, sessionStore, id := busySettlement(t, func(*store.Repositories) Gate { return gate })
			if err := settle(svc, id); !errors.Is(err, gate.err) {
				t.Fatalf("settle while the stop is not known: %v", err)
			}
			svc.SettleAfterStop(ctx)
			held, err := sessionStore.Sessions.Get(ctx, id)
			testutil.FailErr(t, "read held session", err)
			if held.Status != api.SessionStatusBusy || !svc.Pending(id) {
				t.Fatalf("session is %s, pending %v, before the store could be read", held.Status, svc.Pending(id))
			}
			gate.err = nil
			svc.SettleAfterStop(ctx)
			settled, err := sessionStore.Sessions.Get(ctx, id)
			testutil.FailErr(t, "read settled session", err)
			if settled.Status != api.SessionStatusIdle || svc.Pending(id) {
				t.Fatalf("session is %s, pending %v", settled.Status, svc.Pending(id))
			}
		})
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

type phaseReading struct {
	stubWorkflowPolicy
	phase string
	err   error
}

func (p phaseReading) CurrentPhase(context.Context, string) (string, error) { return p.phase, p.err }

// Only a session known to have no active workflow phase loses its timer.
func TestTimerBackstopIsDroppedOnlyWithoutAnActivePhase(t *testing.T) {
	for _, reading := range []phaseReading{{}, {phase: "plan"}, {err: errors.New("run unreadable")}} {
		rt := coordinator.NewRuntime(coordinator.RuntimeDeps{})
		svc := New(storetest.New(t, "proj-1").Sessions, stubGate{}, &promptstate.MutexRegistry{}, nil, nil, &batchcontrol.Service{})
		svc.SetRuntime(rt)
		svc.SetWorkflow(&WorkflowDomains{Policy: reading})
		waits := rt.CoordinatorLoop().Waits
		waits.EnterSleep(t.Context(), "waiting", time.Now().UTC().Add(time.Hour), "test",
			[]loopwake.WaitTrigger{loopwake.WaitTriggerTimer}, nil, loopwake.SleepMoverHost, loopwake.SleepHoldExplicitWait)
		svc.DisarmInactiveWorkflow(t.Context(), "waiting")
		dropped := !slices.Contains(waits.Triggers("waiting"), loopwake.WaitTriggerTimer)
		if inactive := reading.phase == "" && reading.err == nil; dropped != inactive {
			t.Errorf("timer dropped = %v with phase %q, %v", dropped, reading.phase, reading.err)
		}
		waits.StopSleepTimers()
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
