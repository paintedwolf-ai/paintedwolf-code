package promptsource

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	awaitstore "github.com/lycaon/lycaon/internal/await"
	"github.com/lycaon/lycaon/internal/coordinator/loopwake"
	"github.com/lycaon/lycaon/internal/events"
	"github.com/lycaon/lycaon/internal/promptresult"
	"github.com/lycaon/lycaon/internal/session/store/storetest"
	"github.com/lycaon/lycaon/internal/session/workeroutcomes"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
)

type toggleFaultSessions struct {
	Sessions
	fail atomic.Bool
	err  error
}

func (s *toggleFaultSessions) Get(ctx context.Context, id string) (*api.Session, error) {
	if s.fail.Load() {
		return nil, s.err
	}
	return s.Sessions.Get(ctx, id)
}

type emptyProjectSessions struct {
	Sessions
}

func (s emptyProjectSessions) Get(_ context.Context, id string) (*api.Session, error) {
	return &api.Session{ID: id, ProjectID: ""}, nil
}

func assertSessionHostErrorEvent(t *testing.T, sub <-chan api.EventEnvelope, wantSessionID, wantProjectID, wantReport string) {
	t.Helper()
	deadline := time.After(5 * time.Second)
	for {
		select {
		case env := <-sub:
			if env.Topic != api.EventTopicSession {
				continue
			}
			var ev api.SessionEvent
			testutil.FailErr(t, "decode session event", json.Unmarshal(env.Data, &ev))
			if ev.ID != wantSessionID || ev.HostError == nil {
				continue
			}
			if ev.ProjectID != wantProjectID {
				t.Fatalf("event project_id = %q, want %q", ev.ProjectID, wantProjectID)
			}
			if ev.HostError.Scope != api.NoticeScopeSession {
				t.Fatalf("host error scope = %q, want %q", ev.HostError.Scope, api.NoticeScopeSession)
			}
			if ev.HostError.Tier != api.NoticeTierNonCatastrophic {
				t.Fatalf("host error tier = %q, want %q", ev.HostError.Tier, api.NoticeTierNonCatastrophic)
			}
			if ev.HostError.Message != wantReport {
				t.Fatalf("host error message = %q, want %q", ev.HostError.Message, wantReport)
			}
			return
		case <-deadline:
			t.Fatalf("timed out waiting for session host error event for session %q", wantSessionID)
		}
	}
}

func assertNoSessionEvents(t *testing.T, label string, sub <-chan api.EventEnvelope) {
	t.Helper()
	select {
	case env := <-sub:
		t.Fatalf("%s: unexpected event published: topic=%s data=%s", label, env.Topic, string(env.Data))
	default:
	}
}

func drainRecoveryWork(t *testing.T, fresh *loopwake.LoopEngine) {
	t.Helper()
	joinCtx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	testutil.FailErr(t, "WaitSleepTimers", fresh.Waits.WaitSleepTimers(joinCtx))
	fresh.Turns.WaitForAsyncTurns(joinCtx)
}

