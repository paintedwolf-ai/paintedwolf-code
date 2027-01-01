package watch

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	awaitstore "github.com/lycaon/lycaon/internal/await"
	"github.com/lycaon/lycaon/internal/eventoutbox"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testutil"
)

func createProgressWatch(t *testing.T, h *ww07StandingHarness, name string, gate *awaitstore.Condition, conditions ...awaitstore.Condition) StandingWatch {
	t.Helper()
	if len(conditions) == 0 {
		conditions = []awaitstore.Condition{{Kind: "timer", EveryMinutes: 15}}
	}
	sw, err := h.engine.Create(t.Context(), h.ownerID, StandingWatchInput{ProjectID: h.projectID, Name: name, Prompt: "Check the latest changes.", TimeZone: "UTC", Gate: gate, Conditions: conditions})
	testutil.FailErr(t, "create progress watch", err)
	return sw
}

func progressRegistration(t *testing.T, h *ww07StandingHarness, sw StandingWatch) Registration {
	t.Helper()
	reg, err := scanRegistration(h.db.QueryRowContext(t.Context(), `SELECT `+registrationColumns+` FROM watch_registrations WHERE watch_id=?`, sw.WatchID))
	testutil.FailErr(t, "read registration", err)
	return reg
}

func reopenProgressStore(t *testing.T, h *ww07StandingHarness) {
	t.Helper()
	var n int
	var name, path string
	testutil.FailErr(t, "locate durable store", h.db.QueryRowContext(t.Context(), "PRAGMA database_list").Scan(&n, &name, &path))
	testutil.FailErr(t, "close durable store", h.db.Close())
	h.db = testdbfixture.OpenPath(t, path)
	h.attachStore(NewStore(h.db, h.clock, ProjectRootAuthority(h.db)))
	h.store.SetEventOutbox(eventoutbox.New(h.db, nil))
	testutil.FailErr(t, "recover reopened store", h.store.Recover(t.Context()))
}

func TestStandingPagedSleepAndRestart(t *testing.T) {
	for _, restart := range []bool{false, true} {
		t.Run(fmt.Sprintf("restart=%t", restart), func(t *testing.T) {
			h := newWW07StandingHarness(t, time.Date(2026, 1, 1, 0, 0, 0, 123, time.UTC))
			sw := createProgressWatch(t, h, "Long interval", nil)
			h.store.SetEventOutbox(eventoutbox.New(h.db, nil))
			latest := h.clock.Advance(45 * 24 * time.Hour)
			const total = 4320
			ctx := t.Context()
			for processed := 0; processed < total; {
				if restart && (processed == 0 || processed == standingTimerPageSize*2) {
					reopenProgressStore(t, h)
				} else {
					capacity := h.engine.capacitySignal(h.projectID)
					testutil.FailErr(t, "advance one page", h.store.AdvanceDue(ctx))
					select {
					case <-capacity:
						t.Fatalf("timer page at %d produced a spurious resume", processed)
					default:
					}
				}
				processed = min(processed+standingTimerPageSize, total)
				reg := progressRegistration(t, h, sw)
				expected := sw.IntervalAnchor.Add(time.Duration(processed) * 15 * time.Minute).Format(time.RFC3339Nano)
				if reg.Cursors[standingLastEvalCursorKey] != expected {
					t.Fatalf("page at %d: cursor %s, expected %s", processed, reg.Cursors[standingLastEvalCursorKey], expected)
				}
				if processed < total && len(h.dispatched) != 0 {
					t.Fatalf("early dispatch at %d", processed)
				}
			}
			if len(h.dispatched) != 1 {
				t.Fatalf("dispatch count=%d", len(h.dispatched))
			}
			h.saveTurn(WatchRun{RunID: h.dispatched[0].RunID, SessionID: h.dispatched[0].SessionID})
			reopenProgressStore(t, h)
			var rows, keys, missed, events, count int
			var last string
			testutil.FailErr(t, "count all outcomes", h.db.QueryRowContext(ctx, `SELECT COUNT(*), COUNT(DISTINCT run_key), SUM(status='missed') FROM watch_runs WHERE watch_id=?`, sw.WatchID).Scan(&rows, &keys, &missed))
			testutil.FailErr(t, "read catch-up", h.db.QueryRowContext(ctx, `SELECT scheduled_for,missed_count FROM watch_runs WHERE watch_id=? AND status='running'`, sw.WatchID).Scan(&last, &count))
			testutil.FailErr(t, "count distinct durable events", h.db.QueryRowContext(ctx, `SELECT COUNT(DISTINCT facet) FROM event_outbox WHERE topic='watch_run.updated'`).Scan(&events))
			if rows != total || keys != total || events != total || missed != total-1 || count != missed || last != latest.Format(time.RFC3339Nano) || len(h.dispatched) != 1 {
				t.Fatalf("rows=%d keys=%d events=%d missed=%d reported=%d latest=%s admissions=%d", rows, keys, events, missed, count, last, len(h.dispatched))
			}
		})
	}
}

