package watch

import (
	"testing"
	"time"

	awaitstore "github.com/lycaon/lycaon/internal/await"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
)

func (h *ww07StandingHarness) saveTurn(run WatchRun) {
	h.t.Helper()
	ctx := h.t.Context()
	now := h.clock.Now().UTC().Format(time.RFC3339Nano)
	_, err := h.db.ExecContext(ctx, `INSERT INTO prompt_submissions(id,session_id,admission_seq,project_id,input_digest,input_json,status,created_at,origin)
 VALUES(?,?,1,?,'digest','{}','running',?,'loop_wake')`, run.RunID, run.SessionID, h.projectID, now)
	testutil.FailErr(h.t, "persist submission", err)
	_, err = h.db.ExecContext(ctx, `INSERT INTO turns(id,session_id,project_id,origin,input_json,status,created_at,updated_at,progressed_at)
 VALUES(?,?,?,'loop_wake','{}','running',?,?,?)`, "turn-"+run.RunID, run.SessionID, h.projectID, now, now, now)
	testutil.FailErr(h.t, "persist turn", err)
	_, err = h.db.ExecContext(ctx, `INSERT INTO turn_submissions(turn_id,submission_id,position) VALUES(?,?,0)`, "turn-"+run.RunID, run.RunID)
	testutil.FailErr(h.t, "bind turn", err)
	_, err = h.db.ExecContext(ctx, `INSERT INTO turn_attempts(id,turn_id,attempt,status,phase,started_at,updated_at) VALUES(?,?,1,'running','model',?,?)`, "try-"+run.RunID, "turn-"+run.RunID, now, now)
	testutil.FailErr(h.t, "save attempt", err)
	_, err = h.db.ExecContext(ctx, "UPDATE turns SET active_attempt_id=? WHERE id=?", "try-"+run.RunID, "turn-"+run.RunID)
	testutil.FailErr(h.t, "activate attempt", err)
}

func TestWH07ReopenExecutionBoundaries(t *testing.T) {
	ctx := t.Context()
	h := newWW07StandingHarness(t, time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC))
	sw, err := h.engine.Create(ctx, h.ownerID, StandingWatchInput{ProjectID: h.projectID, Name: "recovery", Prompt: "review", Conditions: []awaitstore.Condition{{Kind: "timer", EveryMinutes: 60}}})
	testutil.FailErr(t, "create", err)
	h.onDispatch = func(StandingWatch, WatchRun, string) (StandingRunDispatchOutcome, error) {
		return StandingRunDispatchOutcome{}, nil
	}
	run := manualClaim(t, h, sw)
	assertState := func(status WatchRunStatus, sid string) {
		t.Helper()
		got, err := getWatchRunByID(ctx, h.store, run.RunID)
		if err != nil || got.Status != status || got.SessionID != sid {
			t.Fatalf("run %s/%s: %+v, %v", status, sid, got, err)
		}
	}
	reopenProgressStore(t, h)
	assertState(RunQueued, "")
	sid := "reused-chat"
	testdbseed.InsertSession(t, h.db, sid, h.projectID)
	tx, err := h.db.BeginTx(ctx, nil)
	testutil.FailErr(t, "begin", err)
	testutil.FailErr(t, "link", h.engine.LinkRunSessionTx(ctx, tx, run.RunID, sid))
	testutil.FailErr(t, "commit", tx.Commit())
	h.onDispatch = nil
	reopenProgressStore(t, h)
	assertState(RunRunning, sid)
	if len(h.dispatched) != 1 || h.dispatched[0].SessionID != sid {
		t.Fatalf("dispatches %+v", h.dispatched)
	}
	run.SessionID = sid
	h.saveTurn(run)
	reopenProgressStore(t, h)
	assertState(RunRunning, sid)
	testutil.FailErr(t, "unrelated idle", h.engine.ReconcileSession(ctx, sid))
	assertState(RunRunning, sid)
	_, err = h.db.ExecContext(ctx, `INSERT INTO checkpoints(id,session_id,project_id,kind,status,created_at) VALUES('review',?,?,'tool_approval','pending',?)`, sid, h.projectID, h.clock.Now().Format(time.RFC3339Nano))
	testutil.FailErr(t, "open checkpoint", err)
	testutil.FailErr(t, "bind checkpoint", h.engine.MarkWaitingForOwnerByID(ctx, run.RunID, sid, "review"))
	reopenProgressStore(t, h)
	assertState(RunWaitingForOwner, sid)
	testutil.FailErr(t, "delete watch", h.engine.Delete(ctx, h.ownerID, h.projectID, sw.WatchID, sw.Revision))
	reopenProgressStore(t, h)
	assertState(RunWaitingForOwner, sid)
	prov, found, exists, err := h.engine.LookupChatProvenance(ctx, sid)
	if err != nil || !found || exists || prov.RunID != run.RunID {
		t.Fatalf("provenance %+v found=%v exists=%v, %v", prov, found, exists, err)
	}
	_, err = h.db.ExecContext(ctx, "UPDATE checkpoints SET status='approved' WHERE id='review'")
	testutil.FailErr(t, "resolve", err)
	reopenProgressStore(t, h)
	assertState(RunRunning, sid)
	_, err = h.db.ExecContext(ctx, "UPDATE turns SET status='complete' WHERE id=?", "turn-"+run.RunID)
	testutil.FailErr(t, "complete turn", err)
	_, err = h.db.ExecContext(ctx, "UPDATE prompt_submissions SET status='complete' WHERE id=?", run.RunID)
	testutil.FailErr(t, "complete submission", err)
	_, err = h.db.ExecContext(ctx, `INSERT INTO checkpoints(id,session_id,project_id,kind,status,created_at) VALUES('other',?,?,'tool_approval','pending',?)`, sid, h.projectID, h.clock.Now().Format(time.RFC3339Nano))
	testutil.FailErr(t, "unrelated pending checkpoint", err)
	reopenProgressStore(t, h)
	assertState(RunCompleted, sid)
	reopenProgressStore(t, h)
	assertState(RunCompleted, sid)
	if len(h.dispatched) != 1 {
		t.Fatalf("unexpected replay %+v", h.dispatched)
	}
	h.clock.Advance(CompletedRetentionWindow)
	reopenProgressStore(t, h)
	var stripped bool
	testutil.FailErr(t, "inspect retained execution", h.db.QueryRowContext(ctx, `SELECT execution_json IS NULL AND prompt_snapshot='' AND gate_snapshot_json IS NULL FROM watch_runs WHERE run_id=?`, run.RunID).Scan(&stripped))
	if !stripped {
		t.Fatal("obsolete execution snapshots retained")
	}
}

