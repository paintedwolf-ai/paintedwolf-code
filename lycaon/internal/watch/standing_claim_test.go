package watch

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	awaitstore "github.com/lycaon/lycaon/internal/await"
	"github.com/lycaon/lycaon/internal/testutil"
)

func claimWatch(t *testing.T, h *ww07StandingHarness, name string) StandingWatch {
	t.Helper()
	sw, err := h.engine.Create(t.Context(), h.ownerID, StandingWatchInput{
		ProjectID: h.projectID, Name: name, Prompt: "Review the latest build.", TimeZone: "UTC",
		Target: &StandingTarget{Kind: "existing_chat", SessionID: "chat-1"}, Conditions: []awaitstore.Condition{{Kind: "timer", EveryMinutes: 15}},
	})
	testutil.FailErr(t, "create existing target", err)
	return sw
}

func manualClaim(t *testing.T, h *ww07StandingHarness, sw StandingWatch) WatchRun {
	t.Helper()
	run, err := h.engine.RunNow(t.Context(), h.ownerID, h.projectID, sw.WatchID, sw.Revision)
	testutil.FailErr(t, "request run", err)
	return run
}

func TestStandingDualDispatchExcludesWaitingTarget(t *testing.T) {
	ctx := t.Context()
	h := newWW07StandingHarness(t, time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC))
	a, b := claimWatch(t, h, "a"), claimWatch(t, h, "b")
	h.targetBusy["chat-1"] = true
	first := manualClaim(t, h, a)
	h.clock.Advance(time.Nanosecond)
	second := manualClaim(t, h, b)
	h.targetBusy["chat-1"] = false
	cb := h.engine.callbacks()
	original := cb.SessionTargetCheck
	var arrived sync.WaitGroup
	arrived.Add(2)
	cb.SessionTargetCheck = func(ctx context.Context, pid, sid string) (bool, bool, error) {
		var wait bool
		if barrier, _ := ctx.Value(dispatchBarrier{}).(*sync.Once); barrier != nil {
			barrier.Do(func() { wait = true })
		}
		if wait {
			arrived.Done()
			arrived.Wait()
		}
		return original(ctx, pid, sid)
	}
	h.engine.SetCallbacks(cb)
	done := make(chan error, 2)
	for range 2 {
		go func() {
			done <- h.engine.DispatchProjectRuns(context.WithValue(ctx, dispatchBarrier{}, new(sync.Once)), h.projectID)
		}()
	}
	for range 2 {
		testutil.FailErr(t, "concurrent dispatch", <-done)
	}
	if len(h.dispatched) != 1 || h.dispatched[0].RunID != first.RunID {
		t.Fatalf("dispatches %v", h.dispatched)
	}
	testutil.FailErr(t, "release project capacity", h.engine.MarkWaitingForOwnerByID(ctx, first.RunID, "chat-1", ""))
	if len(h.dispatched) != 1 {
		t.Fatal("waiting target reused")
	}
	testutil.FailErr(t, "release target", h.engine.SettleRunByID(ctx, first.RunID, "chat-1", RunCanceled))
	if len(h.dispatched) != 2 || h.dispatched[1].RunID != second.RunID {
		t.Fatalf("target release %v", h.dispatched)
	}
	if err := h.engine.AwaitResume(ctx, h.projectID, first.RunID, "chat-1"); !errors.Is(err, ErrStandingWithdrawn) {
		t.Fatalf("stale continuation %v", err)
	}
}

type dispatchBarrier struct{}

