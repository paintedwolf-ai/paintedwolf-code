package session

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/coordinator/loopwake"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/events"
	"github.com/lycaon/lycaon/internal/llm"
	"github.com/lycaon/lycaon/internal/llm/failure"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/session/lifecycle"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/session/store/storetest"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools/toolstest"
	"github.com/lycaon/lycaon/pkg/api"
)

type sessionStatusFailStore struct {
	store.SessionRepository
	err error
}

type alwaysWithholdPromptLLM struct{}

func (alwaysWithholdPromptLLM) Complete(context.Context, modelcall.CompletionRequest) (*modelcall.Completion, error) {
	return nil, &llm.ModelRequestSecretWithheldError{Guidance: "continue without it"}
}

func (alwaysWithholdPromptLLM) Stream(context.Context, modelcall.CompletionRequest) (<-chan modelcall.StreamChunk, error) {
	return nil, &llm.ModelRequestSecretWithheldError{Guidance: "continue without it"}
}

func (s *sessionStatusFailStore) SetSessionIdle(context.Context, string, api.SessionIdleDisposition) error {
	return s.err
}

func TestFinishPromptExecutionPropagatesIdlePersistenceFailure(t *testing.T) {
	ctx := context.Background()
	wantErr := errors.New("status store unavailable")
	repositories := storetest.New(t, testdbseed.DefaultProjectID)
	st := &sessionStatusFailStore{SessionRepository: repositories.Sessions, err: wantErr}
	repositories.Sessions = st
	mgr := NewHost(repositories, Models{Client: nil, Provider: nil, Limits: settings.DefaultSessionLimits(), Cost: nil}, toolstest.NewRegistry())
	sess, err := st.Create(ctx, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)
	testutil.FailErr(t, "mark visible turn busy", st.SessionRepository.SetSessionStatus(ctx, sess.ID, api.SessionStatusBusy))
	mgr.Runner.Settlement.Begin(sess.ID, "")

	testutil.FailErr(t, "finish prompt execution", mgr.Runner.Settlement.Finish(ctx, sess.ID, true, false, ""))
	err = mgr.Runner.Settlement.Drain(ctx, sess.ID)
	if !errors.Is(err, wantErr) {
		t.Fatalf("finish error = %v, want idle persistence failure", err)
	}
}

func TestFinishPromptExecutionPropagatesTopologyReportFailure(t *testing.T) {
	ctx := context.Background()
	wantErr := errors.New("topology store unavailable")
	st := storetest.New(t, testdbseed.DefaultProjectID)
	mgr := NewHost(st, Models{Client: nil, Provider: nil, Limits: settings.DefaultSessionLimits(), Cost: nil}, toolstest.NewRegistry())
	view := &recordingWorkflowView{topologyErr: wantErr}
	workflowFixture1 := view
	mgr.SetWorkflowDomains(&WorkflowDomains{Runs: workflowFixture1, Policy: workflowFixture1, Ambient: workflowFixture1, Blueprints: workflowFixture1, Batch: workflowFixture1, Slash: workflowFixture1, Requests: workflowFixture1, Feedback: workflowFixture1, Transcript: workflowFixture1, Asks: workflowFixture1, Fanout: workflowFixture1, Phases: workflowFixture1, Reports: workflowFixture1, Recovery: workflowFixture1, Cleanup: workflowFixture1})
	sess, err := st.Sessions.Create(ctx, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)

	err = mgr.Runner.Settlement.Finish(ctx, sess.ID, false, false, "committed-closeout")
	if view.closeoutID != "committed-closeout" {
		t.Fatalf("delivery lost committed message: %q", view.closeoutID)
	}
	if !errors.Is(err, wantErr) {
		t.Fatalf("finish error = %v, want topology report failure", err)
	}
}

