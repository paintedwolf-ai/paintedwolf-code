package watch

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	awaitstore "github.com/lycaon/lycaon/internal/await"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/watchkind"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestEvaluateLevelConditionReturnsErrorOnCursorRearmFailure(t *testing.T) {
	t.Parallel()
	store, _, database, owner := openTestWatchStore(t)
	ctx := t.Context()

	rec, err := store.Register(ctx, RegisterRequest{
		Owner:      owner,
		Delivery:   DeliveryCollect,
		Conditions: []awaitstore.Condition{{Kind: "all_workers_idle"}},
	})
	testutil.FailErr(t, "Register", err)

	reg := Registration{
		WatchID: rec.WatchID,
		Cursors: map[string]string{
			levelArmedCursorKey("all_workers_idle", 0): "false",
		},
	}

	// Close the DB so updateWatchCursor fails during re-arming.
	testutil.FailErr(t, "Close DB", database.Close())

	_, err = evaluateLevelCondition(store, ctx, reg, 0, "all_workers_idle", false)
	if err == nil {
		t.Fatal("evaluateLevelCondition returned nil error when cursor re-arm write failed; want error")
	}
}

func TestCancelPreservesLeaseWakeAcrossStopCheckFailureAndSuppressesWhenStopped(t *testing.T) {
	t.Parallel()
	store, clock, database, owner := openTestWatchStore(t)
	ctx := t.Context()

	rec, err := store.Register(ctx, RegisterRequest{
		Owner:      owner,
		Delivery:   DeliveryCollect,
		Conditions: []awaitstore.Condition{{Kind: ConditionProcessDone, Handles: []string{"cmd-cancel-wake"}}},
	})
	testutil.FailErr(t, "Register", err)

	var woke []string
	store.SetLeaseWakeHandler(func(_ context.Context, lease awaitstore.Lease, _ awaitstore.Condition) {
		woke = append(woke, lease.ID)
	})

	parked, err := store.SelectOrPark(ctx, SelectRequest{
		Owner:     owner,
		Handles:   []string{rec.Handle},
		AllowPark: true,
		ParkLease: awaitstore.Lease{
			SessionID: owner.SessionID, ProjectID: owner.ProjectID,
			ToolCallID: "wait-cancel-1", ProfileID: "implement",
			Deadline:   clock.Now().Add(60 * time.Second),
			Conditions: []awaitstore.Condition{rec.WaitCondition},
			Reason:     "wait for cmd-cancel-wake",
		},
	})
	testutil.FailErr(t, "SelectOrPark", err)
	if !parked.Parked || parked.Lease.ID == "" {
		t.Fatalf("expected parked lease, got %+v", parked)
	}

	// Break watch_session_state temporarily so the stop check fails before commit.
	_, err = database.ExecContext(ctx, `ALTER TABLE watch_session_state RENAME TO watch_session_state_bak`)
	testutil.FailErr(t, "rename watch_session_state", err)

	if _, err := store.Cancel(ctx, owner, rec.Handle); err == nil {
		t.Fatal("Cancel returned nil error while watch_session_state was unavailable; want error")
	}
	if len(woke) != 0 {
		t.Fatalf("Cancel woke %d leases while stop check failed; want 0", len(woke))
	}

	// Restore watch_session_state: retry must commit and wake the waiting lease.
	_, err = database.ExecContext(ctx, `ALTER TABLE watch_session_state_bak RENAME TO watch_session_state`)
	testutil.FailErr(t, "restore watch_session_state", err)

	receipt, err := store.Cancel(ctx, owner, rec.Handle)
	testutil.FailErr(t, "Cancel after recovery", err)
	if receipt.Outcome != OutcomeCanceled {
		t.Fatalf("Cancel receipt outcome = %q, want %q", receipt.Outcome, OutcomeCanceled)
	}
	if len(woke) != 1 || woke[0] != parked.Lease.ID {
		t.Fatalf("Cancel woke %v after recovery, want [%s]", woke, parked.Lease.ID)
	}

	// A stopped session must commit the cancel receipt without waking its waiting lease.
	stoppedOwner := Owner{Kind: OwnerSession, ProjectID: owner.ProjectID, SessionID: "session-2"}
	stoppedRec, err := store.Register(ctx, RegisterRequest{
		Owner:      stoppedOwner,
		Delivery:   DeliveryCollect,
		Conditions: []awaitstore.Condition{{Kind: ConditionProcessDone, Handles: []string{"cmd-cancel-stopped"}}},
	})
	testutil.FailErr(t, "Register stopped session", err)

	stoppedParked, err := store.SelectOrPark(ctx, SelectRequest{
		Owner:     stoppedOwner,
		Handles:   []string{stoppedRec.Handle},
		AllowPark: true,
		ParkLease: awaitstore.Lease{
			SessionID: stoppedOwner.SessionID, ProjectID: stoppedOwner.ProjectID,
			ToolCallID: "wait-cancel-stopped", ProfileID: "implement",
			Deadline:   clock.Now().Add(60 * time.Second),
			Conditions: []awaitstore.Condition{stoppedRec.WaitCondition},
			Reason:     "wait for cmd-cancel-stopped",
		},
	})
	testutil.FailErr(t, "SelectOrPark stopped session", err)
	if !stoppedParked.Parked {
		t.Fatalf("expected stopped session lease to park, got %+v", stoppedParked)
	}

	testutil.FailErr(t, "FenceSessions", store.FenceSessions(ctx, []string{stoppedOwner.SessionID}))
	woke = nil
	stoppedReceipt, err := store.Cancel(ctx, stoppedOwner, stoppedRec.Handle)
	testutil.FailErr(t, "Cancel on stopped session", err)
	if stoppedReceipt.Outcome != OutcomeCanceled {
		t.Fatalf("stopped session Cancel outcome = %q, want %q", stoppedReceipt.Outcome, OutcomeCanceled)
	}
	if len(woke) != 0 {
		t.Fatalf("stopped session Cancel woke %v; want no wake", woke)
	}
}

