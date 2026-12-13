package watch

import (
	"context"
	"testing"
	"time"

	awaitstore "github.com/lycaon/lycaon/internal/await"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
)

func (h *ww07StandingHarness) reopen() {
	h.t.Helper()
	testutil.FailErr(h.t, "close", h.db.Close())
	h.db = testdbfixture.OpenPath(h.t, h.dbPath)
	h.restartStore(h.t.Context())
}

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
	h.reopen()
	assertState(RunQueued, "")
	sid := "reused-chat"
	testdbseed.InsertSession(t, h.db, sid, h.projectID)
	tx, err := h.db.BeginTx(ctx, nil)
	testutil.FailErr(t, "begin", err)
	testutil.FailErr(t, "link", h.engine.LinkRunSessionTx(ctx, tx, run.RunID, sid))
	testutil.FailErr(t, "commit", tx.Commit())
	h.onDispatch = nil
	h.reopen()
	assertState(RunRunning, sid)
	if len(h.dispatched) != 1 || h.dispatched[0].SessionID != sid {
		t.Fatalf("dispatches %+v", h.dispatched)
	}
	run.SessionID = sid
	h.saveTurn(run)
	h.reopen()
	assertState(RunRunning, sid)
	testutil.FailErr(t, "unrelated idle", h.engine.ReconcileSession(ctx, sid))
	assertState(RunRunning, sid)
	_, err = h.db.ExecContext(ctx, `INSERT INTO checkpoints(id,session_id,project_id,kind,status,created_at) VALUES('review',?,?,'tool_approval','pending',?)`, sid, h.projectID, h.clock.Now().Format(time.RFC3339Nano))
	testutil.FailErr(t, "open checkpoint", err)
	h.reopen()
	assertState(RunWaitingForOwner, sid)
	testutil.FailErr(t, "delete watch", h.engine.Delete(ctx, h.ownerID, h.projectID, sw.WatchID, sw.Revision))
	h.reopen()
	assertState(RunWaitingForOwner, sid)
	prov, found, exists, err := h.engine.LookupChatProvenance(ctx, sid)
	if err != nil || !found || exists || prov.RunID != run.RunID {
		t.Fatalf("provenance %+v found=%v exists=%v, %v", prov, found, exists, err)
	}
	_, err = h.db.ExecContext(ctx, "UPDATE checkpoints SET status='approved' WHERE id='review'")
	testutil.FailErr(t, "resolve", err)
	h.reopen()
	assertState(RunRunning, sid)
	_, err = h.db.ExecContext(ctx, "UPDATE turns SET status='complete' WHERE id=?", "turn-"+run.RunID)
	testutil.FailErr(t, "complete turn", err)
	_, err = h.db.ExecContext(ctx, "UPDATE prompt_submissions SET status='complete' WHERE id=?", run.RunID)
	testutil.FailErr(t, "complete submission", err)
	h.reopen()
	assertState(RunCompleted, sid)
	h.reopen()
	assertState(RunCompleted, sid)
	if len(h.dispatched) != 1 {
		t.Fatalf("unexpected replay %+v", h.dispatched)
	}
	h.clock.Advance(CompletedRetentionWindow)
	h.reopen()
	var stripped bool
	testutil.FailErr(t, "inspect retained execution", h.db.QueryRowContext(ctx, `SELECT execution_json IS NULL AND prompt_snapshot='' AND gate_snapshot_json IS NULL FROM watch_runs WHERE run_id=?`, run.RunID).Scan(&stripped))
	if !stripped {
		t.Fatal("obsolete execution snapshots retained")
	}
}

func TestWH07ReopenMissingOrInterruptedSubmission(t *testing.T) {
	for _, status := range []string{"missing", "interrupted", "failed", "canceled", "lost_chat"} {
		t.Run(status, func(t *testing.T) {
			ctx := t.Context()
			h := newWW07StandingHarness(t, time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC))
			sw := claimWatch(t, h, "recovery")
			run := manualClaim(t, h, sw)
			if status != "missing" {
				h.saveTurn(run)
				if status == "lost_chat" {
					_, err := h.db.ExecContext(ctx, "DELETE FROM sessions WHERE id=?", run.SessionID)
					testutil.FailErr(t, "delete chat", err)
				} else {
					_, err := h.db.ExecContext(ctx, "UPDATE prompt_submissions SET status=? WHERE id=?", status, run.RunID)
					testutil.FailErr(t, "interrupt", err)
				}
			}
			h.reopen()
			got, err := getWatchRunByID(ctx, h.store, run.RunID)
			testutil.FailErr(t, "inspect recovered run", err)
			if got.EndedAt == nil || len(h.dispatched) != 1 || (got.Status != RunFailed && got.Status != RunCanceled) {
				t.Fatalf("ambiguous run still occupies slot or replayed %+v", got)
			}
		})
	}
}

func TestWH07RetrySettlementWithoutReplayingDispatch(t *testing.T) {
	ctx := t.Context()
	h := newWW07StandingHarness(t, time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC))
	sw := claimWatch(t, h, "outbox")
	run := manualClaim(t, h, sw)
	_, err := h.db.ExecContext(ctx, `CREATE TRIGGER fail_settlement BEFORE UPDATE OF ended_at ON watch_runs BEGIN SELECT RAISE(ABORT,'unavailable'); END`)
	testutil.FailErr(t, "fail settlement", err)
	if err := h.engine.FinishDispatch(ctx, run.RunID, run.SessionID, RunCompleted); err == nil {
		t.Fatal("settlement error lost")
	}
	_, err = h.db.ExecContext(ctx, "DROP TRIGGER fail_settlement")
	testutil.FailErr(t, "restore settlement", err)
	h.clock.Advance(time.Second)
	testutil.FailErr(t, "retry", h.store.AdvanceDue(ctx))
	got, err := getWatchRunByID(ctx, h.store, run.RunID)
	if err != nil || got.Status != RunCompleted || len(h.dispatched) != 1 {
		t.Fatalf("retry %+v, %v", got, err)
	}
}
