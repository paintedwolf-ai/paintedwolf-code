package watch

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
	awaitstore "github.com/lycaon/lycaon/internal/await"
	"github.com/lycaon/lycaon/internal/eventoutbox"
	"github.com/lycaon/lycaon/internal/testutil"
	wire "github.com/lycaon/lycaon/pkg/api"
)

func TestActiveRunSelectionRanksEveryUnsettledStatus(t *testing.T) {
	t.Parallel()
	for _, status := range AllWatchRunStatusValues() {
		run := WatchRun{RunID: "candidate", Status: status}
		active := StandingWatchToWire(StandingWatch{}, []WatchRun{run}).ActiveRun
		if (active != nil) != status.IsUnsettled() {
			t.Fatalf("status %q projected active run %+v", status, active)
		}
		if status == RunWaitingForOwner {
			continue
		}
		waiting := WatchRun{RunID: "waiting", Status: RunWaitingForOwner}
		for _, runs := range [][]WatchRun{{run, waiting}, {waiting, run}} {
			active = StandingWatchToWire(StandingWatch{}, runs).ActiveRun
			if active == nil || active.RunID != waiting.RunID {
				t.Fatalf("owner attention lost among %+v: active run %+v", runs, active)
			}
		}
	}
}

func TestWH08ReadbackSurvivesDeletionAndCompletion(t *testing.T) {
	ctx := t.Context()
	h := newWW07StandingHarness(t, time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC))
	h.store.SetEventOutbox(eventoutbox.New(h.db, nil))
	deleted := claimWatch(t, h, "retained name")
	run := manualClaim(t, h, deleted)
	testutil.FailErr(t, "wait", h.engine.MarkWaitingForOwnerByID(ctx, run.RunID, run.SessionID, "review"))
	testutil.FailErr(t, "resume", h.engine.MarkResumed(ctx, run.SessionID))
	testutil.FailErr(t, "delete admitted watch", h.engine.Delete(ctx, h.ownerID, h.projectID, deleted.WatchID, deleted.Revision))
	inspect := func(cutoff time.Time) []wire.WatchRun {
		groups, err := ListWatchRunsWindow(ctx, h.store, h.projectID, cutoff)
		testutil.FailErr(t, "read independent window", err)
		for _, rows := range groups {
			for _, r := range rows {
				if r.PromptSnapshot != "" || r.GateSnapshot != "" {
					t.Fatal("private execution leaked into window")
				}
			}
		}
		return ProjectRunWindow(groups)
	}
	live := inspect(h.clock.Now())
	if len(live) != 1 || live[0].WatchState != "deleted" || live[0].WatchName != deleted.Name || live[0].SessionID != run.SessionID || live[0].Status != "running" {
		t.Fatalf("deleted active=%+v", live)
	}
	testutil.FailErr(t, "settle deleted", h.engine.SettleRunByID(ctx, run.RunID, run.SessionID, RunFailed))
	ended := h.clock.Now()
	once := createProgressWatch(t, h, "last instant", nil, awaitstore.Condition{Kind: "timer", At: ended.Add(time.Minute).Format(time.RFC3339Nano)})
	h.clock.Advance(time.Minute)
	testutil.FailErr(t, "fire", h.store.AdvanceDue(ctx))
	newest := h.dispatched[len(h.dispatched)-1]
	paused, err := h.engine.Pause(ctx, h.ownerID, h.projectID, once.WatchID, once.Revision)
	testutil.FailErr(t, "pause in flight", err)
	_, err = h.engine.Resume(ctx, h.ownerID, h.projectID, once.WatchID, paused.Revision)
	testutil.FailErr(t, "resume in flight", err)
	testutil.FailErr(t, "finish one shot", h.engine.SettleRunByID(ctx, newest.RunID, newest.SessionID, RunCompleted))
	reopenProgressStore(t, h)
	all := inspect(ended.Add(-time.Nanosecond))
	if len(all) != 2 || all[0].WatchID != once.WatchID || all[0].WatchState != "completed" || all[1].Status != "failed" || all[1].WatchState != "deleted" {
		t.Fatalf("reloaded outcomes=%+v", all)
	}
	if got := inspect(ended); len(got) != 1 || got[0].WatchID != once.WatchID {
		t.Fatalf("exact window boundary=%+v", got)
	}
	rows, err := h.db.QueryContext(ctx, "SELECT entity_revision,data_json FROM event_outbox WHERE topic='watch_run.updated' AND facet=? ORDER BY id", run.RunID)
	testutil.FailErr(t, "run stream", err)
	defer func() { _ = rows.Close() }()
	var previous int64
	seen := map[string]bool{}
	for rows.Next() {
		var body string
		var seq int64
		testutil.FailErr(t, "event row", rows.Scan(&seq, &body))
		var event wire.WatchRunEvent
		testutil.FailErr(t, "decode event", json.Unmarshal([]byte(body), &event))
		if seq <= previous || event.Run.Sequence != seq || int64(event.Revision) != seq || event.RunID != run.RunID {
			t.Fatal(event)
		}
		previous = seq
		seen[event.Run.Status] = true
	}
	testutil.FailErr(t, "read events", rows.Err())
	for _, state := range []string{"pending", "queued", "running", "waiting_for_owner", "failed"} {
		if !seen[state] {
			t.Fatalf("missing %s transition", state)
		}
	}
	if previous != all[1].Sequence {
		t.Fatal("snapshot differs from final event")
	}
	h.clock.Advance(CompletedRetentionWindow / 2)
	testutil.FailErr(t, "first sweep", h.store.AdvanceDue(ctx))
	if progressRegistration(t, h, once).Lifecycle.State != StateCompleted {
		t.Fatal("retired within retention window")
	}
	h.clock.Advance(CompletedRetentionWindow / 2)
	testutil.FailErr(t, "next sweep", h.store.AdvanceDue(ctx))
	var retired int
	testutil.FailErr(t, "retired tombstone", h.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM event_outbox WHERE topic='watch.updated' AND facet=? AND json_extract(data_json,'$.action')='deleted'", once.WatchID).Scan(&retired))
	if retired != 1 {
		t.Fatalf("published %d retirement tombstones", retired)
	}
}