func TestStandingApprovalMustAcquireExecutingSlot(t *testing.T) {
	ctx := t.Context()
	h := newWW07StandingHarness(t, time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC))
	var runs []WatchRun
	for i := range MaxConcurrentProjectRuns + 1 {
		runs = append(runs, manualClaim(t, h, createProgressWatch(t, h, fmt.Sprintf("job %d", i), nil)))
	}
	held := runs[0]
	testutil.FailErr(t, "wait for approval", h.engine.MarkWaitingForOwnerByID(ctx, held.RunID, held.SessionID, ""))
	if len(h.dispatched) != MaxConcurrentProjectRuns+1 {
		t.Fatalf("waiting slot was not released: %v", h.dispatched)
	}
	if err := h.engine.resumeRun(ctx, "", held.SessionID); !errors.Is(err, ErrStandingBusy) {
		t.Fatalf("resumed into full project: %v", err)
	}
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if err := h.engine.AwaitResume(canceled, h.projectID, held.RunID, held.SessionID); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled approval: %v", err)
	}
	done := make(chan error, 1)
	go func() { done <- h.engine.AwaitResume(ctx, h.projectID, held.RunID, held.SessionID) }()
	other := h.engine.capacitySignal("unrelated")
	testutil.FailErr(t, "release different run", h.engine.SettleRunByID(ctx, runs[1].RunID, runs[1].SessionID, RunCompleted))
	testutil.FailErr(t, "resume", <-done)
	select {
	case <-other:
		t.Fatal("release woke another project")
	default:
	}
	var running, waiting int
	testutil.FailErr(t, "count admitted work", h.db.QueryRowContext(ctx, `SELECT SUM(status='running'),SUM(status='waiting_for_owner') FROM watch_runs`).Scan(&running, &waiting))
	if running != MaxConcurrentProjectRuns || waiting != 0 {
		t.Fatalf("running=%d waiting=%d", running, waiting)
	}
}

func TestStandingBusyDoesNotChargeOrDisplaceManual(t *testing.T) {
	ctx := t.Context()
	h := newWW07StandingHarness(t, time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC))
	sw := claimWatch(t, h, "busy")
	h.onDispatch = func(StandingWatch, WatchRun, string) (StandingRunDispatchOutcome, error) {
		return StandingRunDispatchOutcome{BusyRetry: true}, nil
	}
	run := manualClaim(t, h, sw)
	var active *RunActiveError
	if _, err := h.engine.RunNow(ctx, h.ownerID, h.projectID, sw.WatchID, sw.Revision); !errors.As(err, &active) || active.RunID != run.RunID {
		t.Fatalf("manual duplicate %v", err)
	}
	h.clock.Advance(15 * time.Minute)
	testutil.FailErr(t, "timer while pending", h.store.AdvanceDue(ctx))
	var pending, overlap, charged int
	testutil.FailErr(t, "inspect provisional work", h.db.QueryRowContext(ctx, `SELECT SUM(run_id=? AND status='pending'),SUM(status='skipped_overlap'),
 SUM(reserved_at IS NOT NULL OR started_at IS NOT NULL OR last_started_at IS NOT NULL)
 + COALESCE((SELECT json_array_length(wake_admissions_json) FROM watch_session_state WHERE session_id='chat-1'),0)
 FROM watch_runs JOIN standing_watch_settings USING(watch_id)`, run.RunID).Scan(&pending, &overlap, &charged))
	if pending != 1 || overlap != 1 || charged != 0 {
		t.Fatalf("pending=%d overlap=%d charged=%d", pending, overlap, charged)
	}
	h.onDispatch = nil
	h.clock.Advance(time.Second)
	testutil.FailErr(t, "retry without another project event", h.store.AdvanceDue(ctx))
	testutil.FailErr(t, "late busy callback", h.engine.RequeueBusyRunByID(ctx, run.RunID))
	var n int
	testutil.FailErr(t, "check admission", h.db.QueryRowContext(ctx, `SELECT json_array_length(wake_admissions_json) FROM watch_session_state JOIN watch_runs USING(session_id) WHERE run_id=? AND status='running' AND reserved_at IS NULL`, run.RunID).Scan(&n))
	if n != 1 {
		t.Fatalf("charges %d", n)
	}
}

func TestStandingExhaustedRunTerminalOutcomes(t *testing.T) {
	for _, status := range []WatchRunStatus{RunCompleted, RunFailed, RunFenced, RunCanceled, RunSkippedOverlap, RunSkippedUnchanged, RunSkippedDailyCap, RunSkippedBusy, RunMissed} {
		t.Run(string(status), func(t *testing.T) {
			ctx := t.Context()
			h := newWW07StandingHarness(t, time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC))
			sw := createProgressWatch(t, h, "once", nil, awaitstore.Condition{Kind: "timer", At: h.clock.Now().Add(time.Minute).Format(time.RFC3339Nano)})
			var reserved string
			h.onDispatch = func(_ StandingWatch, r WatchRun, _ string) (StandingRunDispatchOutcome, error) {
				reserved = r.RunID
				return StandingRunDispatchOutcome{}, nil
			}
			h.clock.Advance(time.Minute)
			testutil.FailErr(t, "fire one shot", h.store.AdvanceDue(ctx))
			if reserved == "" {
				t.Fatal("missing reservation")
			}
			testutil.FailErr(t, "terminal callback", h.engine.SettleRunByID(ctx, reserved, "", status))
			testutil.FailErr(t, "late callback", h.engine.SettleRunByID(ctx, reserved, "", RunFailed))
			var terminal bool
			testutil.FailErr(t, "read terminal row", h.db.QueryRowContext(ctx, `SELECT reserved_at IS NULL AND ended_at IS NOT NULL AND status=? FROM watch_runs WHERE run_id=?`, status, reserved).Scan(&terminal))
			if !terminal || progressRegistration(t, h, sw).Lifecycle.State != StateCompleted {
				t.Fatal("terminal run retained a slot or left one-shot enabled")
			}
		})
	}
}

