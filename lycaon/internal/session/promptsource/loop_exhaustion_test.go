package promptsource

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	awaitstore "github.com/lycaon/lycaon/internal/await"
	"github.com/lycaon/lycaon/internal/configlayout"
	"github.com/lycaon/lycaon/internal/coordinator"
	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/coordinator/batch"
	"github.com/lycaon/lycaon/internal/coordinator/loopwake"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/events"
	"github.com/lycaon/lycaon/internal/owedresults"
	"github.com/lycaon/lycaon/internal/promptresult"
	"github.com/lycaon/lycaon/internal/session/batchcontrol"
	"github.com/lycaon/lycaon/internal/session/execution"
	"github.com/lycaon/lycaon/internal/session/promptstate"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/session/store/storetest"
	"github.com/lycaon/lycaon/internal/session/turnclock"
	"github.com/lycaon/lycaon/internal/session/turnsettlement"
	"github.com/lycaon/lycaon/internal/session/workeroutcomes"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/usernotice"
	"github.com/lycaon/lycaon/internal/workerstate"
	"github.com/lycaon/lycaon/pkg/api"
)

type stubSettlementGate struct{}

func (stubSettlementGate) InProgress(context.Context, string) bool { return false }

func TestLoopBuildWiresProductionReadExhaustionSettlement(t *testing.T) {
	noticeCfg, err := usernotice.LoadNoticeDir(filepath.Join(configlayout.FindModuleRoot(), "config", "packs", "painted-wolf", "platform", "host", "user-notices"))
	testutil.FailErr(t, "load stock user notices", err)
	notices := usernotice.NewCatalog(noticeCfg)

	st := storetest.New(t, testdbseed.DefaultProjectID)
	sess, err := st.Sessions.Create(t.Context(), api.CreateSessionRequest{}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)
	testutil.FailErr(t, "mark session busy", st.Sessions.SetSessionStatus(t.Context(), sess.ID, api.SessionStatusBusy))

	hub := events.NewMemoryHub()
	sub, unsubscribe, err := hub.Subscribe(t.Context(), events.Subscription{
		Project: sess.ProjectID,
		Viewer:  testutil.HostOwner(),
	})
	testutil.FailErr(t, "subscribe session events", err)
	defer unsubscribe()

	status := execution.NewStatus(st.Sessions, st.Transcript)
	status.SetPublisher(&events.Publisher{Hub: hub})
	settlement := turnsettlement.New(st.Sessions, stubSettlementGate{}, &promptstate.MutexRegistry{}, status, nil, &batchcontrol.Service{})
	settlement.Clocks = turnclock.New(st.Sessions, st.Turns)
	settlement.SetRuntime(coordinator.NewRuntime(coordinator.RuntimeDeps{}))
	testutil.FailErr(t, "bind settlement notices", settlement.SetNotices(notices))

	loop := &Loop{
		SessionStore:    st.Sessions,
		TranscriptStore: st.Transcript,
		Settlement:      settlement,
	}
	deps := loop.Build()
	deps.OnReadRecoveryExhausted(t.Context(), sess.ID, errors.New("sqlite unavailable"))

	updated, err := st.Sessions.Get(t.Context(), sess.ID)
	testutil.FailErr(t, "read settled session", err)
	if updated.Status != api.SessionStatusIdle {
		t.Fatalf("session status = %s, want idle", updated.Status)
	}

	var ev api.SessionEvent
	var found bool
	for !found {
		select {
		case env := <-sub:
			if env.Topic != api.EventTopicSession {
				continue
			}
			if err := json.Unmarshal(env.Data, &ev); err != nil {
				t.Fatalf("decode session event: %v", err)
			}
			if ev.ID == sess.ID && ev.Status == api.SessionStatusIdle {
				found = true
			}
		default:
			t.Fatal("expected visible session idle event published by production handler")
		}
	}
	if ev.IdleDisposition != api.SessionIdleDispositionTurnError {
		t.Fatalf("disposition = %q, want %q", ev.IdleDisposition, api.SessionIdleDispositionTurnError)
	}
	if want, ok := notices.Render(turnsettlement.ReadFailureCode, nil); !ok || ev.LastMessage != want.Message {
		t.Fatalf("visible notice = %q, want the %s catalog copy %q", ev.LastMessage, turnsettlement.ReadFailureCode, want.Message)
	}
}