func TestRecoveredWaitFailurePendingReplayRoutesWithDurableProjectOnFaultedSessionStore(t *testing.T) {
	st := storetest.New(t, testdbseed.DefaultProjectID)
	sess, err := st.Sessions.Create(t.Context(), api.CreateSessionRequest{}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)

	otherProjectID := uuid.NewString()
	hub := events.NewMemoryHub()
	sub, unsub, err := hub.Subscribe(t.Context(), events.Subscription{
		Project: sess.ProjectID,
		Viewer:  testutil.HostOwner(),
	})
	testutil.FailErr(t, "subscribe target project", err)
	defer unsub()
	otherSub, otherUnsub, err := hub.Subscribe(t.Context(), events.Subscription{
		Project: otherProjectID,
		Viewer:  testutil.HostOwner(),
	})
	testutil.FailErr(t, "subscribe other project", err)
	defer otherUnsub()

	faulted := &toggleFaultSessions{Sessions: st.Sessions, err: errors.New("session store unavailable")}
	faulted.fail.Store(true)

	prodDeps := (&Loop{
		SessionStore: faulted,
		Events:       &events.Publisher{Hub: hub},
	}).Build()

	awaitDB := &awaitstore.Store{DB: st.DB()}
	lease, err := awaitDB.Arm(t.Context(), awaitstore.Lease{
		SessionID:  sess.ID,
		ProjectID:  sess.ProjectID,
		ProfileID:  "coordinator",
		Deadline:   time.Now().UTC().Add(10 * time.Minute),
		Conditions: []awaitstore.Condition{{Kind: "all_workers_idle"}},
		Reason:     "wait for workers",
	})
	testutil.FailErr(t, "arm wait lease", err)

	const report = "Worker state needs repair before this wait can be judged."
	won, err := awaitDB.SettleLease(t.Context(), lease.ID, "resolved", awaitstore.Condition{
		Kind:    "all_workers_idle",
		Outcome: awaitstore.Outcome(workeroutcomes.WaitInterruptUnknown),
		Code:    "WORKER_STATE_UNKNOWN",
		Report:  report,
	})
	testutil.FailErr(t, "settle unknown wait lease", err)
	if !won {
		t.Fatal("expected unknown wait lease settlement to win")
	}

	var prompts atomic.Int32
	var resumes atomic.Int32
	fresh := loopwake.NewLoopEngine()
	fresh.Subscriptions.SetWaitStore(awaitDB)
	fresh.SetDeps(loopwake.LoopDeps{
		GetSession:             faulted.Get,
		ParentWorkerReading:    prodDeps.ParentWorkerReading,
		Limits:                 func(context.Context, *api.Session) settings.SessionLimits { return settings.DefaultSessionLimits() },
		IsCoordinatorSession:   func(context.Context, *api.Session) bool { return true },
		OnRecoveredWaitFailure: prodDeps.OnRecoveredWaitFailure,
		RunPrompt: func(context.Context, loopwake.HostWakeActionableInput) (*promptresult.Result, error) {
			prompts.Add(1)
			return &promptresult.Result{}, nil
		},
		RunWaitResume: func(context.Context, string, loopwake.WaitDelivery) (*promptresult.Result, error) {
			resumes.Add(1)
			return &promptresult.Result{}, nil
		},
	})

	testutil.FailErr(t, "RecoverWaitLeases", loopwake.RecoverWaitLeases(t.Context(), fresh.Subscriptions, awaitDB))
	assertSessionHostErrorEvent(t, sub, sess.ID, sess.ProjectID, report)
	drainRecoveryWork(t, fresh)
	assertNoSessionEvents(t, "target project duplicate check", sub)
	assertNoSessionEvents(t, "cross-project isolation check", otherSub)

	if prompts.Load() != 0 || resumes.Load() != 0 {
		t.Fatalf("model dispatches prompts=%d resumes=%d, want 0/0", prompts.Load(), resumes.Load())
	}
	pending, err := awaitDB.PendingAgentResumes(t.Context())
	testutil.FailErr(t, "PendingAgentResumes after delivery", err)
	if len(pending) != 0 {
		t.Fatalf("pending resumes = %d, want 0 after successful host error delivery", len(pending))
	}

	// Second recovery pass must not duplicate the delivered notice.
	testutil.FailErr(t, "second RecoverWaitLeases", loopwake.RecoverWaitLeases(t.Context(), fresh.Subscriptions, awaitDB))
	drainRecoveryWork(t, fresh)
	assertNoSessionEvents(t, "post-recovery duplicate check", sub)
	assertNoSessionEvents(t, "post-recovery cross-project check", otherSub)
	if prompts.Load() != 0 || resumes.Load() != 0 {
		t.Fatalf("post-recovery model dispatches prompts=%d resumes=%d, want 0/0", prompts.Load(), resumes.Load())
	}
}