func TestFinishPromptExecutionReconcilesWorkflowCompletion(t *testing.T) {
	ctx := t.Context()
	st := storetest.New(t, testdbseed.DefaultProjectID)
	view := &recordingWorkflowView{}
	mgr := NewHost(st, Models{Client: nil, Provider: nil, Limits: settings.DefaultSessionLimits(), Cost: nil}, toolstest.NewRegistry())
	workflowFixture2 := view
	mgr.SetWorkflowDomains(&WorkflowDomains{Runs: workflowFixture2, Policy: workflowFixture2, Ambient: workflowFixture2, Blueprints: workflowFixture2, Batch: workflowFixture2, Slash: workflowFixture2, Requests: workflowFixture2, Feedback: workflowFixture2, Transcript: workflowFixture2, Asks: workflowFixture2, Fanout: workflowFixture2, Phases: workflowFixture2, Reports: workflowFixture2, Recovery: workflowFixture2, Cleanup: workflowFixture2})
	sess, err := st.Sessions.Create(ctx, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)

	testutil.FailErr(t, "finish prompt execution", mgr.Runner.Settlement.Finish(ctx, sess.ID, false, true, ""))
	if len(view.calls) == 0 || view.calls[0] != "ReconcileTurnCompletion" {
		t.Fatalf("workflow turn-end calls = %v want completion reconciliation first", view.calls)
	}
}

func TestFinishPromptExecutionKeepsUserTurnBusyAcrossHostContinuation(t *testing.T) {
	ctx := t.Context()
	st := storetest.New(t, testdbseed.DefaultProjectID)
	mgr := NewHost(st, Models{Client: nil, Provider: nil, Limits: settings.DefaultSessionLimits(), Cost: nil}, toolstest.NewRegistry())
	hub := events.NewMemoryHub()
	mgr.SetEventPublisher(&events.Publisher{Hub: hub})
	sess, err := st.Sessions.Create(ctx, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)
	testutil.FailErr(t, "mark visible turn busy", st.Sessions.SetSessionStatus(ctx, sess.ID, api.SessionStatusBusy))
	eventCh, unsubscribe, err := hub.Subscribe(ctx, events.Subscription{Project: sess.ProjectID, Viewer: testutil.HostOwner()})
	testutil.FailErr(t, "subscribe to session events", err)
	t.Cleanup(unsubscribe)

	mgr.Runner.Settlement.Begin(sess.ID, "")
	mgr.Coordinator.Runtime.CoordinatorLoop().Waits.MarkWaitCalled(sess.ID)
	testutil.FailErr(t, "finish waiting prompt", mgr.Runner.Settlement.Finish(ctx, sess.ID, false, false, ""))
	afterWait, err := st.Sessions.Get(ctx, sess.ID)
	testutil.FailErr(t, "read session after wait", err)
	if afterWait.Status != api.SessionStatusBusy {
		t.Fatalf("status after wait = %q want busy until host continuation settles", afterWait.Status)
	}
	assertNoSessionIdleEvent(t, eventCh)

	loop := mgr.Coordinator.Runtime.CoordinatorLoop()
	finishExecution := loop.Admission.BeginPromptExecution(t.Context(), sess.ID)
	loop.Nudges.Nudge(ctx, sess.ID, anchor.PhaseAdvanced, "", "", anchor.Envelope{})
	mgr.Runner.Settlement.Begin(sess.ID, "")
	testutil.FailErr(t, "finish terminal host prompt", mgr.Runner.Settlement.Finish(ctx, sess.ID, false, true, ""))
	deferred, err := st.Sessions.Get(ctx, sess.ID)
	testutil.FailErr(t, "read session before queued wake drain", err)
	if deferred.Status != api.SessionStatusBusy {
		t.Fatalf("status before queued wake drain = %q want busy", deferred.Status)
	}
	assertNoSessionIdleEvent(t, eventCh)

	finishExecution()
	testutil.FailErr(t, "drain queued wake", mgr.Runner.Settlement.Drain(ctx, sess.ID))
	loop.Turns.WaitForAsyncTurns(ctx)
	idle := sessionIdleEvents(t, eventCh)
	if len(idle) != 1 || idle[0].ID != sess.ID || idle[0].IdleDisposition != api.SessionIdleDispositionCompleted {
		t.Fatalf("terminal events = %+v, want one completed idle for %s", idle, sess.ID)
	}
	settled, err := st.Sessions.Get(ctx, sess.ID)
	testutil.FailErr(t, "read settled session after queued wake drain", err)
	if settled.Status != api.SessionStatusIdle {
		t.Fatalf("status after terminal host prompt = %q want idle", settled.Status)
	}
}

func assertNoSessionIdleEvent(t *testing.T, eventCh <-chan api.EventEnvelope) {
	t.Helper()
	if idle := sessionIdleEvents(t, eventCh); len(idle) != 0 {
		t.Fatalf("intermediate continuation published terminal session events: %+v", idle)
	}
}

