package stopping

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	awaitstore "github.com/lycaon/lycaon/internal/await"
	"github.com/lycaon/lycaon/internal/queue"
	"github.com/lycaon/lycaon/internal/session/chats"
	"github.com/lycaon/lycaon/internal/session/draftqueue"
	"github.com/lycaon/lycaon/internal/session/execution"
	"github.com/lycaon/lycaon/internal/session/lifecycle"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/watch"
	"github.com/lycaon/lycaon/pkg/api"
)

type stubWatchStop struct {
	fenced       [][]string
	reconciled   [][]string
	reconcileErr error
}

func (s *stubWatchStop) FenceWatches(_ context.Context, sessionIDs []string) error {
	s.fenced = append(s.fenced, slices.Clone(sessionIDs))
	return nil
}

func (s *stubWatchStop) ReconcileStoppedWatches(_ context.Context, sessionIDs []string) (int, error) {
	s.reconciled = append(s.reconciled, slices.Clone(sessionIDs))
	return len(sessionIDs), s.reconcileErr
}

func TestStopSessionTreeFencesAndReconcilesWatches(t *testing.T) {
	var nilSvc *Service
	nilSvc.SetWatchStop(&stubWatchStop{})

	db := testdbfixture.Open(t, "stopping_watch.db")
	testdbseed.InsertProjectRoot(t, db, testdbseed.DefaultProjectID, t.TempDir())
	repos := store.NewSQL(db)

	root, err := repos.Sessions.Create(t.Context(), api.CreateSessionRequest{}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create root session", err)
	testdbseed.InsertChildSession(t, db, "child-stop-1", root.ID)

	q := queue.New()
	gate := lifecycle.New(repos.Sessions)
	lifetime := execution.NewLifetime(gate)
	drafts := draftqueue.New(repos.Sessions, repos.Submissions, q, func(context.Context, string) {})
	status := execution.NewStatus(repos.Sessions, repos.Transcript)
	recovery := execution.NewRecovery(repos.Sessions, repos.Turns, nil, status, nil, nil)
	svc := New(repos.Sessions, repos.Submissions, nil, gate, lifetime, &chats.Service{}, q, drafts, recovery, status)

	ws := &stubWatchStop{}
	svc.SetWatchStop(ws)

	// Seed a running turn on root and an interrupted-with-handoff turn on child
	// so stop must clear/fence both durably.
	rootTurn, err := repos.Turns.BeginTurn(t.Context(), store.TurnStart{
		SessionID: root.ID, ProjectID: testdbseed.DefaultProjectID, Origin: store.TurnOriginUser, InputJSON: "{}",
		SubmissionIDs: []string{testdbseed.InsertPromptReceipt(t, repos.DB(), root.ID, string(store.TurnOriginUser))},
	})
	testutil.FailErr(t, "begin root running turn", err)
	childTurn, err := repos.Turns.BeginTurn(t.Context(), store.TurnStart{
		SessionID: "child-stop-1", ProjectID: testdbseed.DefaultProjectID, Origin: store.TurnOriginUser, InputJSON: "{}",
		SubmissionIDs: []string{testdbseed.InsertPromptReceipt(t, repos.DB(), "child-stop-1", string(store.TurnOriginUser))},
	})
	testutil.FailErr(t, "begin child turn", err)
	testutil.FailErr(t, "settle child handoff", repos.Turns.SettleTurnWithHandoff(t.Context(), childTurn.Turn.ID, childTurn.Attempt.ID, store.TurnStatusInterrupted, true, "", "", "paused", ""))

	// Register a stopped callback that asserts the lifecycle gate is already
	// released when notification fires.
	stoppedCalled := false
	stoppedGateBusy := true
	svc.SetStopped(func(cbCtx context.Context, notifiedRoot string) {
		if notifiedRoot == root.ID {
			stoppedCalled = true
			busy, err := gate.InProgress(cbCtx, root.ID)
			testutil.FailErr(t, "InProgress", err)
			stoppedGateBusy = busy
		}
	})

	testutil.FailErr(t, "mark root busy", repos.Sessions.SetSessionStatus(t.Context(), root.ID, api.SessionStatusBusy))
	testutil.FailErr(t, "abort session tree", svc.Abort(t.Context(), root.ID, "user stop"))

	if !stoppedCalled {
		t.Fatal("stopped callback did not fire")
	}
	if stoppedGateBusy {
		t.Fatal("lifecycle gate was still in progress when stopped callback fired")
	}
	// Late settlement of the running root turn must be fenced from setting handoff.
	testutil.FailErr(t, "late settle fenced root turn", repos.Turns.SettleTurnWithHandoff(t.Context(), rootTurn.Turn.ID, rootTurn.Attempt.ID, store.TurnStatusInterrupted, true, "", "", "paused", ""))
	rootHead, err := store.NewSQL(db).Turns.LatestTurnHeadState(t.Context(), root.ID)
	testutil.FailErr(t, "read root head state", err)
	if rootHead.ContinuationHandoff {
		t.Fatalf("root head retained continuation handoff after stop+late settle: %+v", rootHead)
	}
	childHead, err := store.NewSQL(db).Turns.LatestTurnHeadState(t.Context(), "child-stop-1")
	testutil.FailErr(t, "read child head state", err)
	if childHead.ContinuationHandoff {
		t.Fatalf("child head retained continuation handoff after stop: %+v", childHead)
	}

	if len(ws.fenced) != 2 || len(ws.reconciled) != 1 {
		t.Fatalf("watch stop calls fenced=%d reconciled=%d, want 2 and 1", len(ws.fenced), len(ws.reconciled))
	}
	if !slices.Contains(ws.reconciled[0], root.ID) || !slices.Contains(ws.reconciled[0], "child-stop-1") {
		t.Fatalf("reconciled IDs = %v, want root %q and child-stop-1", ws.reconciled[0], root.ID)
	}
	afterOK, err := repos.Sessions.Get(t.Context(), root.ID)
	testutil.FailErr(t, "get root after stop", err)
	if afterOK.Status != api.SessionStatusIdle {
		t.Fatalf("root status = %q, want idle", afterOK.Status)
	}

	wsFail := &stubWatchStop{reconcileErr: errors.New("db busy")}
	svc.SetWatchStop(wsFail)
	testutil.FailErr(t, "mark root busy again", repos.Sessions.SetSessionStatus(t.Context(), root.ID, api.SessionStatusBusy))
	if err := svc.Abort(t.Context(), root.ID, "user stop"); err == nil {
		t.Fatal("expected reconcile failure from Abort")
	}
	afterFail, err := repos.Sessions.Get(t.Context(), root.ID)
	testutil.FailErr(t, "get root after failed reconcile", err)
	if afterFail.Status != api.SessionStatusBusy {
		t.Fatalf("root status after failed reconcile = %q, want busy", afterFail.Status)
	}
}

type realWatchStopAdapter struct {
	store *watch.Store
}

func (a realWatchStopAdapter) FenceWatches(ctx context.Context, sessionIDs []string) error {
	return a.store.FenceSessions(ctx, sessionIDs)
}

func (a realWatchStopAdapter) ReconcileStoppedWatches(ctx context.Context, sessionIDs []string) (int, error) {
	summary, err := a.store.ReconcileStoppedSessions(ctx, sessionIDs...)
	return summary.CanceledCount, err
}

func TestStopSessionTreeMarksIdleWhenOtherWatchSettleFailsAndSettlesLater(t *testing.T) {
	db := testdbfixture.Open(t, "stopping_watch_settle_retry.db")
	testdbseed.InsertProjectRoot(t, db, testdbseed.DefaultProjectID, t.TempDir())
	repos := store.NewSQL(db)
	ctx := t.Context()

	root, err := repos.Sessions.Create(ctx, api.CreateSessionRequest{}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create root session", err)
	other, err := repos.Sessions.Create(ctx, api.CreateSessionRequest{}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create other session", err)

	clock := testutil.NewFakeClock(time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC))
	ws := watch.NewStore(db, clock, watch.ProjectRootAuthority(db))
	ownerID := testdbseed.OwnerID(t, db)
	sw, err := ws.Standing().Create(ctx, ownerID, watch.StandingWatchInput{
		ProjectID:  testdbseed.DefaultProjectID,
		Name:       "Other Watch",
		Prompt:     "Check other chat.",
		Target:     &watch.StandingTarget{Kind: api.StandingWatchTargetKindExistingChat, SessionID: other.ID},
		Conditions: []awaitstore.Condition{{Kind: "timer", EveryMinutes: 30}},
	})
	testutil.FailErr(t, "create standing watch", err)

	nowStr := clock.Now().UTC().Format(time.RFC3339Nano)
	_, err = db.ExecContext(ctx, `INSERT INTO watch_runs
		(run_id, watch_id, project_id, run_key, status, scheduled_for, session_id, created_at)
		VALUES ('run-other', ?, ?, 'key-other', 'running', ?, ?, ?)`,
		sw.WatchID, testdbseed.DefaultProjectID, nowStr, root.ID, nowStr)
	testutil.FailErr(t, "insert watch_run", err)

	_, err = db.ExecContext(ctx, `CREATE TRIGGER fail_settle_run_other
		BEFORE UPDATE ON watch_runs
		WHEN OLD.run_id = 'run-other' AND NEW.status = 'canceled'
		BEGIN
			SELECT RAISE(ABORT, 'injected settle failure');
		END`)
	testutil.FailErr(t, "create fail_settle_run_other trigger", err)

	q := queue.New()
	gate := lifecycle.New(repos.Sessions)
	lifetime := execution.NewLifetime(gate)
	drafts := draftqueue.New(repos.Sessions, repos.Submissions, q, func(context.Context, string) {})
	status := execution.NewStatus(repos.Sessions, repos.Transcript)
	svc := New(repos.Sessions, repos.Submissions, nil, gate, lifetime, &chats.Service{}, q, drafts, &execution.Recovery{}, status)
	svc.SetWatchStop(realWatchStopAdapter{store: ws})

	testutil.FailErr(t, "mark root busy", repos.Sessions.SetSessionStatus(ctx, root.ID, api.SessionStatusBusy))
	testutil.FailErr(t, "abort session tree with settle error", svc.Abort(ctx, root.ID, "user stop"))

	afterStop, err := repos.Sessions.Get(ctx, root.ID)
	testutil.FailErr(t, "get root after stop", err)
	if afterStop.Status != api.SessionStatusIdle {
		t.Fatalf("root status = %q, want idle even when settle failed", afterStop.Status)
	}

	_, err = db.ExecContext(ctx, `DROP TRIGGER fail_settle_run_other`)
	testutil.FailErr(t, "drop fail_settle_run_other trigger", err)
	ws.AskAgain(ctx)

	var runStatus string
	err = db.QueryRowContext(ctx, `SELECT status FROM watch_runs WHERE run_id = 'run-other'`).Scan(&runStatus)
	testutil.FailErr(t, "query run-other status", err)
	if runStatus != string(watch.RunCanceled) {
		t.Fatalf("run-other status after retry = %q, want %q", runStatus, watch.RunCanceled)
	}
}