func TestRecoveredWaitFailureOnDamagedStateRoutesWithDurableProjectOnFaultedSessionStore(t *testing.T) {
	st := storetest.New(t, testdbseed.DefaultProjectID)
	sess, err := st.Sessions.Create(t.Context(), api.CreateSessionRequest{}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)

	otherProjectID := uuid.NewString()
	hub := events.NewMemoryHub()
	sub, unsub, err := hub.Subscribe(t.Context(), events.Subscription{
		Project: sess.ProjectID,
		Viewer:  testutil.HostOwner(),
	})
	testutil.FailErr(t, "subscribe target project", err)
	defer unsub()
	otherSub, otherUnsub, err := hub.Subscribe(t.Context(), events.Subscription{
		Project: otherProjectID,
		Viewer:  testutil.HostOwner(),
	})
	testutil.FailErr(t, "subscribe other project", err)
	defer otherUnsub()

	faulted := &toggleFaultSessions{Sessions: st.Sessions, err: errors.New("session store unavailable")}
	faulted.fail.Store(true)

	prodDeps := (&Loop{
		SessionStore: faulted,
		Events:       &events.Publisher{Hub: hub},
	}).Build()

	awaitDB := &awaitstore.Store{DB: st.DB()}
	_, err = awaitDB.Arm(t.Context(), awaitstore.Lease{
		SessionID:  sess.ID,
		ProjectID:  sess.ProjectID,
		ProfileID:  "coordinator",
		Deadline:   time.Now().UTC().Add(10 * time.Minute),
		Conditions: []awaitstore.Condition{{Kind: "all_workers_idle"}},
		Reason:     "wait for workers",
	})
	testutil.FailErr(t, "arm wait lease", err)

	var prompts atomic.Int32
	var resumes atomic.Int32
	fresh := loopwake.NewLoopEngine()
	reports := workeroutcomes.WaitReports{RecoveryRequired: "repair required"}
	err = loopwake.RegisterWaitTool(tools.NewDefaultRegistry(), fresh.Subscriptions, loopwake.WaitToolDeps{
		Store: awaitDB, WaitReports: reports, RuntimeContext: t.Context(),
		WorkerKnown: func(context.Context, string, string) (bool, error) { return false, nil },
	})
	testutil.FailErr(t, "register wait", err)
	fresh.SetDeps(loopwake.LoopDeps{
		GetSession:           st.Sessions.Get,
		Limits:               func(context.Context, *api.Session) settings.SessionLimits { return settings.DefaultSessionLimits() },
		IsCoordinatorSession: func(context.Context, *api.Session) bool { return true },
		ParentWorkerReading: func(context.Context, *api.Session) (workeroutcomes.ParentReading, error) {
			return workeroutcomes.ParentReading{}, &workeroutcomes.ReadUnknownError{Kind: workeroutcomes.ReadUnknownRecoveryRequired}
		},
		OnRecoveredWaitFailure: prodDeps.OnRecoveredWaitFailure,
		RunPrompt: func(context.Context, loopwake.HostWakeActionableInput) (*promptresult.Result, error) {
			prompts.Add(1)
			return &promptresult.Result{}, nil
		},
		RunWaitResume: func(context.Context, string, loopwake.WaitDelivery) (*promptresult.Result, error) {
			resumes.Add(1)
			return &promptresult.Result{}, nil
		},
	})

	testutil.FailErr(t, "RecoverWaitLeases", loopwake.RecoverWaitLeases(t.Context(), fresh.Subscriptions, awaitDB))
	fresh.Subscriptions.AskAgain(t.Context())
	assertSessionHostErrorEvent(
		t,
		sub,
		sess.ID,
		sess.ProjectID,
		reports.RecoveryRequired,
	)
	drainRecoveryWork(t, fresh)
	assertNoSessionEvents(t, "damaged state duplicate check", sub)
	assertNoSessionEvents(t, "damaged state cross-project check", otherSub)

	if prompts.Load() != 0 || resumes.Load() != 0 {
		t.Fatalf("damaged state model dispatches prompts=%d resumes=%d, want 0/0", prompts.Load(), resumes.Load())
	}
	pending, err := awaitDB.PendingAgentResumes(t.Context())
	testutil.FailErr(t, "PendingAgentResumes after damaged state", err)
	if len(pending) != 0 {
		t.Fatalf("pending resumes = %d, want 0 after damaged state delivery", len(pending))
	}

	// Subsequent recovery must not re-emit the notice.
	testutil.FailErr(t, "second RecoverWaitLeases", loopwake.RecoverWaitLeases(t.Context(), fresh.Subscriptions, awaitDB))
	drainRecoveryWork(t, fresh)
	assertNoSessionEvents(t, "post-damage duplicate check", sub)
	assertNoSessionEvents(t, "post-damage cross-project check", otherSub)
	if prompts.Load() != 0 || resumes.Load() != 0 {
		t.Fatalf("post-damage model dispatches prompts=%d resumes=%d, want 0/0", prompts.Load(), resumes.Load())
	}
}