func sessionIdleEvents(t *testing.T, eventCh <-chan api.EventEnvelope) []api.SessionEvent {
	t.Helper()
	var idle []api.SessionEvent
	for {
		select {
		case envelope, ok := <-eventCh:
			if !ok {
				t.Fatal("session event stream closed")
			}
			if envelope.Topic != api.EventTopicSession {
				continue
			}
			var event api.SessionEvent
			testutil.FailErr(t, "decode session event", json.Unmarshal(envelope.Data, &event))
			if event.Status == api.SessionStatusIdle {
				idle = append(idle, event)
			}
		default:
			return idle
		}
	}
}

func TestFinishPromptExecutionKeepsUserTurnBusyWhileWaitIsArmed(t *testing.T) {
	ctx := t.Context()
	st := storetest.New(t, testdbseed.DefaultProjectID)
	mgr := NewHost(st, Models{Client: nil, Provider: nil, Limits: settings.DefaultSessionLimits(), Cost: nil}, toolstest.NewRegistry())
	sess, err := st.Sessions.Create(ctx, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)
	testutil.FailErr(t, "mark visible turn busy", st.Sessions.SetSessionStatus(ctx, sess.ID, api.SessionStatusBusy))

	loop := mgr.Coordinator.Runtime.CoordinatorLoop()
	loop.Waits.EnterSleep(
		ctx,
		sess.ID,
		time.Now().UTC().Add(time.Minute),
		"process in flight",
		[]loopwake.WaitTrigger{loopwake.WaitTriggerProcessDone},
		[]string{"command-1"},
		loopwake.SleepMoverHost,
		loopwake.SleepHoldExplicitWait,
	)
	loop.Waits.MarkWaitCalled(sess.ID)
	mgr.Runner.Settlement.Begin(sess.ID, "")
	testutil.FailErr(t, "finish waiting prompt", mgr.Runner.Settlement.Finish(ctx, sess.ID, false, true, ""))

	waiting, err := st.Sessions.Get(ctx, sess.ID)
	testutil.FailErr(t, "read waiting session", err)
	if waiting.Status != api.SessionStatusBusy {
		t.Fatalf("status while wait armed = %q want busy", waiting.Status)
	}
}

func TestFinishPromptExecutionPropagatesCompletionReconciliationFailure(t *testing.T) {
	ctx := t.Context()
	wantErr := errors.New("workflow completion unavailable")
	st := storetest.New(t, testdbseed.DefaultProjectID)
	mgr := NewHost(st, Models{Client: nil, Provider: nil, Limits: settings.DefaultSessionLimits(), Cost: nil}, toolstest.NewRegistry())
	workflowFixture3 := &recordingWorkflowView{completionErr: wantErr}
	mgr.SetWorkflowDomains(&WorkflowDomains{Runs: workflowFixture3, Policy: workflowFixture3, Ambient: workflowFixture3, Blueprints: workflowFixture3, Batch: workflowFixture3, Slash: workflowFixture3, Requests: workflowFixture3, Feedback: workflowFixture3, Transcript: workflowFixture3, Asks: workflowFixture3, Fanout: workflowFixture3, Phases: workflowFixture3, Reports: workflowFixture3, Recovery: workflowFixture3, Cleanup: workflowFixture3})
	sess, err := st.Sessions.Create(ctx, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)

	err = mgr.Runner.Settlement.Finish(ctx, sess.ID, false, true, "")
	if !errors.Is(err, wantErr) {
		t.Fatalf("finish error = %v, want completion reconciliation failure", err)
	}
}

func TestSettleDeferredUserTurnDefersWhileSessionLaneOccupied(t *testing.T) {
	ctx := t.Context()
	st := storetest.New(t, testdbseed.DefaultProjectID)
	mgr := NewHost(st, Models{Client: nil, Provider: nil, Limits: settings.DefaultSessionLimits(), Cost: nil}, toolstest.NewRegistry())
	sess, err := st.Sessions.Create(ctx, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)
	testutil.FailErr(t, "mark visible turn busy", st.Sessions.SetSessionStatus(ctx, sess.ID, api.SessionStatusBusy))
	mgr.Runner.Settlement.Defer(sess.ID, api.SessionIdleDispositionCompleted)

	lane := mgr.Runner.Execution.Prompt.Acquire(sess.ID)
	lane.Lock()
	testutil.FailErr(t, "settle occupied session lane", mgr.Runner.Settlement.SettlePending(ctx, sess.ID))
	whileOccupied, err := st.Sessions.Get(ctx, sess.ID)
	testutil.FailErr(t, "read occupied session", err)
	if whileOccupied.Status != api.SessionStatusBusy {
		t.Fatalf("status while session lane is occupied = %q, want busy", whileOccupied.Status)
	}
	lane.Unlock()

	testutil.FailErr(t, "settle released session lane", mgr.Runner.Settlement.SettlePending(ctx, sess.ID))
	settled, err := st.Sessions.Get(ctx, sess.ID)
	testutil.FailErr(t, "read settled session", err)
	if settled.Status != api.SessionStatusIdle {
		t.Fatalf("status after session lane release = %q, want idle", settled.Status)
	}
}