func TestWH08HistoryCursorAndFractionalTies(t *testing.T) {
	ctx := t.Context()
	h := newWW07StandingHarness(t, time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC))
	first, other := claimWatch(t, h, "first"), claimWatch(t, h, "other")
	foreign := manualClaim(t, h, other)
	const count = 53
	var expected []string
	for i := range count {
		id := fmt.Sprintf("00000000-0000-4000-8000-%012d", i)
		instant := h.clock.Now().Add(time.Duration(i/24) * time.Nanosecond).Format(time.RFC3339Nano)
		_, err := h.db.ExecContext(ctx, `INSERT INTO watch_runs(run_id,watch_id,project_id,run_key,status,scheduled_for,created_at,ended_at)
 VALUES(?,?,?,?,'missed',?,?,?)`, id, first.WatchID, h.projectID, "timer:"+id, instant, instant, instant)
		testutil.FailErr(t, "seed tied outcomes", err)
		expected = append(expected, id)
	}
	cursor := ""
	for {
		page, next, err := h.engine.ListRuns(ctx, h.projectID, first.WatchID, cursor, 20)
		testutil.FailErr(t, "seek page", err)
		for _, run := range page {
			if len(expected) == 0 || expected[len(expected)-1] != run.RunID {
				t.Fatalf("out of order=%+v", run)
			}
			expected = expected[:len(expected)-1]
		}
		if next == "" {
			break
		}
		if next == cursor || len(page) != 20 {
			t.Fatal("cursor did not advance")
		}
		cursor = next
	}
	if len(expected) > 0 {
		t.Fatalf("missing %v", expected)
	}
	for _, after := range []string{foreign.RunID, uuid.NewString()} {
		var invalid *ValidationError
		if _, _, err := h.engine.ListRuns(ctx, h.projectID, first.WatchID, after, 20); !errors.As(err, &invalid) || invalid.Field != "cursor" {
			t.Fatalf("invalid cursor=%v", err)
		}
	}
}