func TestStandingTimerProgressIsAtomic(t *testing.T) {
	for _, point := range []string{"BEFORE UPDATE OF cursors_json ON watch_registrations", "AFTER UPDATE OF cursors_json ON watch_registrations", "AFTER INSERT ON event_outbox"} {
		t.Run(point, func(t *testing.T) {
			ctx := t.Context()
			h := newWW07StandingHarness(t, time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))
			sw := createProgressWatch(t, h, "Rollback", nil)
			h.store.SetEventOutbox(eventoutbox.New(h.db, nil))
			_, err := h.db.ExecContext(ctx, "CREATE TRIGGER reject_progress "+point+" BEGIN SELECT RAISE(ABORT,'injected'); END")
			testutil.FailErr(t, "inject transaction fault", err)
			h.clock.Advance(30 * time.Minute)
			if err := h.store.AdvanceDue(ctx); err == nil {
				t.Fatal("expected transaction failure")
			}
			var n int
			testutil.FailErr(t, "check rolled back outcomes", h.db.QueryRowContext(ctx, `SELECT (SELECT COUNT(*) FROM watch_runs)+(SELECT COUNT(*) FROM event_outbox)`).Scan(&n))
			if n != 0 || progressRegistration(t, h, sw).Cursors[standingLastEvalCursorKey] != sw.IntervalAnchor.Format(time.RFC3339Nano) {
				t.Fatalf("partial progress after rollback: %d", n)
			}
			_, err = h.db.ExecContext(ctx, "DROP TRIGGER reject_progress")
			testutil.FailErr(t, "clear transaction fault", err)
			reopenProgressStore(t, h)
			reopenProgressStore(t, h)
			runs, _, err := h.engine.ListRuns(ctx, sw.ProjectID, sw.WatchID, "", 10)
			testutil.FailErr(t, "load replayed outcomes", err)
			if len(runs) != 2 || len(h.dispatched) != 1 {
				t.Fatalf("runs=%v dispatches=%d", runs, len(h.dispatched))
			}
		})
	}
}

func TestStandingStalePageAndFractionalAlternatives(t *testing.T) {
	ctx := t.Context()
	h := newWW07StandingHarness(t, time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))
	a, b := h.clock.Now().Add(time.Minute+time.Nanosecond), h.clock.Now().Add(time.Minute+2*time.Nanosecond)
	sw := createProgressWatch(t, h, "Two instants", nil, awaitstore.Condition{Kind: "timer", At: b.Format(time.RFC3339Nano)}, awaitstore.Condition{Kind: "timer", At: a.Format(time.RFC3339Nano)})
	if len(sw.NextRuns) != 2 || sw.NextRuns[0] == sw.NextRuns[1] {
		t.Fatalf("preview=%v", sw.NextRuns)
	}
	reg := progressRegistration(t, h, sw)
	page, err := nextTimerPage(sw, reg, b)
	testutil.FailErr(t, "capture page", err)
	h.clock.Set(b)
	testutil.FailErr(t, "commit both instants", h.store.AdvanceDue(ctx))
	runs, _, err := h.engine.ListRuns(ctx, sw.ProjectID, sw.WatchID, "", 10)
	testutil.FailErr(t, "read fractional outcomes", err)
	if len(runs) != 2 || runs[0].RunKey == runs[1].RunKey || !runs[0].ScheduledFor.Equal(b) || !runs[1].ScheduledFor.Equal(a) {
		t.Fatalf("fractional outcomes=%v", runs)
	}
	// Only the cursor moved: the watch is still enabled at the captured revision.
	current := progressRegistration(t, h, sw)
	if current.Lifecycle.State != StateEnabled || current.Lifecycle.Revision != sw.Revision ||
		current.Cursors[standingLastEvalCursorKey] == reg.Cursors[standingLastEvalCursorKey] {
		t.Fatalf("committed registration = %+v, want only the cursor moved", current)
	}
	var conflict *RevisionConflictError
	if err := commitTimerPage(ctx, h.engine, sw, reg, page, b); !errors.As(err, &conflict) {
		t.Fatalf("stale page: %v", err)
	}
}