func TestSettleDeferredUserTurnDropsSettlementDuringStop(t *testing.T) {
	ctx := t.Context()
	st := storetest.New(t, testdbseed.DefaultProjectID)
	mgr := NewHost(st, Models{Client: nil, Provider: nil, Limits: settings.DefaultSessionLimits(), Cost: nil}, toolstest.NewRegistry())
	sess, err := st.Sessions.Create(ctx, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)
	mgr.Runner.Settlement.Defer(sess.ID, api.SessionIdleDispositionCompleted)

	flight, leader := mgr.Chats.Gate.Begin(sess.ID)
	if !leader {
		t.Fatal("expected to lead session stop")
	}
	testutil.FailErr(t, "settle stopping session", mgr.Runner.Settlement.SettlePending(ctx, sess.ID))
	if mgr.Runner.Settlement.Pending(sess.ID) {
		t.Fatal("expected stop to discard deferred settlement")
	}
	mgr.Chats.Gate.Finish(sess.ID, flight, nil)
}

func TestTurnEndDispositionDistinguishesFailure(t *testing.T) {
	mgr := NewHost(storetest.New(t, testdbseed.DefaultProjectID), Models{Client: nil, Provider: nil, Limits: settings.DefaultSessionLimits(), Cost: nil}, nil)
	if got := mgr.Runner.Settlement.Disposition(true); got != api.SessionIdleDispositionTurnError {
		t.Fatalf("failed turn disposition = %q", got)
	}
	if got := mgr.Runner.Settlement.Disposition(false); got != api.SessionIdleDispositionCompleted {
		t.Fatalf("successful turn disposition = %q", got)
	}
}

func TestTurnEndDispositionReportsShutdownAsInterrupted(t *testing.T) {
	mgr := NewHost(storetest.New(t, testdbseed.DefaultProjectID), Models{Client: nil, Provider: nil, Limits: settings.DefaultSessionLimits(), Cost: nil}, nil)
	mgr.Runner.Settlement.BeginShutdown()
	if got := mgr.Runner.Settlement.Disposition(true); got != api.SessionIdleDispositionInterrupted {
		t.Fatalf("failed turn during shutdown = %q, want interrupted", got)
	}
	if got := mgr.Runner.Settlement.Disposition(false); got != api.SessionIdleDispositionCompleted {
		t.Fatalf("successful turn during shutdown = %q, want completed", got)
	}
}

func TestPromptWithoutAssistantReturnsNoInvalidResponse(t *testing.T) {
	ctx := context.Background()
	st := storetest.New(t, testdbseed.DefaultProjectID)
	mgr := NewHost(st, Models{Client: alwaysWithholdPromptLLM{}, Provider: nil, Limits: settings.DefaultSessionLimits(), Cost: nil}, toolstest.NewRegistry())
	mgr.SetDataDir(t.TempDir())
	t.Cleanup(func() {
		mgr.BeginEngineShutdown()
		mgr.Coordinator.WaitForTurns(ctx)
		testutil.FailErr(t, "drain prompt host", mgr.WaitForEngineShutdown(ctx))
	})
	sess, err := st.Sessions.Create(ctx, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)

	resp, err := mgr.Submissions.Prompt(ctx, sess.ID, "continue without the credential")
	testutil.FailErr(t, "prompt", err)
	if resp != nil {
		t.Fatalf("response = %+v, want nil when no assistant message exists", resp)
	}
	updated, err := st.Sessions.Get(ctx, sess.ID)
	testutil.FailErr(t, "get session", err)
	if updated.Status != api.SessionStatusIdle {
		t.Fatalf("session status = %q, want idle", updated.Status)
	}
}