type activeTurnGate struct{ active bool }

func (g activeTurnGate) InProgress(context.Context, string) bool { return g.active }

func TestSettleBlockedDoesNotResetActiveNewerTurnToIdle(t *testing.T) {
	for _, guardMode := range []string{"prompt_mutex", "gate_in_progress", "prompt_execution_active"} {
		t.Run(guardMode, func(t *testing.T) {
			st := storetest.New(t, testdbseed.DefaultProjectID)
			sess, err := st.Sessions.Create(t.Context(), api.CreateSessionRequest{}, testdbseed.DefaultProjectID)
			testutil.FailErr(t, "create session", err)
			testutil.FailErr(t, "mark session busy", st.Sessions.SetSessionStatus(t.Context(), sess.ID, api.SessionStatusBusy))

			hub := events.NewMemoryHub()
			sub, unsubscribe, err := hub.Subscribe(t.Context(), events.Subscription{
				Project: sess.ProjectID,
				Viewer:  testutil.HostOwner(),
			})
			testutil.FailErr(t, "subscribe session events", err)
			defer unsubscribe()

			promptMu := &promptstate.MutexRegistry{}
			gate := activeTurnGate{active: guardMode == "gate_in_progress"}
			status := execution.NewStatus(st.Sessions, st.Transcript)
			status.SetPublisher(&events.Publisher{Hub: hub})
			rt := coordinator.NewRuntime(coordinator.RuntimeDeps{})
			settlement := turnsettlement.New(st.Sessions, gate, promptMu, status, nil, &batchcontrol.Service{})
			settlement.Clocks = turnclock.New(st.Sessions, st.Turns)
			settlement.SetRuntime(rt)

			if guardMode == "prompt_mutex" {
				lock := promptMu.Acquire(sess.ID)
				lock.Lock()
				defer lock.Unlock()
			}
			if guardMode == "prompt_execution_active" {
				done := rt.CoordinatorLoop().Admission.BeginPromptExecution(t.Context(), sess.ID)
				defer done()
			}

			loop := &Loop{
				SessionStore:    st.Sessions,
				TranscriptStore: st.Transcript,
				Settlement:      settlement,
			}
			deps := loop.Build()
			deps.OnReadRecoveryExhausted(t.Context(), sess.ID, errors.New("stale read exhaustion"))

			updated, err := st.Sessions.Get(t.Context(), sess.ID)
			testutil.FailErr(t, "read session", err)
			if updated.Status != api.SessionStatusBusy {
				t.Fatalf("guard=%s: late exhaustion reset active newer turn to %s, want busy", guardMode, updated.Status)
			}
			select {
			case env := <-sub:
				t.Fatalf("guard=%s: late exhaustion published unexpected idle event: %+v", guardMode, env)
			default:
			}
		})
	}
}

type flakyTurnStatusStore struct {
	execution.Turns
	failCount int32
	calls     atomic.Int32
	status    store.TurnStatus
	err       error
}

func (s *flakyTurnStatusStore) LatestTurnStatus(context.Context, string) (store.TurnStatus, error) {
	if s.failCount < 0 || s.calls.Add(1) <= s.failCount {
		return "", s.err
	}
	return s.status, nil
}

type flakyWorkflowRuns struct {
	activeErrs int32
	varsErrs   int32
	activeCall atomic.Int32
	varsCall   atomic.Int32
	run        *api.WorkflowRun
	vars       map[string]any
}

func (w *flakyWorkflowRuns) ActiveBySession(context.Context, string) (*api.WorkflowRun, error) {
	if w.activeErrs < 0 || w.activeCall.Add(1) <= w.activeErrs {
		return nil, errors.New("workflow run lookup busy")
	}
	return w.run, nil
}

func (w *flakyWorkflowRuns) GetScaffoldVars(context.Context, string) (map[string]any, error) {
	if w.varsErrs < 0 || w.varsCall.Add(1) <= w.varsErrs {
		return nil, errors.New("scaffold vars lookup busy")
	}
	return w.vars, nil
}