func TestStandingCoalescedRetryPreservesPayload(t *testing.T) {
	ctx := t.Context()
	h := newWW07StandingHarness(t, time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))
	sw := createProgressWatch(t, h, "Coalesce", nil, awaitstore.Condition{Kind: "file_change", Root: "repo", Path: "watched.txt"})
	for i := 1; i <= 2; i++ {
		_, err := recordStandingSourceTrigger(ctx, h.engine, progressRegistration(t, h, sw), MatchInput{SourceKind: "file_change", OccurrenceID: fmt.Sprint(i), Evidence: map[string]any{"sequence": i}}, map[string]string{"test": fmt.Sprint(i)})
		testutil.FailErr(t, "observe", err)
	}
	reg := progressRegistration(t, h, sw)
	raw := reg.Cursors[standingPendingChangeKey]
	if raw == "" || reg.Cursors["test"] != "2" {
		t.Fatalf("missing committed coalesced observation: %v", reg.Cursors)
	}
	_, err := h.db.ExecContext(ctx, `CREATE TRIGGER fail_change BEFORE INSERT ON watch_runs BEGIN SELECT RAISE(ABORT,'injected'); END`)
	testutil.FailErr(t, "inject enqueue failure", err)
	h.clock.Advance(15 * time.Minute)
	if err := h.store.AdvanceDue(ctx); err == nil {
		t.Fatal("expected failed flush")
	}
	if progressRegistration(t, h, sw).Cursors[standingPendingChangeKey] != raw {
		t.Fatal("lost observation on rollback")
	}
	_, err = h.db.ExecContext(ctx, `DROP TRIGGER fail_change`)
	testutil.FailErr(t, "restore writes", err)
	h.clock.Advance(time.Second)
	testutil.FailErr(t, "retry flush", h.store.AdvanceDue(ctx))
	if progressRegistration(t, h, sw).Cursors[standingPendingChangeKey] != "" {
		t.Fatal("stale pending observation")
	}
	var detail string
	testutil.FailErr(t, "read committed observation", h.db.QueryRowContext(ctx, `SELECT condition_detail_json FROM watch_runs WHERE run_key=?`, "change:"+sw.WatchID+":2").Scan(&detail))
	var m map[string]int
	testutil.FailErr(t, "decode observation", json.Unmarshal([]byte(detail), &m))
	if m["sequence"] != 2 {
		t.Fatalf("wrong payload %v", m)
	}
}