func TestWH08OwnerRetirementAndExpiryPublishOnce(t *testing.T) {
	ctx := t.Context()
	base := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	s, clock, owner := openWW04ManualStore(t, base)
	s.SetEventOutbox(eventoutbox.New(s.db, nil))
	var handles []string
	for i, name := range []string{"first", "second"} {
		reg, err := s.Register(ctx, RegisterRequest{Owner: owner, Delivery: DeliveryCollect, ExpiresAt: base.Add(time.Duration(i+1) * time.Hour), Conditions: []awaitstore.Condition{{Kind: "next_worker_done", Handles: []string{name}}}})
		testutil.FailErr(t, "register", err)
		handles = append(handles, reg.Handle)
	}
	clock.Advance(time.Hour)
	_, err := s.SelectOrPark(ctx, SelectRequest{Owner: owner, Handles: handles})
	testutil.FailErr(t, "select expired", err)
	_, err = s.db.ExecContext(ctx, "CREATE TRIGGER reject_retire BEFORE INSERT ON event_outbox BEGIN SELECT RAISE(ABORT,'outbox full'); END")
	testutil.FailErr(t, "fail outbox", err)
	if err = s.RetireOwner(ctx, owner); err == nil {
		t.Fatal("retired despite failed outbox")
	}
	live, err := s.Inspect(ctx, owner, handles[1])
	testutil.FailErr(t, "inspect rollback", err)
	if live.State != StateLive {
		t.Fatal(live)
	}
	_, err = s.db.ExecContext(ctx, "DROP TRIGGER reject_retire")
	testutil.FailErr(t, "restore outbox", err)
	for range 2 {
		testutil.FailErr(t, "retire", s.RetireOwner(ctx, owner))
	}
	rows, err := s.db.QueryContext(ctx, "SELECT data_json FROM event_outbox WHERE topic='watch.updated' ORDER BY id")
	testutil.FailErr(t, "event stream", err)
	defer func() { _ = rows.Close() }()
	var outcomes []string
	for rows.Next() {
		var body string
		var ev wire.WatchEvent
		testutil.FailErr(t, "body", rows.Scan(&body))
		testutil.FailErr(t, "decode", json.Unmarshal([]byte(body), &ev))
		if agent := ev.Watch.AgentWatch; agent.State == string(StateTerminal) {
			outcomes = append(outcomes, agent.TerminalOutcome)
		}
	}
	testutil.FailErr(t, "stream", rows.Err())
	if len(outcomes) != 2 || outcomes[0] != string(OutcomeExpired) || outcomes[1] != string(OutcomeCanceled) {
		t.Fatal(outcomes)
	}
	reg, err := GetSessionAgentWatch(ctx, s, owner.SessionID, handles[1])
	testutil.FailErr(t, "read retired watch", err)
	_, err = s.db.ExecContext(ctx, "UPDATE watch_registrations SET final_receipt_json='[]' WHERE watch_id=?", reg.WatchID)
	testutil.FailErr(t, "seed unreadable receipt", err)
	if _, err := AgentWatchToWire(ctx, s, reg); err == nil {
		t.Fatal("unreadable receipt omitted from successful response")
	}
}