func TestRetireOwnerPreservesLeaseWakeAcrossStopCheckFailureAndSuppressesWhenStopped(t *testing.T) {
	t.Parallel()
	store, clock, database, owner := openTestWatchStore(t)
	ctx := t.Context()

	rec, err := store.Register(ctx, RegisterRequest{
		Owner:      owner,
		Delivery:   DeliveryCollect,
		Conditions: []awaitstore.Condition{{Kind: ConditionProcessDone, Handles: []string{"cmd-retire-wake"}}},
	})
	testutil.FailErr(t, "Register", err)

	var woke []string
	store.SetLeaseWakeHandler(func(_ context.Context, lease awaitstore.Lease, _ awaitstore.Condition) {
		woke = append(woke, lease.ID)
	})

	parked, err := store.SelectOrPark(ctx, SelectRequest{
		Owner:     owner,
		Handles:   []string{rec.Handle},
		AllowPark: true,
		ParkLease: awaitstore.Lease{
			SessionID: owner.SessionID, ProjectID: owner.ProjectID,
			ToolCallID: "wait-retire-1", ProfileID: "implement",
			Deadline:   clock.Now().Add(60 * time.Second),
			Conditions: []awaitstore.Condition{rec.WaitCondition},
			Reason:     "wait for cmd-retire-wake",
		},
	})
	testutil.FailErr(t, "SelectOrPark", err)
	if !parked.Parked || parked.Lease.ID == "" {
		t.Fatalf("expected parked lease, got %+v", parked)
	}

	_, err = database.ExecContext(ctx, `ALTER TABLE watch_session_state RENAME TO watch_session_state_bak`)
	testutil.FailErr(t, "rename watch_session_state", err)

	if err := store.RetireOwner(ctx, owner); err == nil {
		t.Fatal("RetireOwner returned nil error while watch_session_state was unavailable; want error")
	}
	if len(woke) != 0 {
		t.Fatalf("RetireOwner woke %d leases while stop check failed; want 0", len(woke))
	}

	_, err = database.ExecContext(ctx, `ALTER TABLE watch_session_state_bak RENAME TO watch_session_state`)
	testutil.FailErr(t, "restore watch_session_state", err)

	testutil.FailErr(t, "RetireOwner after recovery", store.RetireOwner(ctx, owner))
	if len(woke) != 1 || woke[0] != parked.Lease.ID {
		t.Fatalf("RetireOwner woke %v after recovery, want [%s]", woke, parked.Lease.ID)
	}

	// Stopped session must not be woken on RetireOwner.
	stoppedOwner := Owner{Kind: OwnerSession, ProjectID: owner.ProjectID, SessionID: "session-2"}
	stoppedRec, err := store.Register(ctx, RegisterRequest{
		Owner:      stoppedOwner,
		Delivery:   DeliveryCollect,
		Conditions: []awaitstore.Condition{{Kind: ConditionProcessDone, Handles: []string{"cmd-retire-stopped"}}},
	})
	testutil.FailErr(t, "Register stopped session", err)

	stoppedParked, err := store.SelectOrPark(ctx, SelectRequest{
		Owner:     stoppedOwner,
		Handles:   []string{stoppedRec.Handle},
		AllowPark: true,
		ParkLease: awaitstore.Lease{
			SessionID: stoppedOwner.SessionID, ProjectID: stoppedOwner.ProjectID,
			ToolCallID: "wait-retire-stopped", ProfileID: "implement",
			Deadline:   clock.Now().Add(60 * time.Second),
			Conditions: []awaitstore.Condition{stoppedRec.WaitCondition},
			Reason:     "wait for cmd-retire-stopped",
		},
	})
	testutil.FailErr(t, "SelectOrPark stopped session", err)
	if !stoppedParked.Parked {
		t.Fatalf("expected stopped session lease to park, got %+v", stoppedParked)
	}

	testutil.FailErr(t, "FenceSessions", store.FenceSessions(ctx, []string{stoppedOwner.SessionID}))
	woke = nil
	testutil.FailErr(t, "RetireOwner on stopped session", store.RetireOwner(ctx, stoppedOwner))
	if len(woke) != 0 {
		t.Fatalf("stopped session RetireOwner woke %v; want no wake", woke)
	}
}