func TestWH07ReopenMissingOrInterruptedSubmission(t *testing.T) {
	for _, tc := range []struct {
		status        string
		wantStatus    WatchRunStatus
		wantOutcome   string
		wantFailDelta int
	}{
		{status: "missing", wantStatus: RunFailed, wantOutcome: string(RunFailed), wantFailDelta: 1},
		{status: "orphan", wantStatus: RunFailed, wantOutcome: string(RunFailed), wantFailDelta: 1},
		{status: "failed", wantStatus: RunFailed, wantOutcome: string(RunFailed), wantFailDelta: 1},
		{status: "interrupted", wantStatus: RunCanceled, wantOutcome: string(RunCanceled), wantFailDelta: 0},
		{status: "canceled", wantStatus: RunCanceled, wantOutcome: string(RunCanceled), wantFailDelta: 0},
		{status: "lost_chat", wantStatus: RunCanceled, wantOutcome: string(RunCanceled), wantFailDelta: 0},
	} {
		t.Run(tc.status, func(t *testing.T) {
			ctx := t.Context()
			h := newWW07StandingHarness(t, time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC))
			sw := claimWatch(t, h, "recovery")
			before, err := h.engine.Get(ctx, h.projectID, sw.WatchID)
			testutil.FailErr(t, "read standing watch before recovery", err)
			run := manualClaim(t, h, sw)
			if tc.status != "missing" {
				h.saveTurn(run)
				switch tc.status {
				case "orphan":
					_, err := h.db.ExecContext(ctx, "DELETE FROM turn_attempts WHERE turn_id=?", "turn-"+run.RunID)
					testutil.FailErr(t, "lose attempt", err)
				case "lost_chat":
					_, err := h.db.ExecContext(ctx, "DELETE FROM sessions WHERE id=?", run.SessionID)
					testutil.FailErr(t, "delete chat", err)
				default:
					_, err := h.db.ExecContext(ctx, "UPDATE prompt_submissions SET status=? WHERE id=?", tc.status, run.RunID)
					testutil.FailErr(t, "interrupt", err)
				}
			}
			reopenProgressStore(t, h)
			got, err := getWatchRunByID(ctx, h.store, run.RunID)
			testutil.FailErr(t, "inspect recovered run", err)
			if got.EndedAt == nil || len(h.dispatched) != 1 || got.Status != tc.wantStatus {
				t.Fatalf("recovered run = %+v (dispatches=%d), want ended with status %s", got, len(h.dispatched), tc.wantStatus)
			}
			after, err := h.engine.Get(ctx, h.projectID, sw.WatchID)
			testutil.FailErr(t, "read standing watch after recovery", err)
			if after.LastOutcome != tc.wantOutcome {
				t.Fatalf("watch last_outcome = %q, want %q", after.LastOutcome, tc.wantOutcome)
			}
			if gotDelta := after.ConsecutiveFailures - before.ConsecutiveFailures; gotDelta != tc.wantFailDelta {
				t.Fatalf("consecutive_failures delta = %d (before=%d after=%d), want %d",
					gotDelta, before.ConsecutiveFailures, after.ConsecutiveFailures, tc.wantFailDelta)
			}
		})
	}
}

func TestWH07RetrySettlementWithoutReplayingDispatch(t *testing.T) {
	ctx := t.Context()
	h := newWW07StandingHarness(t, time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC))
	sw := claimWatch(t, h, "outbox")
	run := manualClaim(t, h, sw)
	removed := manualClaim(t, h, createProgressWatch(t, h, "removed", nil))
	_, err := h.db.ExecContext(ctx, `CREATE TRIGGER fail_settlement BEFORE UPDATE OF ended_at ON watch_runs BEGIN SELECT RAISE(ABORT,'unavailable'); END`)
	testutil.FailErr(t, "fail settlement", err)
	if err := h.engine.FinishDispatch(ctx, run.RunID, run.SessionID, RunCompleted); err == nil {
		t.Fatal("settlement error lost")
	}
	if err := h.engine.FinishDispatch(ctx, removed.RunID, removed.SessionID, RunFailed); err == nil {
		t.Fatal("second settlement error lost")
	}
	_, err = h.db.ExecContext(ctx, "DELETE FROM watch_runs WHERE run_id=?", removed.RunID)
	testutil.FailErr(t, "remove retry target", err)
	_, err = h.db.ExecContext(ctx, "DROP TRIGGER fail_settlement")
	testutil.FailErr(t, "restore settlement", err)
	h.clock.Advance(time.Second)
	testutil.FailErr(t, "retry", h.store.AdvanceDue(ctx))
	got, err := getWatchRunByID(ctx, h.store, run.RunID)
	if err != nil || got.Status != RunCompleted || len(h.dispatched) != 2 {
		t.Fatalf("retry %+v, %v", got, err)
	}
}