func TestWatchRunEvidenceFollowsProjectLifetime(t *testing.T) {
	ctx := t.Context()
	h := newWW07StandingHarness(t, time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC))
	h.store.SetEventOutbox(eventoutbox.New(h.db, nil))
	sw := claimWatch(t, h, "history")
	run := manualClaim(t, h, sw)
	for _, query := range []string{
		"INSERT INTO watch_run_workers(job_id,run_id) VALUES('worker',?)",
		"INSERT INTO watch_run_charges(call_id,run_id,estimated_nano_usd,missing) VALUES('call',?,12,0)",
		"INSERT INTO watch_run_invocations(session_id,tool_call_id,run_id) VALUES('chat-1','invocation',?)",
	} {
		_, err := h.db.ExecContext(ctx, query, run.RunID)
		testutil.FailErr(t, "bind accounting evidence", err)
	}
	testutil.FailErr(t, "settle", h.engine.SettleRunByID(ctx, run.RunID, run.SessionID, RunCompleted))
	testutil.FailErr(t, "delete watch", h.engine.Delete(ctx, h.ownerID, h.projectID, sw.WatchID, sw.Revision))
	check := func(want int) {
		t.Helper()
		var sequences, runs, workers, charges, invocations int
		err := h.db.QueryRowContext(ctx, `SELECT
			(SELECT COUNT(*) FROM watch_project_sequences WHERE project_id=?1),
			(SELECT COUNT(*) FROM watch_runs WHERE run_id=?2),
			(SELECT COUNT(*) FROM watch_run_workers WHERE run_id=?2),
			(SELECT COUNT(*) FROM watch_run_charges WHERE run_id=?2),
			(SELECT COUNT(*) FROM watch_run_invocations WHERE run_id=?2)`, h.projectID, run.RunID).Scan(&sequences, &runs, &workers, &charges, &invocations)
		testutil.FailErr(t, "read evidence", err)
		if sequences != want || runs != want || workers != want || charges != want || invocations != want {
			t.Fatalf("want %d per table, got sequences=%d runs=%d workers=%d charges=%d invocations=%d", want, sequences, runs, workers, charges, invocations)
		}
	}
	check(1)
	_, err := h.db.ExecContext(ctx, "DELETE FROM projects WHERE id=?", h.projectID)
	testutil.FailErr(t, "delete project", err)
	check(0)
}

func TestActiveRunProjectionMatchesSharedCrossLanguageCases(t *testing.T) {
	t.Parallel()
	raw, err := os.ReadFile(filepath.Join("..", "..", "..", "schemas", "fixtures", "watch-active-run-cases.json"))
	testutil.FailErr(t, "read shared watch active run cases", err)
	var fixture struct {
		Cases []struct {
			Name string `json:"name"`
			Runs []struct {
				RunID       string  `json:"run_id"`
				Status      string  `json:"status"`
				ScheduledAt string  `json:"scheduled_at"`
				CreatedAt   string  `json:"created_at"`
				EndedAt     *string `json:"ended_at"`
			} `json:"runs"`
			ExpectedActiveRunID *string `json:"expected_active_run_id"`
		} `json:"cases"`
	}
	testutil.FailErr(t, "decode shared watch active run cases", json.Unmarshal(raw, &fixture))
	if len(fixture.Cases) == 0 {
		t.Fatal("shared watch active run fixture must not be empty")
	}
	for _, tc := range fixture.Cases {
		t.Run(tc.Name, func(t *testing.T) {
			t.Parallel()
			runs := make([]WatchRun, 0, len(tc.Runs))
			for _, r := range tc.Runs {
				sched, sErr := time.Parse(time.RFC3339Nano, r.ScheduledAt)
				testutil.FailErr(t, "parse scheduled_at", sErr)
				created, cErr := time.Parse(time.RFC3339Nano, r.CreatedAt)
				testutil.FailErr(t, "parse created_at", cErr)
				var ended *time.Time
				if r.EndedAt != nil {
					e, eErr := time.Parse(time.RFC3339Nano, *r.EndedAt)
					testutil.FailErr(t, "parse ended_at", eErr)
					ended = &e
				}
				runs = append(runs, WatchRun{
					RunID:        r.RunID,
					Status:       WatchRunStatus(r.Status),
					ScheduledFor: sched.UTC(),
					CreatedAt:    created.UTC(),
					EndedAt:      ended,
				})
			}
			reversed := slices.Clone(runs)
			slices.Reverse(reversed)
			for _, input := range [][]WatchRun{runs, reversed} {
				active := StandingWatchToWire(StandingWatch{}, input).ActiveRun
				if tc.ExpectedActiveRunID == nil {
					if active != nil {
						t.Fatalf("expected nil active_run, got %+v", active)
					}
					continue
				}
				if active == nil || active.RunID != *tc.ExpectedActiveRunID {
					t.Fatalf("expected active_run %q, got %+v", *tc.ExpectedActiveRunID, active)
				}
			}
		})
	}
}