func TestStandingEditWithdrawsOnlyUnadmittedSnapshot(t *testing.T) {
	ctx := t.Context()
	h := newWW07StandingHarness(t, time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC))
	sw := claimWatch(t, h, "edited")
	h.onDispatch = func(StandingWatch, WatchRun, string) (StandingRunDispatchOutcome, error) {
		return StandingRunDispatchOutcome{}, nil
	}
	stale := manualClaim(t, h, sw)
	edited, err := h.engine.Update(ctx, h.ownerID, h.projectID, sw.WatchID, sw.Revision, StandingWatchPatch{Target: &StandingTarget{Kind: "new_chat"}, Prompt: new("Review the updated build.")})
	testutil.FailErr(t, "retarget", err)
	tx, err := h.db.BeginTx(ctx, nil)
	testutil.FailErr(t, "begin stale admission", err)
	err = h.engine.AdmitRunTx(ctx, tx, stale.RunID, "chat-1")
	testutil.FailErr(t, "abort admission", tx.Rollback())
	if !errors.Is(err, ErrStandingWithdrawn) {
		t.Fatalf("stale admission %v", err)
	}
	h.onDispatch = nil
	live := manualClaim(t, h, edited)
	latest, err := h.engine.Update(ctx, h.ownerID, h.projectID, sw.WatchID, edited.Revision, StandingWatchPatch{Prompt: new("Review the final build.")})
	testutil.FailErr(t, "edit active watch", err)
	testutil.FailErr(t, "late outcome", h.engine.SettleRunByID(ctx, live.RunID, live.SessionID, RunFailed))
	var raw string
	testutil.FailErr(t, "read execution identity", h.db.QueryRowContext(ctx, `SELECT execution_json FROM watch_runs WHERE run_id=? AND status='failed'`, live.RunID).Scan(&raw))
	var snapshot StandingWatch
	testutil.FailErr(t, "decode execution", json.Unmarshal([]byte(raw), &snapshot))
	current, err := h.engine.Get(ctx, h.projectID, sw.WatchID)
	testutil.FailErr(t, "read latest generation", err)
	if snapshot.Prompt != edited.Prompt || snapshot.Target != edited.Target || snapshot.Revision != edited.Revision || current.Revision != latest.Revision || current.ConsecutiveFailures != 0 || current.LastOutcome != latest.LastOutcome {
		t.Fatalf("execution=%+v current=%+v", snapshot, current)
	}
}