type noOpApprovals struct{}

func (noOpApprovals) HumanApprovalAwaiting(context.Context, string) (bool, error) { return false, nil }

type noOpObligations struct{}

func (noOpObligations) HostObligationHeld(context.Context, string) (bool, error) { return false, nil }
func (noOpObligations) HostObligationHoldKinds(context.Context, string) []string { return nil }

// recoveredOwedResult is a worker's result the session was still owed when the
// process ended.
type recoveredOwedResult struct {
	db  db.Handle
	job owedresults.Occurrence
}

func seedOwedRecoveryResult(t *testing.T, st *store.Repositories, sessionID string) recoveredOwedResult {
	t.Helper()
	_, err := st.DB().ExecContext(t.Context(), `
		INSERT INTO worker_jobs(id, project_id, parent_session_id, agent_type, status, prompt, brief, created_at)
		VALUES('job-rec-1', ?, ?, 'repo-researcher', 'complete', 'p', 'b', '2026-12-12T20:48:00Z')`,
		testdbseed.DefaultProjectID, sessionID)
	testutil.FailErr(t, "seed worker_jobs", err)
	_, err = st.DB().ExecContext(t.Context(), `
		INSERT INTO worker_results(id, worker_job_id, status, result_json, created_at)
		VALUES('res-rec-1', 'job-rec-1', 'complete', '{}', '2026-12-12T20:48:01Z')`)
	testutil.FailErr(t, "seed worker_results", err)
	result := recoveredOwedResult{db: st.DB(), job: owedresults.Occurrence{Kind: owedresults.KindWorkerResult, SourceID: "job-rec-1", Attempt: 1}}
	tx, err := st.DB().BeginTx(t.Context(), nil)
	testutil.FailErr(t, "begin owed result", err)
	testutil.FailErr(t, "open owed result", owedresults.OpenTx(t.Context(), tx, sessionID, result.job, time.Now().UTC()))
	testutil.FailErr(t, "commit owed result", tx.Commit())
	return result
}

func (r recoveredOwedResult) list(ctx context.Context, sessionID string) ([]loopwake.OwedResult, error) {
	rows, err := owedresults.Open(ctx, r.db, sessionID)
	owed := make([]loopwake.OwedResult, 0, len(rows))
	for _, row := range rows {
		owed = append(owed, loopwake.OwedResult{Wake: anchor.WorkerTaskFinished, Subject: row.SourceID, EndsWait: true, StartsTurn: row.StartsTurn})
	}
	return owed, err
}

// show closes the row as the message of the started turn does.
func (r recoveredOwedResult) show(ctx context.Context, sessionID string) error {
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	if _, err := owedresults.CloseTx(ctx, tx, sessionID, owedresults.ClosedByOpening, "message", []owedresults.Occurrence{r.job}); err != nil {
		return errors.Join(err, tx.Rollback())
	}
	return tx.Commit()
}

// recoverOwedTurns restores the waits and then asks for the turns the last
// process left owed, in the order a start does.
func recoverOwedTurns(t *testing.T, fresh *loopwake.LoopEngine, r recoveredOwedResult) {
	t.Helper()
	awaitDB := &awaitstore.Store{DB: r.db}
	fresh.Subscriptions.SetWaitStore(awaitDB)
	testutil.FailErr(t, "RecoverWaitLeases", loopwake.RecoverWaitLeases(t.Context(), fresh.Subscriptions, awaitDB))
	sessions, err := owedresults.SessionsToAsk(t.Context(), r.db)
	testutil.FailErr(t, "list sessions owed a turn", err)
	for _, sessionID := range sessions {
		fresh.Owed.Ask(t.Context(), sessionID)
	}
}

func unaccountedRecoveryReading(context.Context, *api.Session) (workeroutcomes.ParentReading, error) {
	return workeroutcomes.ParentReading{
		Known: true,
		Workers: []workeroutcomes.WorkerReading{{
			Key:               workeroutcomes.WorkerRoundKey{WorkerID: "w1", WorkerName: "reader", JobID: "job-rec-1"},
			State:             workerstate.Delivered,
			Unaccounted:       true,
			UnaccountedJobs:   []string{"job-rec-1"},
			LatestResultJobID: "job-rec-1",
		}},
	}, nil
}