func TestRecoveredWaitFailureMissingDurableProjectFallsBackAndPreservesOnLookupFault(t *testing.T) {
	st := storetest.New(t, testdbseed.DefaultProjectID)
	sess, err := st.Sessions.Create(t.Context(), api.CreateSessionRequest{}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)

	otherProjectID := uuid.NewString()
	hub := events.NewMemoryHub()
	sub, unsub, err := hub.Subscribe(t.Context(), events.Subscription{
		Project: sess.ProjectID,
		Viewer:  testutil.HostOwner(),
	})
	testutil.FailErr(t, "subscribe target project", err)
	defer unsub()
	otherSub, otherUnsub, err := hub.Subscribe(t.Context(), events.Subscription{
		Project: otherProjectID,
		Viewer:  testutil.HostOwner(),
	})
	testutil.FailErr(t, "subscribe other project", err)
	defer otherUnsub()

	faulted := &toggleFaultSessions{Sessions: st.Sessions, err: errors.New("session store temporarily down")}
	faulted.fail.Store(true)

	prodDeps := (&Loop{
		SessionStore: faulted,
		Events:       &events.Publisher{Hub: hub},
	}).Build()

	awaitDB := &awaitstore.Store{DB: st.DB()}
	lease, err := awaitDB.Arm(t.Context(), awaitstore.Lease{
		SessionID:  sess.ID,
		ProjectID:  sess.ProjectID,
		ProfileID:  "coordinator",
		Deadline:   time.Now().UTC().Add(10 * time.Minute),
		Conditions: []awaitstore.Condition{{Kind: "all_workers_idle"}},
		Reason:     "wait for workers",
	})
	testutil.FailErr(t, "arm wait lease", err)

	const report = "Worker state needs repair before this wait can be judged."
	won, err := awaitDB.SettleLease(t.Context(), lease.ID, "resolved", awaitstore.Condition{
		Kind:    "all_workers_idle",
		Outcome: awaitstore.Outcome(workeroutcomes.WaitInterruptUnknown),
		Code:    "WORKER_STATE_UNKNOWN",
		Report:  report,
	})
	testutil.FailErr(t, "settle unknown wait lease", err)
	if !won {
		t.Fatal("expected unknown wait lease settlement to win")
	}
	// Pass empty ProjectID into PublishRecoveredWaitFailure to exercise the
	// SessionStore.Get fallback and explicit failure path when durable project
	// scope is absent.

	var hookCalls atomic.Int32
	var lastHookErr atomic.Pointer[error]
	var prompts atomic.Int32
	var resumes atomic.Int32
	fresh := loopwake.NewLoopEngine()
	fresh.Subscriptions.SetWaitStore(awaitDB)
	fresh.SetDeps(loopwake.LoopDeps{
		GetSession:           faulted.Get,
		ParentWorkerReading:  prodDeps.ParentWorkerReading,
		Limits:               func(context.Context, *api.Session) settings.SessionLimits { return settings.DefaultSessionLimits() },
		IsCoordinatorSession: func(context.Context, *api.Session) bool { return true },
		OnRecoveredWaitFailure: func(ctx context.Context, failure loopwake.RecoveredWaitFailure) error {
			hookCalls.Add(1)
			failure.ProjectID = ""
			hookErr := prodDeps.OnRecoveredWaitFailure(ctx, failure)
			lastHookErr.Store(&hookErr)
			return hookErr
		},
		RunPrompt: func(context.Context, loopwake.HostWakeActionableInput) (*promptresult.Result, error) {
			prompts.Add(1)
			return &promptresult.Result{}, nil
		},
		RunWaitResume: func(context.Context, string, loopwake.WaitDelivery) (*promptresult.Result, error) {
			resumes.Add(1)
			return &promptresult.Result{}, nil
		},
	})

	// Phase 1: missing durable ProjectID + faulted session lookup -> explicit error,
	// no silent consumption, no model wake, no attempt before the next pass.
	testutil.FailErr(t, "first RecoverWaitLeases with faulted store", loopwake.RecoverWaitLeases(t.Context(), fresh.Subscriptions, awaitDB))
	testutil.WaitFor(t, "failure hook invoked once", func() bool { return hookCalls.Load() == 1 })
	drainRecoveryWork(t, fresh)
	assertNoSessionEvents(t, "faulted lookup emits no event", sub)
	assertNoSessionEvents(t, "faulted lookup emits no cross-project event", otherSub)

	if errPtr := lastHookErr.Load(); errPtr == nil || *errPtr == nil {
		t.Fatal("expected explicit error from OnRecoveredWaitFailure when durable ProjectID is empty and SessionStore.Get fails")
	}
	if hookCalls.Load() != 1 {
		t.Fatalf("hookCalls = %d, want 1 (no unbounded retry)", hookCalls.Load())
	}
	if !fresh.Nudges.HasPendingLoopWakes(sess.ID) {
		t.Fatal("the session no longer owes the notice that could not be delivered")
	}
	if prompts.Load() != 0 || resumes.Load() != 0 {
		t.Fatalf("model dispatches prompts=%d resumes=%d, want 0/0", prompts.Load(), resumes.Load())
	}
	pending, err := awaitDB.PendingAgentResumes(t.Context())
	testutil.FailErr(t, "PendingAgentResumes after failed delivery", err)
	if len(pending) != 1 || pending[0].ID != lease.ID {
		t.Fatalf("pending resumes = %+v, want lease %q preserved for recovery", pending, lease.ID)
	}

	// Phase 2: SessionStore recovers -> fallback lookup resolves ProjectID and delivers once.
	faulted.fail.Store(false)
	fresh.Subscriptions.AskAgain(t.Context())
	assertSessionHostErrorEvent(t, sub, sess.ID, sess.ProjectID, report)
	drainRecoveryWork(t, fresh)
	assertNoSessionEvents(t, "recovered fallback duplicate check", sub)
	assertNoSessionEvents(t, "recovered fallback cross-project check", otherSub)

	if errPtr := lastHookErr.Load(); errPtr == nil || *errPtr != nil {
		t.Fatalf("expected nil error on recovered fallback delivery, got %v", *errPtr)
	}
	if fresh.Nudges.HasPendingLoopWakes(sess.ID) {
		t.Fatal("the session still owes the delivered notice")
	}
	if prompts.Load() != 0 || resumes.Load() != 0 {
		t.Fatalf("model dispatches after recovery prompts=%d resumes=%d, want 0/0", prompts.Load(), resumes.Load())
	}
	pending, err = awaitDB.PendingAgentResumes(t.Context())
	testutil.FailErr(t, "PendingAgentResumes after recovered delivery", err)
	if len(pending) != 0 {
		t.Fatalf("pending resumes = %d, want 0 after recovered delivery", len(pending))
	}

	// Phase 3: subsequent recovery must not duplicate the delivered notice.
	testutil.FailErr(t, "third RecoverWaitLeases after delivery", loopwake.RecoverWaitLeases(t.Context(), fresh.Subscriptions, awaitDB))
	drainRecoveryWork(t, fresh)
	assertNoSessionEvents(t, "post-fallback-recovery duplicate check", sub)
	assertNoSessionEvents(t, "post-fallback-recovery cross-project check", otherSub)
	if prompts.Load() != 0 || resumes.Load() != 0 {
		t.Fatalf("post-fallback-recovery model dispatches prompts=%d resumes=%d, want 0/0", prompts.Load(), resumes.Load())
	}
}