func TestRecoverContinuesOtherSessionsAndLiveWatchesWhenSettleFails(t *testing.T) {
	t.Parallel()
	store, clock, database, activeOwner := openTestWatchStore(t)
	ctx := t.Context()

	testdbseed.InsertSession(t, database, "stopped-a", activeOwner.ProjectID)
	testdbseed.InsertSession(t, database, "stopped-b", activeOwner.ProjectID)
	stoppedOwnerA := Owner{Kind: OwnerSession, ProjectID: activeOwner.ProjectID, SessionID: "stopped-a"}
	stoppedOwnerB := Owner{Kind: OwnerSession, ProjectID: activeOwner.ProjectID, SessionID: "stopped-b"}

	activeRec, err := store.Register(ctx, RegisterRequest{
		Owner:      activeOwner,
		Delivery:   DeliveryCollect,
		Conditions: []awaitstore.Condition{{Kind: ConditionProcessDone, Handles: []string{"cmd-active"}}},
	})
	testutil.FailErr(t, "Register active watch", err)

	stoppedRecA, err := store.Register(ctx, RegisterRequest{
		Owner:      stoppedOwnerA,
		Delivery:   DeliveryCollect,
		Conditions: []awaitstore.Condition{{Kind: ConditionProcessDone, Handles: []string{"cmd-stopped-a"}}},
	})
	testutil.FailErr(t, "Register stopped-a watch", err)

	stoppedRecB, err := store.Register(ctx, RegisterRequest{
		Owner:      stoppedOwnerB,
		Delivery:   DeliveryCollect,
		Conditions: []awaitstore.Condition{{Kind: ConditionProcessDone, Handles: []string{"cmd-stopped-b"}}},
	})
	testutil.FailErr(t, "Register stopped-b watch", err)

	ownerID := testdbseed.OwnerID(t, database)
	swA, err := store.Standing().Create(ctx, ownerID, StandingWatchInput{
		ProjectID:  activeOwner.ProjectID,
		Name:       "Standing A",
		Prompt:     "Check A.",
		Target:     &StandingTarget{Kind: api.StandingWatchTargetKindExistingChat, SessionID: "stopped-a"},
		Conditions: []awaitstore.Condition{{Kind: "timer", EveryMinutes: 30}},
	})
	testutil.FailErr(t, "Create standing watch A", err)
	swB, err := store.Standing().Create(ctx, ownerID, StandingWatchInput{
		ProjectID:  activeOwner.ProjectID,
		Name:       "Standing B",
		Prompt:     "Check B.",
		Target:     &StandingTarget{Kind: api.StandingWatchTargetKindExistingChat, SessionID: "stopped-b"},
		Conditions: []awaitstore.Condition{{Kind: "timer", EveryMinutes: 30}},
	})
	testutil.FailErr(t, "Create standing watch B", err)

	nowStr := clock.Now().UTC().Format(time.RFC3339Nano)
	_, err = database.ExecContext(ctx, `INSERT INTO watch_runs
		(run_id, watch_id, project_id, run_key, status, scheduled_for, session_id, created_at)
		VALUES
		('run-a', ?, ?, 'key-a', 'running', ?, 'stopped-a', ?),
		('run-b', ?, ?, 'key-b', 'running', ?, 'stopped-b', ?)`,
		swA.WatchID, activeOwner.ProjectID, nowStr, nowStr,
		swB.WatchID, activeOwner.ProjectID, nowStr, nowStr)
	testutil.FailErr(t, "insert watch_runs", err)

	// Inject a settle failure for stopped-a's cancel transition only.
	_, err = database.ExecContext(ctx, `CREATE TRIGGER fail_settle_run_a
		BEFORE UPDATE ON watch_runs
		WHEN OLD.run_id = 'run-a' AND NEW.status = 'canceled'
		BEGIN
			SELECT RAISE(ABORT, 'injected settle failure');
		END`)
	testutil.FailErr(t, "create trigger fail_settle_run_a", err)

	testutil.FailErr(t, "FenceSessions", store.FenceSessions(ctx, []string{"stopped-a", "stopped-b"}))

	// Recover must not abort when stopped-a cannot settle: stopped-b must settle
	// and activeOwner's live watch must be recovered into the deadline heap.
	testutil.FailErr(t, "Recover", store.Recover(ctx))

	var runBStatus string
	err = database.QueryRowContext(ctx, `SELECT status FROM watch_runs WHERE run_id = 'run-b'`).Scan(&runBStatus)
	testutil.FailErr(t, "query run-b status", err)
	if runBStatus != string(RunCanceled) {
		t.Fatalf("run-b status = %q, want %q", runBStatus, RunCanceled)
	}

	viewA, err := store.Inspect(ctx, stoppedOwnerA, stoppedRecA.Handle)
	testutil.FailErr(t, "Inspect stopped-a", err)
	if viewA.State != StateTerminal {
		t.Fatalf("stopped-a watch state = %q, want %q", viewA.State, StateTerminal)
	}
	viewB, err := store.Inspect(ctx, stoppedOwnerB, stoppedRecB.Handle)
	testutil.FailErr(t, "Inspect stopped-b", err)
	if viewB.State != StateTerminal {
		t.Fatalf("stopped-b watch state = %q, want %q", viewB.State, StateTerminal)
	}
	activeView, err := store.Inspect(ctx, activeOwner, activeRec.Handle)
	testutil.FailErr(t, "Inspect active", err)
	if activeView.State != StateLive {
		t.Fatalf("active watch state = %q, want %q", activeView.State, StateLive)
	}
	if store.heap.byKey[DeadlineKey{KindWatchExpiry, activeRec.WatchID}] == nil {
		t.Fatalf("active watch %s missing from deadline heap after Recover", activeRec.WatchID)
	}
}