func TestGateFailureDoesNotStrandDeadlines(t *testing.T) {
	ctx := t.Context()
	h := newWW07StandingHarness(t, time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))
	gate := awaitstore.Condition{Kind: "git_ref", Root: "repo", Ref: "refs/heads/main"}
	broken := createProgressWatch(t, h, "Broken gate", &gate)
	unusable := createProgressWatch(t, h, "Invalid baseline", &awaitstore.Condition{Kind: "file_change", Root: "repo", Path: "watched.txt"})
	_, err := h.db.ExecContext(ctx, `UPDATE standing_watch_settings SET gate_baseline_json='{"kind":"git_ref"}' WHERE watch_id=?`, unusable.WatchID)
	testutil.FailErr(t, "seed incompatible baseline", err)
	ref := filepath.Join(h.rootDir, ".git", "refs", "heads", "main")
	testutil.FailErr(t, "break gate", os.WriteFile(ref, []byte("ref: ../outside\n"), 0600))
	h.clock.Advance(time.Minute)
	healthy := createProgressWatch(t, h, "Healthy", nil)
	owner := Owner{Kind: OwnerSession, ProjectID: h.projectID, SessionID: "chat-1"}
	register := func(c awaitstore.Condition, expiry time.Duration) RegisterReceipt {
		r, err := h.store.Register(ctx, RegisterRequest{Owner: owner, ExpiresAt: h.clock.Now().Add(expiry), Conditions: []awaitstore.Condition{c}})
		testutil.FailErr(t, "register", err)
		return r
	}
	expiring := register(awaitstore.Condition{Kind: ConditionProcessDone, Handles: []string{"end"}}, 15*time.Minute)
	waiting := register(awaitstore.Condition{Kind: ConditionProcessDone, Handles: []string{"wait"}}, time.Hour)
	var woke int
	h.store.SetLeaseWakeHandler(func(context.Context, awaitstore.Lease, awaitstore.Condition) { woke++ })
	parked, err := SelectOrPark(ctx, t, h.store, SelectRequest{Owner: owner, Handles: []string{waiting.Handle}, AllowPark: true, ParkLease: awaitstore.Lease{
		SessionID: owner.SessionID, ProjectID: owner.ProjectID, ToolCallID: "deadline", ProfileID: "implement", Deadline: h.clock.Now().Add(15 * time.Minute), Conditions: []awaitstore.Condition{MatchOf(waiting.Handle)}, Reason: "pending",
	}})
	testutil.FailErr(t, "park", err)
	if !parked.Parked {
		t.Fatal("lease not armed")
	}
	createProgressWatch(t, h, "Probe", nil, awaitstore.Condition{Kind: "file_change", Root: "repo", Path: "watched.txt"})
	h.clock.Advance(15 * time.Minute)
	for _, seconds := range []int{1, 2, 4, 8, 16, 32, 60, 60} {
		delay := time.Duration(seconds) * time.Second
		if err := h.store.AdvanceDue(ctx); err == nil {
			t.Fatal("expected gate error")
		}
		reg := progressRegistration(t, h, broken)
		if reg.Cursors[standingLastEvalCursorKey] != broken.IntervalAnchor.Format(time.RFC3339Nano) {
			t.Fatal("failed gate consumed timer")
		}
		key := DeadlineKey{KindStandingTimer, broken.WatchID}
		entry := h.store.heap.byKey[key]
		if entry == nil || entry.DueAt.Sub(h.clock.Now()) != delay {
			t.Fatalf("retry after %s: %+v", delay, entry)
		}
		if got := progressRegistration(t, h, unusable); got.Lifecycle.State != StatePaused || h.store.heap.byKey[DeadlineKey{KindStandingTimer, unusable.WatchID}] != nil {
			t.Fatalf("invalid baseline left scheduled: %+v", got)
		}
		if delay == time.Second {
			view, err := h.store.Inspect(ctx, owner, expiring.Handle)
			testutil.FailErr(t, "inspect expired", err)
			if view.Outcome != OutcomeExpired || woke != 1 || h.store.sampler.totalRuns != 1 || len(h.dispatched) != 1 || h.dispatched[0].WatchID != healthy.WatchID {
				t.Fatalf("expiry=%s lease=%d probes=%d dispatched=%v", view.Outcome, woke, h.store.sampler.totalRuns, h.dispatched)
			}
		}
		h.clock.Advance(delay)
	}
	testutil.FailErr(t, "repair gate", os.WriteFile(ref, []byte("2222222222222222222222222222222222222222\n"), 0600))
	testutil.FailErr(t, "retry gate", h.store.AdvanceDue(ctx))
	if len(h.dispatched) != 2 || h.dispatched[1].WatchID != broken.WatchID {
		t.Fatalf("retry dispatches=%v", h.dispatched)
	}
}

func TestBoundedDuePassRetainsOrder(t *testing.T) {
	h := NewDeadlineHeap()
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	for i := range deadlinePassLimit + 1 {
		h.Upsert(KindWakeRetry, fmt.Sprint(i), now)
	}
	h.Upsert(KindWatchExpiry, "first", now)
	first, second := h.PopDue(now), h.PopDue(now)
	if len(first) != deadlinePassLimit || first[0].Key.ID != "first" || len(second) != 2 || second[1].Key.ID != fmt.Sprint(deadlinePassLimit) || h.Len() != 0 {
		t.Fatalf("pages=%d,%d remaining=%d", len(first), len(second), h.Len())
	}
}