// readTurnOutcome reads the chat as a window opened after an engine restart receives it.
func readTurnOutcome(t *testing.T, st *store.Repositories, sessionID string) api.SessionIdleDisposition {
	t.Helper()
	sess, err := store.NewSQL(st.DB().(db.ReadHandle)).Sessions.Get(t.Context(), sessionID)
	testutil.FailErr(t, "read chat", err)
	return sess.IdleDisposition
}

// However a turn ends, a chat read later states the outcome its idle event did.
func TestChatStatesHowItsLastTurnEnded(t *testing.T) {
	providerFailure := &failure.ProviderEmptyCompletionError{ProviderID: "fixture"}
	for name, tc := range map[string]struct {
		want api.SessionIdleDisposition
		end  func(*testing.T, *Host, *store.Repositories, string)
	}{
		"completed": {api.SessionIdleDispositionCompleted, func(t *testing.T, mgr *Host, _ *store.Repositories, id string) {
			_, err := mgr.Submissions.Prompt(t.Context(), id, "Review the project.")
			testutil.FailErr(t, "run turn", err)
		}},
		"model failure": {api.SessionIdleDispositionTurnError, func(t *testing.T, mgr *Host, _ *store.Repositories, id string) {
			mgr.Coordinator.Model.LLM = failingTurnClient{providerFailure}
			if _, err := mgr.Submissions.Prompt(t.Context(), id, "Review the project."); err == nil {
				t.Fatal("the turn succeeded without a model")
			}
		}},
		"unfinished workflow": {api.SessionIdleDispositionTurnError, func(t *testing.T, mgr *Host, st *store.Repositories, id string) {
			mgr.SetWorkflowDomains(workflowDomainFixture(gatedCloseoutView{state: gatedExecuteState()}))
			testutil.FailErr(t, "begin turn", st.Sessions.SetSessionStatus(t.Context(), id, api.SessionStatusBusy))
			testutil.FailErr(t, "settle turn", mgr.Runner.Settlement.Settle(t.Context(), id, api.SessionIdleDispositionCompleted))
		}},
		"stopped by the person": {api.SessionIdleDispositionUserStopped, func(t *testing.T, mgr *Host, _ *store.Repositories, id string) {
			client := stoppedStream{LLMClient: mgr.Coordinator.Model.LLM, entered: make(chan struct{})}
			mgr.Coordinator.Model.LLM = client
			done := make(chan error, 1)
			go func() { _, err := mgr.Submissions.Prompt(t.Context(), id, "Review the project."); done <- err }()
			select {
			case <-client.entered:
			case err := <-done:
				t.Fatalf("the turn ended before its stream: %v", err)
			}
			testutil.FailErr(t, "stop turn", mgr.Stops.Abort(t.Context(), id, "user stopped"))
			if err := <-done; !errors.Is(err, lifecycle.ErrStopping) {
				t.Fatalf("stopped turn returned %v", err)
			}
		}},
		"engine stopped": {api.SessionIdleDispositionInterrupted, func(t *testing.T, mgr *Host, st *store.Repositories, id string) {
			testutil.FailErr(t, "begin turn", st.Sessions.SetSessionStatus(t.Context(), id, api.SessionStatusBusy))
			testutil.FailErr(t, "recover turns", mgr.Stops.Recovery.RecoverOrphanedTurns(t.Context()))
		}},
	} {
		t.Run(name, func(t *testing.T) {
			mgr, st := newTestManager(t)
			sess, sessionEvents := observePendingPrompts(t, mgr, st)
			if got := readTurnOutcome(t, st, sess.ID); got != "" {
				t.Fatalf("a chat without a turn states %q", got)
			}
			tc.end(t, mgr, st, sess.ID)
			var published api.SessionIdleDisposition
			for _, event := range sessionEvents() {
				if event.IdleDisposition != "" {
					published = event.IdleDisposition
				}
			}
			if published != tc.want {
				t.Fatalf("idle event states %q, want %q", published, tc.want)
			}
			if got := readTurnOutcome(t, st, sess.ID); got != tc.want {
				t.Errorf("the chat read later states %q, want %q", got, tc.want)
			}
			testutil.FailErr(t, "begin next turn", st.Sessions.SetSessionStatus(t.Context(), sess.ID, api.SessionStatusBusy))
			if got := readTurnOutcome(t, st, sess.ID); got != "" {
				t.Errorf("a running chat still states %q", got)
			}
		})
	}
}