func TestReconcileStoppedSessionsReturnsSettleErrorAndFinishesOtherSession(t *testing.T) {
	t.Parallel()
	store, clock, database, activeOwner := openTestWatchStore(t)
	ctx := t.Context()

	testdbseed.InsertSession(t, database, "stopped-a", activeOwner.ProjectID)
	testdbseed.InsertSession(t, database, "stopped-b", activeOwner.ProjectID)
	stoppedOwnerA := Owner{Kind: OwnerSession, ProjectID: activeOwner.ProjectID, SessionID: "stopped-a"}
	stoppedOwnerB := Owner{Kind: OwnerSession, ProjectID: activeOwner.ProjectID, SessionID: "stopped-b"}

	stoppedRecA, err := store.Register(ctx, RegisterRequest{
		Owner:      stoppedOwnerA,
		Delivery:   DeliveryCollect,
		Conditions: []awaitstore.Condition{{Kind: ConditionProcessDone, Handles: []string{"cmd-stopped-a"}}},
	})
	testutil.FailErr(t, "Register stopped-a watch", err)

	stoppedRecB, err := store.Register(ctx, RegisterRequest{
		Owner:      stoppedOwnerB,
		Delivery:   DeliveryCollect,
		Conditions: []awaitstore.Condition{{Kind: ConditionProcessDone, Handles: []string{"cmd-stopped-b"}}},
	})
	testutil.FailErr(t, "Register stopped-b watch", err)

	ownerID := testdbseed.OwnerID(t, database)
	swA, err := store.Standing().Create(ctx, ownerID, StandingWatchInput{
		ProjectID:  activeOwner.ProjectID,
		Name:       "Standing A",
		Prompt:     "Check A.",
		Target:     &StandingTarget{Kind: api.StandingWatchTargetKindExistingChat, SessionID: "stopped-a"},
		Conditions: []awaitstore.Condition{{Kind: "timer", EveryMinutes: 30}},
	})
	testutil.FailErr(t, "Create standing watch A", err)
	swB, err := store.Standing().Create(ctx, ownerID, StandingWatchInput{
		ProjectID:  activeOwner.ProjectID,
		Name:       "Standing B",
		Prompt:     "Check B.",
		Target:     &StandingTarget{Kind: api.StandingWatchTargetKindExistingChat, SessionID: "stopped-b"},
		Conditions: []awaitstore.Condition{{Kind: "timer", EveryMinutes: 30}},
	})
	testutil.FailErr(t, "Create standing watch B", err)

	nowStr := clock.Now().UTC().Format(time.RFC3339Nano)
	_, err = database.ExecContext(ctx, `INSERT INTO watch_runs
		(run_id, watch_id, project_id, run_key, status, scheduled_for, session_id, created_at)
		VALUES
		('run-a', ?, ?, 'key-a', 'running', ?, 'stopped-a', ?),
		('run-b', ?, ?, 'key-b', 'running', ?, 'stopped-b', ?)`,
		swA.WatchID, activeOwner.ProjectID, nowStr, nowStr,
		swB.WatchID, activeOwner.ProjectID, nowStr, nowStr)
	testutil.FailErr(t, "insert watch_runs", err)

	_, err = database.ExecContext(ctx, `CREATE TRIGGER fail_settle_run_a
		BEFORE UPDATE ON watch_runs
		WHEN OLD.run_id = 'run-a' AND NEW.status = 'canceled'
		BEGIN
			SELECT RAISE(ABORT, 'injected settle failure');
		END`)
	testutil.FailErr(t, "create trigger fail_settle_run_a", err)

	testutil.FailErr(t, "FenceSessions", store.FenceSessions(ctx, []string{"stopped-a", "stopped-b"}))

	summary, err := store.ReconcileStoppedSessions(ctx, "stopped-a", "stopped-b")
	testutil.FailErr(t, "ReconcileStoppedSessions after commit with settle error", err)
	if summary.CanceledCount != 2 {
		t.Fatalf("ReconcileStoppedSessions CanceledCount = %d, want 2", summary.CanceledCount)
	}

	var runBStatus string
	err = database.QueryRowContext(ctx, `SELECT status FROM watch_runs WHERE run_id = 'run-b'`).Scan(&runBStatus)
	testutil.FailErr(t, "query run-b status", err)
	if runBStatus != string(RunCanceled) {
		t.Fatalf("run-b status = %q, want %q", runBStatus, RunCanceled)
	}

	viewA, err := store.Inspect(ctx, stoppedOwnerA, stoppedRecA.Handle)
	testutil.FailErr(t, "Inspect stopped-a", err)
	if viewA.State != StateTerminal {
		t.Fatalf("stopped-a watch state = %q, want %q", viewA.State, StateTerminal)
	}
	viewB, err := store.Inspect(ctx, stoppedOwnerB, stoppedRecB.Handle)
	testutil.FailErr(t, "Inspect stopped-b", err)
	if viewB.State != StateTerminal {
		t.Fatalf("stopped-b watch state = %q, want %q", viewB.State, StateTerminal)
	}

	// Once the settle fault clears, advancing due deadlines settles run-a.
	_, err = database.ExecContext(ctx, `DROP TRIGGER fail_settle_run_a`)
	testutil.FailErr(t, "drop trigger fail_settle_run_a", err)
	clock.Advance(2 * time.Second)
	testutil.FailErr(t, "AdvanceDue settle retry", store.AdvanceDue(ctx))
	var runAStatus string
	err = database.QueryRowContext(ctx, `SELECT status FROM watch_runs WHERE run_id = 'run-a'`).Scan(&runAStatus)
	testutil.FailErr(t, "query run-a status after retry", err)
	if runAStatus != string(RunCanceled) {
		t.Fatalf("run-a status after retry = %q, want %q", runAStatus, RunCanceled)
	}
}

