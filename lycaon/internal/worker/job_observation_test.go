package worker

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

type distinctAdmissions map[string]bool

func (a distinctAdmissions) WithTaskAdmission(_ context.Context, task api.WorkerTask, claim func() error) error {
	if a[task.ParentSessionID] {
		return errors.New("reselected a dependent before considering the other session")
	}
	a[task.ParentSessionID] = true
	return claim()
}

func TestUnreadableDependencyDoesNotBlockAnotherSession(t *testing.T) {
	for name, damage := range map[string]string{
		"scope":  `scope_json = '{"mode":"read","paths":42}'`,
		"result": `result_json = '{"status":"complete","summary":42}'`,
	} {
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			q := newTestQueue(t, 4, testdbseed.DefaultProjectID, "parent", "other")
			id := enqueueCancellationWorker(t, q)
			won, err := q.Complete(ctx, claimCancellationWorker(t, q), api.WorkerResult{Status: "complete"})
			if !won || err != nil {
				t.Fatalf("complete producer = %v, %v", won, err)
			}
			for _, task := range []api.WorkerTask{
				{ID: "dependent", ParentSessionID: "parent", AfterWorkers: []string{id}},
				{ID: "independent", ParentSessionID: "other"},
			} {
				task.ProjectID, task.AgentType, task.Status = testdbseed.DefaultProjectID, "implementer", api.WorkerStatusPending
				task.Prompt, task.Brief, task.ExecutionTarget = "work", "work", api.ExecutionTargetLocal
				testutil.FailErr(t, "insert pending job", q.store.InsertTask(ctx, task))
			}
			_, err = q.db.ExecContext(ctx, "UPDATE worker_jobs SET "+damage+" WHERE id = ?", id)
			testutil.FailErr(t, "damage producer", err)
			task, err := q.store.ClaimNext(ctx, ClaimRequest{ClaimedBy: "fixture"}, 4, distinctAdmissions{})
			testutil.FailErr(t, "claim in another session", err)
			if task.ID != "independent" {
				t.Fatalf("claimed %s before repair", task.ID)
			}
			var attempts int
			testutil.FailErr(t, "count attempts", q.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM worker_attempts WHERE worker_job_id = 'dependent'`).Scan(&attempts))
			if attempts != 0 {
				t.Fatalf("recorded %d attempts before repair", attempts)
			}
			_, err = q.db.ExecContext(ctx, `UPDATE worker_jobs SET scope_json = '{"mode":"read"}', result_json = '{"status":"complete"}' WHERE id = ?`, id)
			testutil.FailErr(t, "repair producer", err)
			if got := claimCancellationWorker(t, q); got.ID != "dependent" || got.Attempt != 1 {
				t.Fatalf("after repair claimed %+v", got)
			}
		})
	}
}

func TestOnlyKnownHeldQuestionsAreDelivered(t *testing.T) {
	for _, raw := range []string{"null", `{"status":42}`, `[]`} {
		t.Run(raw, func(t *testing.T) {
			ctx := t.Context()
			q := newTestQueue(t, 4, testdbseed.DefaultProjectID, "parent")
			id := enqueueCancellationWorker(t, q)
			healthy := enqueueCancellationWorker(t, q)
			_, err := q.db.ExecContext(ctx, `UPDATE worker_jobs SET status='held', result_json = CASE WHEN id=? THEN ? ELSE '{"status":"needs_decision"}' END`, id, raw)
			testutil.FailErr(t, "hold both jobs", err)
			poller, view := tellingPoller(q)
			read := func() ([]api.WorkerTask, error) {
				return q.ParentReads.ListPendingOutcomesForParent(ctx, testdbseed.DefaultProjectID, "parent")
			}
			listed, err := read()
			if len(listed) != 1 || listed[0].ID != healthy || (raw != "null" && !db.IsDamaged(err)) || (raw == "null" && err != nil) {
				t.Errorf("parent list = %+v, %v", listed, err)
			}
			testutil.FailErr(t, "deliver known question", poller.deliverPendingOutcomes(ctx))
			if !slices.Equal(view.told, []string{healthy}) {
				t.Fatalf("delivered before repair = %v", view.told)
			}
			_, err = q.db.ExecContext(ctx, `UPDATE worker_jobs SET result_json = '{"status":"needs_decision"}' WHERE id = ?`, id)
			testutil.FailErr(t, "restore question", err)
			listed, err = read()
			testutil.FailErr(t, "read after repair", err)
			if len(listed) != 1 || listed[0].ID != id {
				t.Fatalf("parent after repair = %+v", listed)
			}
			for range 2 {
				testutil.FailErr(t, "deliver repaired question", poller.deliverPendingOutcomes(ctx))
			}
			if !slices.Equal(view.told, []string{healthy, id}) {
				t.Fatalf("delivered after repair = %v", view.told)
			}
		})
	}
}

func TestUnreadableReportCannotExposeOlderAcceptance(t *testing.T) {
	ctx := t.Context()
	q := newTestQueue(t, 1, testdbseed.DefaultProjectID, "parent", "child")
	id := enqueueCancellationWorker(t, q)
	testutil.FailErr(t, "bind child", q.SetChildSessionID(ctx, id, "child"))
	acceptReport(t, q, id, "child")
	testdbseed.InsertSessionEntry(t, q.db, "later-entry", "child", 2)
	_, err := q.db.ExecContext(ctx, `INSERT INTO messages (id, entry_id, session_id, role, content, origin, authority, trust_tier, worker_job_id, tool_result_json, seq, ord, ts)
		SELECT 'later', 'later-entry', session_id, role, content, origin, authority, trust_tier, worker_job_id, '[]', 2, 2, ts FROM messages WHERE id='report'`)
	testutil.FailErr(t, "insert damaged later result", err)
	queries := db.New(q.db)
	if result, _, err := latestAcceptedReport(ctx, queries, id); !db.IsDamaged(err) || result != nil {
		t.Fatalf("latest accepted report = %+v, %v", result, err)
	}
	_, err = q.db.ExecContext(ctx, `UPDATE messages SET tool_result_json='{"tool":"read","outcome":"completed"}' WHERE id='later'`)
	testutil.FailErr(t, "restore unrelated tool result", err)
	result, _, err := latestAcceptedReport(ctx, queries, id)
	testutil.FailErr(t, "read accepted report", err)
	if result == nil || result.WorkerID != id {
		t.Fatalf("recovered acceptance = %+v", result)
	}
}