func TestStandingTimerAlternativesAndCivilTime(t *testing.T) {
	store, clock, _, owner := openTestWatchStore(t)
	now := clock.Now()
	if _, err := parseTimerCondition("timer", map[string]any{"delay_ms": 60000}, now, now.Add(time.Minute)); err == nil {
		t.Fatal("accepted exact expiry")
	}
	_, err := parseTimerCondition("timer", map[string]any{"delay_ms": 60000}, now, now.Add(time.Minute+time.Nanosecond))
	testutil.FailErr(t, "delay strictly before expiry", err)
	rcpt, err := store.Register(t.Context(), RegisterRequest{Owner: owner, Conditions: []awaitstore.Condition{
		{Kind: "timer", DelayMS: 6000}, {Kind: "timer", DelayMS: 3000}, {Kind: "timer", DelayMS: 3000},
	}})
	testutil.FailErr(t, "register reversed alternatives", err)
	clock.Advance(10 * time.Second)
	testutil.FailErr(t, "advance past all", store.AdvanceDue(t.Context()))
	view, err := store.Inspect(t.Context(), owner, rcpt.Handle)
	testutil.FailErr(t, "inspect first winner", err)
	if view.PendingMatches != 1 || view.LatestMatch == nil || view.LatestMatch.OccurrenceID != "timer:1:"+now.Add(3*time.Second).Format(time.RFC3339Nano) {
		t.Fatalf("winner=%+v", view.LatestMatch)
	}
	for _, tc := range []struct{ raw, utc string }{{"2026-03-08T02:30", "2026-03-08T07:00:00Z"}, {"2026-11-01T01:30", "2026-11-01T05:30:00Z"}} {
		want, err := time.Parse(time.RFC3339, tc.utc)
		testutil.FailErr(t, "fixture", err)
		start := want.Add(-time.Minute)
		args := map[string]any{"at": tc.raw, "time_zone": "America/New_York"}
		cond, err := parseTimerCondition("timer", args, start, want.Add(time.Second))
		testutil.FailErr(t, "parse ambiguous timer", err)
		if _, err := parseTimerCondition("timer", args, start, want); err == nil {
			t.Fatalf("expiry accepted %s", tc.raw)
		}
		next, err := NextTimerOccurrences(cond, start, start, 1)
		testutil.FailErr(t, "resolve timer", err)
		if len(next) != 1 || !next[0].Equal(want) {
			t.Fatalf("%s fired at %v", tc.raw, next)
		}
	}
	for _, raw := range []string{"2026-02-29T12:00", "2026-02-01T24:00", "2026/03/08T02:10"} {
		if _, err := resolveTimerAtInstant(raw, time.UTC); err == nil {
			t.Fatalf("invalid date %s", raw)
		}
	}
}

func TestFailedProbeLeavesIndependentGroupsRunnable(t *testing.T) {
	ctx := t.Context()
	h := newWW07StandingHarness(t, time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))
	names := []string{"main", "feature", "docs", "test", "review", "build"}
	var watches []StandingWatch
	for _, name := range names {
		sw := createProgressWatch(t, h, name, nil, awaitstore.Condition{Kind: "git_ref", Root: "repo", Ref: "refs/heads/" + name})
		watches = append(watches, sw)
		testutil.FailErr(t, "advance ref", os.WriteFile(filepath.Join(h.rootDir, ".git", "refs", "heads", name), []byte("3333333333333333333333333333333333333333\n"), 0600))
	}
	_, err := h.db.ExecContext(ctx, `CREATE TRIGGER fail_probe BEFORE INSERT ON watch_runs WHEN NEW.watch_id=(SELECT watch_id FROM standing_watch_settings WHERE name='main') BEGIN SELECT RAISE(ABORT,'injected'); END`)
	testutil.FailErr(t, "reject first group", err)
	h.clock.Advance(SamplerMinInterval)
	if err := h.store.AdvanceDue(ctx); err == nil {
		t.Fatal("expected probe failure")
	}
	assertRuns := func(want int) {
		t.Helper()
		var n int
		testutil.FailErr(t, "count independent changes", h.db.QueryRowContext(ctx, "SELECT COUNT(DISTINCT watch_id) FROM watch_runs").Scan(&n))
		if n != want {
			t.Fatalf("independent changes=%d want %d", n, want)
		}
	}
	assertRuns(MaxConcurrentProbes - 1)
	if progressRegistration(t, h, watches[0]).Cursors[gitRefCursorKey(0)] != "oid:1111111111111111111111111111111111111111" {
		t.Fatal("failed probe consumed change")
	}
	h.clock.Advance(SamplerMinInterval)
	testutil.FailErr(t, "advance deferred groups", h.store.AdvanceDue(ctx))
	assertRuns(len(names) - 1)
	_, err = h.db.ExecContext(ctx, "DROP TRIGGER fail_probe")
	testutil.FailErr(t, "enable failing group", err)
	h.clock.Advance(time.Second)
	for range 2 {
		testutil.FailErr(t, "retry first group", h.store.AdvanceDue(ctx))
		h.clock.Advance(SamplerMinInterval)
	}
	assertRuns(len(names))
}

