package watch

import (
	"encoding/json"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/google/uuid"
	awaitstore "github.com/lycaon/lycaon/internal/await"
	"github.com/lycaon/lycaon/internal/eventoutbox"
	"github.com/lycaon/lycaon/internal/testutil"
	wire "github.com/lycaon/lycaon/pkg/api"
)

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
