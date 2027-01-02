package session

import (
	"context"
	"testing"

	awaitstore "github.com/lycaon/lycaon/internal/await"
	"github.com/lycaon/lycaon/internal/coordinator/loopwake"
	"github.com/lycaon/lycaon/internal/llm"
	"github.com/lycaon/lycaon/internal/session/store/storetest"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testtool"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/oartest"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/toolstest"
	"github.com/lycaon/lycaon/pkg/api"
)

// User input interrupts a parked command; the user's turn opens with the
// program's interrupted result, ahead of the user's message.
func TestUserTurnOpensWithTheInterruptedParkedProgram(t *testing.T) {
	sessionStore := storetest.New(t, testdbseed.DefaultProjectID)
	registry := toolstest.NewRegistry()
	mgr := NewHost(sessionStore, Models{Client: llm.NewMockProvider(testMockConfig(t)), Limits: settings.DefaultSessionLimits()}, registry)
	oartest.InstallCloseoutPolicy(t, mgr)
	mgr.Coordinator.Guards.SetToolMetadata(testtool.RegistryInvoker{Registry: registry})
	sess, err := sessionStore.Sessions.Create(t.Context(), api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)
	database := testdbfixture.Open(t, "waits.db")
	testdbseed.InsertSession(t, database, sess.ID, testdbseed.DefaultProjectID)
	loop := mgr.Coordinator.Runtime.CoordinatorLoop()
	loop.Subscriptions.SetWaitStore(&awaitstore.Store{DB: database})
	t.Cleanup(func() { loop.ForgetSession(context.Background(), sess.ID) })

	const partial = `{"program_id":"program-1","state":"interrupted","status":130,"stdout":"start\n"}`
	// A real outer bound keeps the park's timer backstop from firing while the
	// turn below is opening; a zero deadline arms a one-millisecond backstop
	// that races InterruptSleep and queues a scheduled kick this test cannot
	// render. Production parks always carry the program's own deadline.
	parked, err := loopwake.ProgramParking{Subscriptions: loop.Subscriptions}.ParkProgram(t.Context(),
		tools.ToolContext{Identity: tools.InvocationIdentity{SessionID: sess.ID, ProjectID: testdbseed.DefaultProjectID, ToolCallID: "call-1"}},
		tools.ProgramPark{ProgramID: "program-1", Reason: "sleep 600", Claim: func() bool { return true }, Interrupt: func(context.Context) tools.ProgramReceipt {
			return tools.ProgramReceipt{State: api.CommandProgramStateInterrupted, Result: partial}
		}})
	testutil.FailErr(t, "park program", err)

	refuse := func(ddl string) {
		_, err := sessionStore.DB().ExecContext(t.Context(), ddl)
		testutil.FailErr(t, "change what the store refuses", err)
	}
	// A chat that cannot take the result does not lose it: the next turn has it.
	refuse(`CREATE TRIGGER refuse BEFORE INSERT ON messages WHEN NEW.content LIKE 'Wait ended%' BEGIN SELECT RAISE(ABORT, 'refused'); END`)
	if _, err = mgr.Submissions.Prompt(t.Context(), sess.ID, "stop waiting"); err == nil {
		t.Fatal("the turn ran without the result of the command it interrupted")
	}
	refuse(`DROP TRIGGER refuse`)
	_, err = mgr.Submissions.Prompt(t.Context(), sess.ID, "stop waiting")
	testutil.FailErr(t, "run user turn", err)
	msgs, err := mgr.Runner.Transcript.GetMessages(t.Context(), sess.ID)
	testutil.FailErr(t, "read transcript", err)
	ended, user, delivered := -1, -1, 0
	for i, msg := range msgs {
		switch {
		case msg.Kind == api.MessageKindHostLoopWake && msg.Content == "Wait ended: program_done (interrupted). Code: TOOL_OWNER_INTERRUPTED\n\n"+partial:
			ended, delivered = i, delivered+1
		case msg.Origin == api.MessageOriginUser && msg.Content == "stop waiting":
			user = i
		}
	}
	if delivered != 1 || msgs[ended].ID != parked.LeaseID() {
		t.Fatalf("the interrupted program was delivered %d times: %+v", delivered, msgs)
	}
	if ended < 0 || user < 0 || ended > user || msgs[ended].Visibility != api.MessageVisibilityInternal {
		t.Fatalf("interrupted program at %d, user message at %d: %+v", ended, user, msgs)
	}
	testutil.FailErr(t, "open another turn", loop.Deliveries.DeliverEndedWaits(t.Context(), sess.ID, func(again loopwake.EndedWait) error {
		t.Errorf("the interrupted program is delivered again: %+v", again)
		return nil
	}))
}