func TestFreshLoopRecoveryRetriesTransientLatestTurnStatus(t *testing.T) {
	st := storetest.New(t, testdbseed.DefaultProjectID)
	sess, err := st.Sessions.Create(t.Context(), api.CreateSessionRequest{}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)
	owed := seedOwedRecoveryResult(t, st, sess.ID)

	turnStore := &flakyTurnStatusStore{
		failCount: 2,
		status:    store.TurnStatusComplete,
		err:       errors.New("transient turn table busy"),
	}
	journal := execution.NewJournal(turnStore)
	wf := &flakyWorkflowRuns{
		run:  &api.WorkflowRun{ID: "run-1", Status: api.WorkflowRunStatusRunning, CurrentPhase: "work"},
		vars: map[string]any{},
	}
	fresh := loopwake.NewLoopEngine()
	var prompts atomic.Int32
	fresh.SetDeps(loopwake.LoopDeps{
		GetSession:           st.Sessions.Get,
		Limits:               func(context.Context, *api.Session) settings.SessionLimits { return settings.DefaultSessionLimits() },
		IsCoordinatorSession: func(context.Context, *api.Session) bool { return true },
		ParentWorkerReading:  unaccountedRecoveryReading,
		WorkflowSource:       &loopwake.WorkflowDomains{Runs: wf, Approvals: noOpApprovals{}, Obligations: noOpObligations{}},
		RunPrompt: func(ctx context.Context, in loopwake.HostWakeActionableInput) (*promptresult.Result, error) {
			prompts.Add(1)
			return &promptresult.Result{}, owed.show(ctx, in.SessionID)
		},
		LoopWakeSignalDeps: loopwake.LoopWakeSignalDeps{
			OwedResults:           owed.list,
			HostTurnBlocked:       journal.HostTurnBlocked,
			HostTurnBlockedStatus: journal.HostTurnBlockedStatus,
		},
	})

	recoverOwedTurns(t, fresh, owed)
	testutil.WaitFor(t, "recovered LatestTurnStatus wakes coordinator once", func() bool {
		return prompts.Load() == 1
	})
}

func TestFreshLoopRecoveryRetriesTransientBatchLookupThenRefusesClosed(t *testing.T) {
	st := storetest.New(t, testdbseed.DefaultProjectID)
	sess, err := st.Sessions.Create(t.Context(), api.CreateSessionRequest{}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)
	owed := seedOwedRecoveryResult(t, st, sess.ID)

	turnStore := &flakyTurnStatusStore{failCount: 0, status: store.TurnStatusComplete}
	journal := execution.NewJournal(turnStore)
	wf := &flakyWorkflowRuns{
		varsErrs: 2,
		run:      &api.WorkflowRun{ID: "run-1", Status: api.WorkflowRunStatusRunning, CurrentPhase: "work"},
		vars:     map[string]any{"coordinator_batch": map[string]any{"phase": string(batch.PhaseClosed), "seq": 3}},
	}
	fresh := loopwake.NewLoopEngine()
	var prompts atomic.Int32
	fresh.SetDeps(loopwake.LoopDeps{
		GetSession:           st.Sessions.Get,
		Limits:               func(context.Context, *api.Session) settings.SessionLimits { return settings.DefaultSessionLimits() },
		IsCoordinatorSession: func(context.Context, *api.Session) bool { return true },
		ParentWorkerReading:  unaccountedRecoveryReading,
		WorkflowSource:       &loopwake.WorkflowDomains{Runs: wf, Approvals: noOpApprovals{}, Obligations: noOpObligations{}},
		RunPrompt: func(ctx context.Context, in loopwake.HostWakeActionableInput) (*promptresult.Result, error) {
			prompts.Add(1)
			return &promptresult.Result{}, owed.show(ctx, in.SessionID)
		},
		LoopWakeSignalDeps: loopwake.LoopWakeSignalDeps{
			OwedResults:           owed.list,
			HostTurnBlocked:       journal.HostTurnBlocked,
			HostTurnBlockedStatus: journal.HostTurnBlockedStatus,
		},
	})

	recoverOwedTurns(t, fresh, owed)
	testutil.WaitFor(t, "retry re-reads closed batch", func() bool {
		return wf.varsCall.Load() >= 3
	})
	fresh.Turns.WaitForAsyncTurns(t.Context())
	if prompts.Load() != 0 {
		t.Fatalf("closed batch after transient lookup error reopened turn (%d prompts)", prompts.Load())
	}
}