func TestRecordWorkerEventDeliversToSecondWatchWhenFirstFails(t *testing.T) {
	t.Parallel()
	store, _, database, owner := openTestWatchStore(t)
	ctx := t.Context()

	first, err := store.Register(ctx, RegisterRequest{
		Owner:      owner,
		Delivery:   DeliveryCollect,
		Repeat:     true,
		Conditions: []awaitstore.Condition{{Kind: "overlay_promote_pending"}},
	})
	testutil.FailErr(t, "Register first watch", err)
	second, err := store.Register(ctx, RegisterRequest{
		Owner:      owner,
		Delivery:   DeliveryCollect,
		Conditions: []awaitstore.Condition{{Kind: "next_worker_done", Handles: []string{"worker-2"}}},
	})
	testutil.FailErr(t, "Register second watch", err)

	// Fire episode 1 on the first watch so it becomes disarmed and needs a cursor
	// write on the next unsatisfied event.
	claimed, err := store.RecordWorkerEvent(ctx, owner.SessionID, WorkerWatchEvent{
		Kind:                  watchkind.WorkerEventState,
		OverlayPromotePending: true,
	})
	testutil.FailErr(t, "arm first watch episode", err)
	if !claimed {
		t.Fatal("first watch did not claim initial overlay_promote_pending event")
	}

	// Inject a write failure on the first watch's cursor re-arm only.
	_, err = database.ExecContext(ctx, `CREATE TRIGGER fail_first_watch_cursor
		BEFORE UPDATE ON watch_registrations
		WHEN OLD.watch_id = '`+first.WatchID+`'
		BEGIN
			SELECT RAISE(ABORT, 'injected first watch cursor failure');
		END`)
	testutil.FailErr(t, "create trigger fail_first_watch_cursor", err)

	claimed, err = store.RecordWorkerEvent(ctx, owner.SessionID, WorkerWatchEvent{
		Kind:                  watchkind.WorkerEventTerminal,
		WorkerHandle:          "worker-2",
		JobID:                 "job-2",
		Outcome:               string(awaitstore.OutcomeSatisfied),
		Status:                "complete",
		Summary:               "done",
		OccurrenceID:          "worker_terminal:job-2",
		OverlayPromotePending: false,
	})
	if err == nil {
		t.Fatal("RecordWorkerEvent returned nil error when first watch failed; want joined error")
	}
	if !claimed {
		t.Fatal("RecordWorkerEvent claimed = false when second watch should have matched")
	}
	viewSecond, err := store.Inspect(ctx, owner, second.Handle)
	testutil.FailErr(t, "Inspect second watch", err)
	if viewSecond.LatestMatch == nil {
		t.Fatal("second watch missed worker event because first watch failed")
	}
}

func TestStopLateSettleRetryLeavesNewRunAlone(t *testing.T) {
	t.Parallel()
	store, clock, database, activeOwner := openTestWatchStore(t)
	ctx := t.Context()

	testdbseed.InsertSession(t, database, "stopped-chat", activeOwner.ProjectID)
	ownerID := testdbseed.OwnerID(t, database)
	sw, err := store.Standing().Create(ctx, ownerID, StandingWatchInput{
		ProjectID:  activeOwner.ProjectID,
		Name:       "Standing Chat",
		Prompt:     "Check chat.",
		Target:     &StandingTarget{Kind: api.StandingWatchTargetKindExistingChat, SessionID: "stopped-chat"},
		Conditions: []awaitstore.Condition{{Kind: "timer", EveryMinutes: 30}},
	})
	testutil.FailErr(t, "Create standing watch", err)

	nowStr := clock.Now().UTC().Format(time.RFC3339Nano)
	_, err = database.ExecContext(ctx, `INSERT INTO watch_runs
		(run_id, watch_id, project_id, run_key, status, scheduled_for, session_id, created_at)
		VALUES ('run-1', ?, ?, 'key-1', 'running', ?, 'stopped-chat', ?)`,
		sw.WatchID, activeOwner.ProjectID, nowStr, nowStr)
	testutil.FailErr(t, "insert run-1", err)

	_, err = database.ExecContext(ctx, `CREATE TRIGGER fail_settle_run_1
		BEFORE UPDATE ON watch_runs
		WHEN OLD.run_id = 'run-1' AND NEW.status = 'canceled'
		BEGIN
			SELECT RAISE(ABORT, 'injected settle failure');
		END`)
	testutil.FailErr(t, "create trigger fail_settle_run_1", err)

	testutil.FailErr(t, "FenceSessions", store.FenceSessions(ctx, []string{"stopped-chat"}))
	_, err = store.ReconcileStoppedSessions(ctx, "stopped-chat")
	testutil.FailErr(t, "ReconcileStoppedSessions", err)

	// Person sends a new message (clears stop fence), run-1 finishes, and a new run-2 starts.
	testutil.FailErr(t, "ClearSessionStopFence", store.ClearSessionStopFence(ctx, "stopped-chat"))
	_, err = database.ExecContext(ctx, `UPDATE watch_runs SET status = 'completed' WHERE run_id = 'run-1'`)
	testutil.FailErr(t, "complete run-1", err)
	laterStr := clock.Now().Add(time.Second).UTC().Format(time.RFC3339Nano)
	_, err = database.ExecContext(ctx, `INSERT INTO watch_runs
		(run_id, watch_id, project_id, run_key, status, scheduled_for, session_id, created_at)
		VALUES ('run-2', ?, ?, 'key-2', 'running', ?, 'stopped-chat', ?)`,
		sw.WatchID, activeOwner.ProjectID, laterStr, laterStr)
	testutil.FailErr(t, "insert run-2", err)

	_, err = database.ExecContext(ctx, `DROP TRIGGER fail_settle_run_1`)
	testutil.FailErr(t, "drop trigger fail_settle_run_1", err)
	clock.Advance(2 * time.Second)
	testutil.FailErr(t, "AdvanceDue settle retry", store.AdvanceDue(ctx))

	var run2Status string
	err = database.QueryRowContext(ctx, `SELECT status FROM watch_runs WHERE run_id = 'run-2'`).Scan(&run2Status)
	testutil.FailErr(t, "query run-2 status", err)
	if run2Status != string(RunRunning) {
		t.Fatalf("run-2 status = %q, want %q (late settle retry must not cancel a new run)", run2Status, RunRunning)
	}
}