func TestPublishRecoveredWaitFailureEdgeCases(t *testing.T) {
	failure := loopwake.RecoveredWaitFailure{
		SessionID: "sess-edge",
		LeaseID:   "lease-edge",
		Condition: awaitstore.Condition{
			Kind:    "all_workers_idle",
			Outcome: awaitstore.Outcome(workeroutcomes.WaitInterruptUnknown),
			Code:    "WORKER_STATE_UNKNOWN",
			Report:  "Worker state unavailable.",
		},
	}

	t.Run("absent publisher is safe", func(t *testing.T) {
		var nilLoop *Loop
		if err := nilLoop.PublishRecoveredWaitFailure(t.Context(), failure); err != nil {
			t.Fatalf("nil loop returned err=%v, want nil", err)
		}
		deps := (&Loop{}).Build()
		if err := deps.OnRecoveredWaitFailure(t.Context(), failure); err != nil {
			t.Fatalf("absent publisher returned err=%v, want nil", err)
		}
	})

	t.Run("missing project and nil session store returns error", func(t *testing.T) {
		hub := events.NewMemoryHub()
		deps := (&Loop{Events: &events.Publisher{Hub: hub}}).Build()
		err := deps.OnRecoveredWaitFailure(t.Context(), failure)
		if err == nil || !strings.Contains(err.Error(), "missing project scope") {
			t.Fatalf("err = %v, want missing project scope error", err)
		}
	})

	t.Run("missing project and session with empty project returns error", func(t *testing.T) {
		hub := events.NewMemoryHub()
		deps := (&Loop{
			SessionStore: emptyProjectSessions{},
			Events:       &events.Publisher{Hub: hub},
		}).Build()
		err := deps.OnRecoveredWaitFailure(t.Context(), failure)
		if err == nil || !strings.Contains(err.Error(), "empty project scope") {
			t.Fatalf("err = %v, want empty project scope error", err)
		}
	})

	t.Run("invalid project UUID rejected by ValidatePublishScope", func(t *testing.T) {
		hub := events.NewMemoryHub()
		deps := (&Loop{Events: &events.Publisher{Hub: hub}}).Build()
		bad := failure
		bad.ProjectID = "not-a-valid-uuid"
		err := deps.OnRecoveredWaitFailure(t.Context(), bad)
		if err == nil {
			t.Fatal("expected ValidatePublishScope error for non-UUID ProjectID, got nil")
		}
	})
}