func TestFreshLoopRecoveryExhaustsPersistentLatestTurnStatusIntoSettleBlocked(t *testing.T) {
	st := storetest.New(t, testdbseed.DefaultProjectID)
	sess, err := st.Sessions.Create(t.Context(), api.CreateSessionRequest{}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)
	testutil.FailErr(t, "mark session busy", st.Sessions.SetSessionStatus(t.Context(), sess.ID, api.SessionStatusBusy))
	owed := seedOwedRecoveryResult(t, st, sess.ID)

	hub := events.NewMemoryHub()
	sub, unsubscribe, err := hub.Subscribe(t.Context(), events.Subscription{
		Project: sess.ProjectID,
		Viewer:  testutil.HostOwner(),
	})
	testutil.FailErr(t, "subscribe session events", err)
	defer unsubscribe()

	status := execution.NewStatus(st.Sessions, st.Transcript)
	status.SetPublisher(&events.Publisher{Hub: hub})
	settlement := turnsettlement.New(st.Sessions, stubSettlementGate{}, &promptstate.MutexRegistry{}, status, nil, &batchcontrol.Service{})
	settlement.Clocks = turnclock.New(st.Sessions, st.Turns)
	settlement.SetRuntime(coordinator.NewRuntime(coordinator.RuntimeDeps{}))

	turnStore := &flakyTurnStatusStore{failCount: -1, err: errors.New("persistent turn db failure")}
	journal := execution.NewJournal(turnStore)
	prodDeps := (&Loop{
		SessionStore:    st.Sessions,
		TranscriptStore: st.Transcript,
		Settlement:      settlement,
		Turns:           journal,
	}).Build()

	fresh := loopwake.NewLoopEngine()
	var prompts atomic.Int32
	fresh.SetDeps(loopwake.LoopDeps{
		GetSession:           st.Sessions.Get,
		Limits:               func(context.Context, *api.Session) settings.SessionLimits { return settings.DefaultSessionLimits() },
		IsCoordinatorSession: func(context.Context, *api.Session) bool { return true },
		ParentWorkerReading:  unaccountedRecoveryReading,
		RunPrompt: func(ctx context.Context, in loopwake.HostWakeActionableInput) (*promptresult.Result, error) {
			prompts.Add(1)
			return &promptresult.Result{}, owed.show(ctx, in.SessionID)
		},
		LoopWakeSignalDeps: loopwake.LoopWakeSignalDeps{
			OwedResults:             owed.list,
			HostTurnBlocked:         prodDeps.HostTurnBlocked,
			HostTurnBlockedStatus:   prodDeps.HostTurnBlockedStatus,
			OnReadRecoveryExhausted: prodDeps.OnReadRecoveryExhausted,
		},
	})

	recoverOwedTurns(t, fresh, owed)
	testutil.WaitFor(t, "persistent failure settles session idle via production OnReadRecoveryExhausted", func() bool {
		updated, getErr := st.Sessions.Get(t.Context(), sess.ID)
		return getErr == nil && updated.Status == api.SessionStatusIdle
	})
	if prompts.Load() != 0 {
		t.Fatalf("prompts = %d on persistent LatestTurnStatus error, want 0", prompts.Load())
	}
	var ev api.SessionEvent
	select {
	case env := <-sub:
		testutil.FailErr(t, "decode session event", json.Unmarshal(env.Data, &ev))
		if ev.IdleDisposition != api.SessionIdleDispositionTurnError {
			t.Fatalf("disposition = %q, want turn_error", ev.IdleDisposition)
		}
	case <-time.After(time.Second):
		t.Fatal("expected visible idle event from production OnReadRecoveryExhausted")
	}
}