func TestDeliverOrRetryPreservesNewerEntryAndRetriesOnDispatchDeferred(t *testing.T) {
	t.Parallel()
	store, clock, _, _ := openTestWatchStore(t)
	ctx := t.Context()

	// 1. A *dispatchDeferred returned from a KindEventRetry step must reschedule the step.
	attempts := 0
	store.Deliveries().RunOrRetry(ctx, "deferred-step", func(context.Context) error {
		attempts++
		if attempts <= 2 {
			return &dispatchDeferred{error: context.DeadlineExceeded}
		}
		return nil
	})
	if attempts != 1 {
		t.Fatalf("initial attempts = %d, want 1", attempts)
	}
	clock.Advance(2 * time.Second)
	_ = store.AdvanceDue(ctx)
	if attempts != 2 {
		t.Fatalf("after first retry attempts = %d, want 2", attempts)
	}
	clock.Advance(5 * time.Second)
	testutil.FailErr(t, "second retry should succeed", store.AdvanceDue(ctx))
	if attempts != 3 {
		t.Fatalf("after second retry attempts = %d, want 3 (dispatchDeferred must not end retry)", attempts)
	}

	// 2. A newer failed entry installed while an older retry is running must not be wiped on older success.
	newerRan := false
	olderRunning := false
	store.Deliveries().RunOrRetry(ctx, "same-key", func(retryCtx context.Context) error {
		if !olderRunning {
			olderRunning = true
			return context.DeadlineExceeded
		}
		// While older retry is running, a newer failed delivery arrives under the same key.
		store.Deliveries().RunOrRetry(retryCtx, "same-key", func(context.Context) error {
			if !newerRan {
				newerRan = true
				return context.DeadlineExceeded
			}
			return nil
		})
		return nil
	})
	clock.Advance(2 * time.Second)
	testutil.FailErr(t, "older retry succeeds while newer fails", store.AdvanceDue(ctx))
	if !newerRan {
		t.Fatal("newer delivery did not run")
	}
	if store.heap.byKey[DeadlineKey{Kind: KindEventRetry, ID: "same-key"}] == nil {
		t.Fatal("newer failed entry was wiped from deadline heap when older retry succeeded")
	}
}

func TestRecordWorkerNoticeRetriesUntilRecordedOrExpired(t *testing.T) {
	t.Parallel()
	store, clock, database, owner := openTestWatchStore(t)
	ctx := t.Context()

	rec, err := store.Register(ctx, RegisterRequest{
		Owner:      owner,
		Delivery:   DeliveryCollect,
		Repeat:     true,
		Conditions: []awaitstore.Condition{{Kind: "next_worker_done", Handles: []string{"worker-notice"}}},
	})
	testutil.FailErr(t, "Register notice watch", err)

	_, err = database.ExecContext(ctx, `CREATE TRIGGER fail_notice_match
		BEFORE INSERT ON watch_matches
		WHEN NEW.watch_id = '`+rec.WatchID+`'
		BEGIN
			SELECT RAISE(ABORT, 'injected notice match failure');
		END`)
	testutil.FailErr(t, "create fail_notice_match trigger", err)

	claimed := store.Deliveries().WorkerEvent(ctx, owner.SessionID, WorkerWatchEvent{
		Kind:         watchkind.WorkerEventNotice,
		WorkerHandle: "worker-notice",
		JobID:        "job-notice",
		Outcome:      string(awaitstore.OutcomeSatisfied),
		OccurrenceID: "notice-1",
		Summary:      "halfway",
	})
	if !claimed {
		t.Fatal("WorkerEvent returned claimed = false for matching notice watch")
	}

	_, err = database.ExecContext(ctx, `DROP TRIGGER fail_notice_match`)
	testutil.FailErr(t, "drop fail_notice_match trigger", err)
	clock.Advance(2 * time.Second)
	testutil.FailErr(t, "AdvanceDue notice retry", store.AdvanceDue(ctx))
	view, err := store.Inspect(ctx, owner, rec.Handle)
	testutil.FailErr(t, "Inspect notice watch after retry", err)
	if view.LatestMatch == nil || view.LatestMatch.OccurrenceID != "notice-1" {
		t.Fatalf("notice watch LatestMatch = %+v, want occurrence notice-1", view.LatestMatch)
	}

	// Re-arm trigger and verify an unrecoverable message retry expires after 1 hour.
	_, err = database.ExecContext(ctx, `CREATE TRIGGER fail_msg_expire
		BEFORE INSERT ON watch_matches
		WHEN NEW.watch_id = '`+rec.WatchID+`'
		BEGIN
			SELECT RAISE(ABORT, 'persistent message match failure');
		END`)
	testutil.FailErr(t, "create fail_msg_expire trigger", err)
	store.Deliveries().WorkerEvent(ctx, owner.SessionID, WorkerWatchEvent{
		Kind:         watchkind.WorkerEventMessage,
		WorkerHandle: "worker-notice",
		JobID:        "job-notice",
		Outcome:      string(awaitstore.OutcomeSatisfied),
		OccurrenceID: "msg-expire",
		Summary:      "need answer",
	})
	key := "worker_notice:" + rec.WatchID + ":msg-expire"
	if store.heap.byKey[DeadlineKey{Kind: KindEventRetry, ID: key}] == nil {
		t.Fatalf("expected retry entry %q on deadline heap", key)
	}
	clock.Advance(61 * time.Minute)
	testutil.FailErr(t, "AdvanceDue expired message retry", store.AdvanceDue(ctx))
	if store.heap.byKey[DeadlineKey{Kind: KindEventRetry, ID: key}] != nil {
		t.Fatalf("expired message retry %q still on deadline heap after 1 hour", key)
	}
}