// User input while a parked command supports detach lets the program keep
// running and opens the user's turn with its handle and output so far.
func TestUserTurnOpensWithTheDetachedParkedProgram(t *testing.T) {
	sessionStore := storetest.New(t, testdbseed.DefaultProjectID)
	registry := toolstest.NewRegistry()
	mgr := NewHost(sessionStore, Models{Client: llm.NewMockProvider(testMockConfig(t)), Limits: settings.DefaultSessionLimits()}, registry)
	oartest.InstallCloseoutPolicy(t, mgr)
	mgr.Coordinator.Guards.SetToolMetadata(testtool.RegistryInvoker{Registry: registry})
	sess, err := sessionStore.Sessions.Create(t.Context(), api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)
	database := testdbfixture.Open(t, "waits.db")
	testdbseed.InsertSession(t, database, sess.ID, testdbseed.DefaultProjectID)
	loop := mgr.Coordinator.Runtime.CoordinatorLoop()
	loop.Subscriptions.SetWaitStore(&awaitstore.Store{DB: database})
	t.Cleanup(func() { loop.ForgetSession(context.Background(), sess.ID) })

	const running = `{"program_id":"program-2","state":"running","handle":"job-42","stdout":"listening\n"}`
	interrupted := false
	parked, err := loopwake.ProgramParking{Subscriptions: loop.Subscriptions}.ParkProgram(t.Context(),
		tools.ToolContext{Identity: tools.InvocationIdentity{SessionID: sess.ID, ProjectID: testdbseed.DefaultProjectID, ToolCallID: "call-2"}},
		tools.ProgramPark{
			ProgramID: "program-2", Reason: "sleep 600", Claim: func() bool { return true },
			Detach: func(context.Context) (tools.PromotedProgram, error) {
				return tools.PromotedProgram{Handle: "job-42", Result: running}, nil
			},
			Interrupt: func(context.Context) tools.ProgramReceipt {
				interrupted = true
				return tools.ProgramReceipt{State: api.CommandProgramStateInterrupted}
			},
		})
	testutil.FailErr(t, "park program", err)

	_, err = mgr.Submissions.Prompt(t.Context(), sess.ID, "continue while it runs")
	testutil.FailErr(t, "run user turn", err)
	if interrupted {
		t.Fatal("user message interrupted parked program instead of detaching it")
	}
	msgs, err := mgr.Runner.Transcript.GetMessages(t.Context(), sess.ID)
	testutil.FailErr(t, "read transcript", err)
	ended, user, delivered := -1, -1, 0
	for i, msg := range msgs {
		switch {
		case msg.Kind == api.MessageKindHostLoopWake && msg.Content == "Wait ended before program_done (running)\n\n"+running:
			ended, delivered = i, delivered+1
		case msg.Origin == api.MessageOriginUser && msg.Content == "continue while it runs":
			user = i
		}
	}
	if delivered != 1 || msgs[ended].ID != parked.LeaseID() {
		t.Fatalf("the detached program was delivered %d times: %+v", delivered, msgs)
	}
	if ended < 0 || user < 0 || ended > user || msgs[ended].Visibility != api.MessageVisibilityInternal {
		t.Fatalf("detached program at %d, user message at %d: %+v", ended, user, msgs)
	}
}