func TestStandingDispatchRetryIsIndependentOfTimer(t *testing.T) {
	ctx := t.Context()
	h := newWW07StandingHarness(t, time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))
	sw := createProgressWatch(t, h, "Dispatch retry", nil)
	_, err := h.db.ExecContext(ctx, `CREATE TRIGGER fail_dispatch BEFORE UPDATE OF status ON watch_runs WHEN NEW.reserved_at IS NOT NULL BEGIN SELECT RAISE(ABORT,'injected'); END`)
	testutil.FailErr(t, "inject dispatch failure", err)
	first := h.clock.Advance(15 * time.Minute)
	for _, delay := range []time.Duration{time.Second, 2 * time.Second, 4 * time.Second} {
		if err := h.store.AdvanceDue(ctx); err == nil {
			t.Fatalf("expected dispatch failure, got %v", err)
		}
		next, ok := h.store.heap.Peek()
		if !ok || next.Key != (DeadlineKey{KindStandingRetry, h.projectID}) || next.DueAt.Sub(h.clock.Now()) != delay {
			t.Fatalf("next attempt=%+v want %v", next, delay)
		}
		h.clock.Advance(delay)
	}
	_, err = h.db.ExecContext(ctx, "DROP TRIGGER fail_dispatch")
	testutil.FailErr(t, "restore writes", err)
	testutil.FailErr(t, "restore dispatch", h.store.AdvanceDue(ctx))
	next, ok := h.store.heap.Peek()
	if !ok || next.Key != (DeadlineKey{KindStandingTimer, sw.WatchID}) || !next.DueAt.Equal(first.Add(15*time.Minute)) || len(h.dispatched) != 1 {
		t.Fatalf("next=%+v admitted=%d", next, len(h.dispatched))
	}
}

func TestFailedAgentOutboxRetriesExactlyOnce(t *testing.T) {
	ctx := t.Context()
	s, clock, database, owner := openTestWatchStore(t)
	receipt, err := s.Register(ctx, RegisterRequest{Owner: owner, Conditions: []awaitstore.Condition{{Kind: "timer", DelayMS: 1000}}})
	testutil.FailErr(t, "register", err)
	s.SetEventOutbox(eventoutbox.New(database, nil))
	_, err = database.ExecContext(ctx, `CREATE TRIGGER reject_event BEFORE INSERT ON event_outbox BEGIN SELECT RAISE(ABORT,'injected'); END`)
	testutil.FailErr(t, "inject outbox failure", err)
	clock.Advance(time.Second)
	if err := s.AdvanceDue(ctx); err == nil {
		t.Fatal("expected rolled back match")
	}
	view, err := s.Inspect(ctx, owner, receipt.Handle)
	testutil.FailErr(t, "inspect rollback", err)
	if view.PendingMatches != 0 || view.State != StateLive {
		t.Fatalf("partial match: %+v", view)
	}
	_, err = database.ExecContext(ctx, "DROP TRIGGER reject_event")
	testutil.FailErr(t, "restore events", err)
	clock.Advance(time.Second)
	testutil.FailErr(t, "retry match", s.AdvanceDue(ctx))
	testutil.FailErr(t, "repeat recovery", s.Recover(ctx))
	view, err = s.Inspect(ctx, owner, receipt.Handle)
	testutil.FailErr(t, "inspect committed match", err)
	if view.PendingMatches != 1 || view.State != StateTerminal {
		t.Fatalf("replayed match: %+v", view)
	}
}

func TestCivilMinuteAcrossDateBoundaries(t *testing.T) {
	for _, tc := range []struct{ zone, raw, utc string }{
		{"America/Los_Angeles", "2040-12-31T01:00", "2040-12-31T09:00:00Z"},
		{"America/Los_Angeles", "2041-01-01T01:00", "2041-01-01T09:00:00Z"},
		{"Pacific/Apia", "2011-12-30T12:34", "2011-12-30T10:00:00Z"},
		{"America/New_York", "2040-11-04T01:30", "2040-11-04T05:30:00Z"},
	} {
		loc, err := time.LoadLocation(tc.zone)
		testutil.FailErr(t, "load zone", err)
		want, err := time.Parse(time.RFC3339Nano, tc.utc)
		testutil.FailErr(t, "expected instant", err)
		got, err := resolveCivilMinute(tc.raw, loc)
		testutil.FailErr(t, "resolve civil minute", err)
		if !got.Equal(want) {
			t.Fatalf("%s in %s resolved to %v, want %v", tc.raw, tc.zone, got, want)
		}
	}
}