func TestIsNonRetryableErrorRequiresAllJoinedPartsAndAllowsTransientValidation(t *testing.T) {
	t.Parallel()
	if isNonRetryableError(errors.Join(ErrNonRetryable, context.DeadlineExceeded)) {
		t.Fatal("joined permanent + transient error reported as non-retryable")
	}
	if isNonRetryableError(fmt.Errorf("wrapped mixed: %w", errors.Join(ErrNonRetryable, context.DeadlineExceeded))) {
		t.Fatal("wrapped mixed join reported as non-retryable")
	}
	if isNonRetryableError(&ValidationError{Field: "root"}) {
		t.Fatal("ValidationError without ErrNonRetryable reported as non-retryable")
	}
	if !isNonRetryableError(errors.Join(ErrNonRetryable, fmt.Errorf("wrapped: %w", ErrNonRetryable))) {
		t.Fatal("joined all-permanent errors reported as retryable")
	}
	if !isNonRetryableError(fmt.Errorf("wrapped all permanent: %w", errors.Join(ErrNonRetryable, fmt.Errorf("inner: %w", ErrNonRetryable)))) {
		t.Fatal("wrapped all-permanent join reported as retryable")
	}
}

func TestDeliverOrRetryExpiresAfterOneHour(t *testing.T) {
	t.Parallel()
	store, clock, _, _ := openTestWatchStore(t)
	ctx := t.Context()

	attempts := 0
	store.Deliveries().RunOrRetry(ctx, "expiring-step", func(context.Context) error {
		attempts++
		return context.DeadlineExceeded
	})
	if attempts != 1 {
		t.Fatalf("initial attempts = %d, want 1", attempts)
	}
	if store.heap.byKey[DeadlineKey{Kind: KindEventRetry, ID: "expiring-step"}] == nil {
		t.Fatal("expected expiring-step on deadline heap")
	}

	clock.Advance(61 * time.Minute)
	testutil.FailErr(t, "AdvanceDue expired step", store.AdvanceDue(ctx))
	if store.heap.byKey[DeadlineKey{Kind: KindEventRetry, ID: "expiring-step"}] != nil {
		t.Fatal("expired RunOrRetry entry still on deadline heap after 1 hour")
	}
	if attempts != 1 {
		t.Fatalf("attempts after 1-hour expiry = %d, want 1 (expired step must not run again)", attempts)
	}
}

func TestStopLateSettleLeavesRunBegunAfterStopWithinSameSecondAlone(t *testing.T) {
	t.Parallel()
	store, clock, database, activeOwner := openTestWatchStore(t)
	ctx := t.Context()

	testdbseed.InsertSession(t, database, "stopped-subsec", activeOwner.ProjectID)
	ownerID := testdbseed.OwnerID(t, database)
	sw, err := store.Standing().Create(ctx, ownerID, StandingWatchInput{
		ProjectID:  activeOwner.ProjectID,
		Name:       "Subsecond Standing",
		Prompt:     "Check chat.",
		Target:     &StandingTarget{Kind: api.StandingWatchTargetKindExistingChat, SessionID: "stopped-subsec"},
		Conditions: []awaitstore.Condition{{Kind: "timer", EveryMinutes: 30}},
	})
	testutil.FailErr(t, "Create standing watch", err)

	// Stop occurs at an exact whole second (e.g. ...:00Z).
	stopTime := clock.Now().UTC().Truncate(time.Second)
	plannedBefore := stopTime.Add(-2 * time.Second).Format(time.RFC3339Nano)
	startedAfter := stopTime.Add(500 * time.Millisecond).Format(time.RFC3339Nano)

	// Run was planned BEFORE the stop, but began 500ms AFTER the stop within the same second.
	_, err = database.ExecContext(ctx, `INSERT INTO watch_runs
		(run_id, watch_id, project_id, run_key, status, scheduled_for, session_id, started_at, created_at)
		VALUES ('run-after-subsec', ?, ?, 'key-subsec', 'running', ?, 'stopped-subsec', ?, ?)`,
		sw.WatchID, activeOwner.ProjectID, plannedBefore, startedAfter, plannedBefore)
	testutil.FailErr(t, "insert run-after-subsec", err)

	testutil.FailErr(t, "settleStoppedSessionBefore", store.Standing().settleStoppedSessionBefore(ctx, "stopped-subsec", stopTime))

	var status string
	err = database.QueryRowContext(ctx, `SELECT status FROM watch_runs WHERE run_id = 'run-after-subsec'`).Scan(&status)
	testutil.FailErr(t, "query run-after-subsec status", err)
	if status != string(RunRunning) {
		t.Fatalf("run-after-subsec status = %q, want %q (run begun after stop within same second must not be canceled)", status, RunRunning)
	}
}