func TestStandingDebounceByAlternativeSurvivesEditAndGap(t *testing.T) {
	ctx := t.Context()
	h := newWW07StandingHarness(t, time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC))
	sw := createProgressWatch(t, h, "two sources", nil, awaitstore.Condition{Kind: "file_change", Root: "repo", Path: "watched.txt"}, awaitstore.Condition{Kind: "git_ref", Root: "repo", Ref: "refs/heads/main"})
	initial := manualClaim(t, h, sw)
	testutil.FailErr(t, "finish initial", h.engine.SettleRunByID(ctx, initial.RunID, initial.SessionID, RunCompleted))
	for i, alt := range []int{0, 1, 0} {
		h.clock.Advance(time.Minute)
		_, err := recordStandingSourceTrigger(ctx, h.engine, progressRegistration(t, h, sw), MatchInput{Alternative: alt, SourceKind: sw.Conditions[alt].Kind, OccurrenceID: fmt.Sprint(i), Evidence: map[string]any{"sequence": i}}, nil)
		testutil.FailErr(t, "observe", err)
	}
	edited, err := h.engine.Update(ctx, h.ownerID, h.projectID, sw.WatchID, sw.Revision, StandingWatchPatch{Name: new("renamed")})
	testutil.FailErr(t, "rename without losing debounce", err)
	h.clock.Advance(12 * time.Minute)
	testutil.FailErr(t, "flush payloads", h.store.AdvanceDue(ctx))
	var n, latest, active int
	testutil.FailErr(t, "inspect retained alternatives", h.db.QueryRowContext(ctx, `SELECT count(*),SUM(json_extract(condition_detail_json,'$.sequence')),SUM(status='running') FROM watch_runs WHERE watch_id=? AND run_key LIKE 'change:%' AND config_generation=?`, sw.WatchID, edited.Revision).Scan(&n, &latest, &active))
	if n != 2 || latest != 3 || active != 1 || len(h.dispatched) != 2 {
		t.Fatalf("rows=%d payload total=%d active=%d dispatches=%v", n, latest, active, h.dispatched)
	}
	current := h.dispatched[1]
	testutil.FailErr(t, "release active", h.engine.SettleRunByID(ctx, current.RunID, current.SessionID, RunCompleted))
	if len(h.dispatched) != 2 {
		t.Fatal("gap was bypassed")
	}
	h.clock.Advance(15 * time.Minute)
	testutil.FailErr(t, "dispatch delayed row", h.store.AdvanceDue(ctx))
	if len(h.dispatched) != 3 || h.dispatched[2].RunID == current.RunID {
		t.Fatalf("dispatches=%v", h.dispatched)
	}
}

func TestWH07StandingWatchFolderLostDuringAdmission(t *testing.T) {
	for _, linked := range []bool{false, true} {
		t.Run(fmt.Sprintf("linked-%v", linked), func(t *testing.T) {
			ctx := t.Context()
			h := newWW07StandingHarness(t, time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC))
			sw, err := h.engine.Create(ctx, h.ownerID, StandingWatchInput{ProjectID: h.projectID, Name: "Checks", Prompt: "Review", Conditions: []awaitstore.Condition{{Kind: "timer", EveryMinutes: 60}}})
			testutil.FailErr(t, "create", err)
			h.onDispatch = func(StandingWatch, WatchRun, string) (StandingRunDispatchOutcome, error) {
				return StandingRunDispatchOutcome{}, nil
			}
			run := manualClaim(t, h, sw)
			link := func() {
				tx, err := h.db.BeginTx(ctx, nil)
				testutil.FailErr(t, "link transaction", err)
				defer func() { _ = tx.Rollback() }()
				testutil.FailErr(t, "link", h.engine.LinkRunSessionTx(ctx, tx, run.RunID, "chat-1"))
				testutil.FailErr(t, "commit link", tx.Commit())
			}
			if linked {
				link()
			}
			_, err = h.db.ExecContext(ctx, "DELETE FROM project_roots WHERE project_id=?", h.projectID)
			testutil.FailErr(t, "detach", err)
			tx, err := h.db.BeginTx(ctx, nil)
			testutil.FailErr(t, "host transaction", err)
			if linked {
				err = h.engine.AdmitRunTx(ctx, tx, run.RunID, "chat-1")
			} else {
				err = h.engine.LinkRunSessionTx(ctx, tx, run.RunID, "chat-1")
			}
			testutil.FailErr(t, "abort host transaction", tx.Rollback())
			var invalid *ValidationError
			if !errors.As(err, &invalid) || invalid.Field != "target.kind" {
				t.Fatalf("missing workspace %v", err)
			}
			testutil.FailErr(t, "report rejected launch", h.engine.FinishDispatch(ctx, run.RunID, "", RunFailed))
			paused, err := h.engine.Get(ctx, h.projectID, sw.WatchID)
			if err != nil || paused.State != StatePaused || paused.StateReason != "target_unavailable" {
				t.Fatalf("watch after launch failure %+v %v", paused, err)
			}
			var canceled bool
			testutil.FailErr(t, "read execution", h.db.QueryRowContext(ctx, `SELECT status='canceled' AND reserved_at IS NULL AND started_at IS NULL AND billing_start_ns IS NULL FROM watch_runs WHERE run_id=?`, run.RunID).Scan(&canceled))
			if !canceled {
				t.Fatal("failed launch still holds a slot or allowance")
			}
		})
	}
}