func TestRecoverReturnsErrorWhenStoppedSessionReconcileFailsBeforeCommit(t *testing.T) {
	t.Parallel()
	store, _, database, activeOwner := openTestWatchStore(t)
	ctx := t.Context()

	testdbseed.InsertSession(t, database, "stopped-a", activeOwner.ProjectID)
	testdbseed.InsertSession(t, database, "stopped-b", activeOwner.ProjectID)
	stoppedOwnerA := Owner{Kind: OwnerSession, ProjectID: activeOwner.ProjectID, SessionID: "stopped-a"}
	stoppedOwnerB := Owner{Kind: OwnerSession, ProjectID: activeOwner.ProjectID, SessionID: "stopped-b"}

	activeRec, err := store.Register(ctx, RegisterRequest{
		Owner:      activeOwner,
		Delivery:   DeliveryCollect,
		Conditions: []awaitstore.Condition{{Kind: ConditionProcessDone, Handles: []string{"cmd-active"}}},
	})
	testutil.FailErr(t, "Register active watch", err)

	stoppedRecA, err := store.Register(ctx, RegisterRequest{
		Owner:      stoppedOwnerA,
		Delivery:   DeliveryCollect,
		Conditions: []awaitstore.Condition{{Kind: ConditionProcessDone, Handles: []string{"cmd-stopped-a"}}},
	})
	testutil.FailErr(t, "Register stopped-a watch", err)

	stoppedRecB, err := store.Register(ctx, RegisterRequest{
		Owner:      stoppedOwnerB,
		Delivery:   DeliveryCollect,
		Conditions: []awaitstore.Condition{{Kind: ConditionProcessDone, Handles: []string{"cmd-stopped-b"}}},
	})
	testutil.FailErr(t, "Register stopped-b watch", err)

	testutil.FailErr(t, "FenceSessions", store.FenceSessions(ctx, []string{"stopped-a", "stopped-b"}))

	// Inject a failure inside the reconcile transaction before commit so both
	// stopped sessions roll back.
	_, err = database.ExecContext(ctx, `CREATE TRIGGER fail_cancel_stopped_a
		BEFORE UPDATE ON watch_registrations
		WHEN OLD.session_id = 'stopped-a' AND NEW.state = 'terminal'
		BEGIN
			SELECT RAISE(ABORT, 'injected pre-commit reconcile failure');
		END`)
	testutil.FailErr(t, "create trigger fail_cancel_stopped_a", err)

	if err := store.Recover(ctx); err == nil {
		t.Fatal("Recover returned nil error when stopped-session reconcile failed before commit; want error")
	}

	// Because the transaction rolled back and Recover aborted, stopped watches
	// must not have been armed into the live deadline heap.
	if store.heap.byKey[DeadlineKey{KindWatchExpiry, stoppedRecA.WatchID}] != nil {
		t.Fatalf("stopped watch %s armed in deadline heap after pre-commit reconcile failure", stoppedRecA.WatchID)
	}
	if store.heap.byKey[DeadlineKey{KindWatchExpiry, stoppedRecB.WatchID}] != nil {
		t.Fatalf("stopped watch %s armed in deadline heap after pre-commit reconcile failure", stoppedRecB.WatchID)
	}

	// Once the transient failure clears, Recover commits the cancellations and arms active watches.
	_, err = database.ExecContext(ctx, `DROP TRIGGER fail_cancel_stopped_a`)
	testutil.FailErr(t, "drop trigger fail_cancel_stopped_a", err)
	testutil.FailErr(t, "Recover after clearing pre-commit failure", store.Recover(ctx))

	viewA, err := store.Inspect(ctx, stoppedOwnerA, stoppedRecA.Handle)
	testutil.FailErr(t, "Inspect stopped-a after recovery", err)
	if viewA.State != StateTerminal {
		t.Fatalf("stopped-a watch state = %q, want %q", viewA.State, StateTerminal)
	}
	viewB, err := store.Inspect(ctx, stoppedOwnerB, stoppedRecB.Handle)
	testutil.FailErr(t, "Inspect stopped-b after recovery", err)
	if viewB.State != StateTerminal {
		t.Fatalf("stopped-b watch state = %q, want %q", viewB.State, StateTerminal)
	}
	if store.heap.byKey[DeadlineKey{KindWatchExpiry, activeRec.WatchID}] == nil {
		t.Fatalf("active watch %s missing from deadline heap after recovery", activeRec.WatchID)
	}
}
