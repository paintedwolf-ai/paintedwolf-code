package worker

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/worker/jobstate"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestBlockedPrerequisitesNotifyOncePerJob(t *testing.T) {
	f := newWorkerToolsFixture(t)
	f.deliver(t, "original")
	f.deliverWith(t, "latest", "latest-checkpoint")
	ctx := t.Context()
	testutil.FailErr(t, "insert consumer", f.queue.store.InsertTask(ctx, api.WorkerTask{
		ID: "consumer", ProjectID: testdbseed.DefaultProjectID, ParentSessionID: "coord",
		AgentType: "repo-researcher", Status: api.WorkerStatusPending, ExecutionTarget: api.ExecutionTargetLocal,
		Prompt: "consume", Brief: "consume", AfterWorkers: []string{"original"},
	}))
	type notice struct{ parent, consumer, producer, blocking, reason string }
	var got []notice
	queries := db.New(f.db)
	unavailable := true
	refused := true
	b := &BlockedPrerequisites{
		List: func(ctx context.Context, consumerID string) ([]db.WorkerPrerequisiteStatesRow, error) {
			if unavailable {
				unavailable = false
				return nil, errors.New("database unavailable")
			}
			return queries.WorkerPrerequisiteStates(ctx, consumerID)
		},
		Notify: func(_ context.Context, parent, consumer, producer, blocking, reason string) error {
			if refused {
				refused = false
				return errors.New("not recorded")
			}
			got = append(got, notice{parent, consumer, producer, blocking, reason})
			return nil
		},
	}
	entries := errorEntries(t, "latest")
	for _, step := range []struct {
		result string
		status string
		logs   int
		state  api.WorkerDependencyState
	}{
		{`[]`, "rejected", 1, api.WorkerDependencyStateUnreadable},
		{`{"status":"complete"}`, "merged", 1, api.WorkerDependencyStateReady},
		{`{"status":"unknown"}`, "rejected", 2, api.WorkerDependencyStateUnreadable},
		{`{"status":"complete"}`, "merged", 2, api.WorkerDependencyStateReady},
		{`{"summary":42}`, "rejected", 3, api.WorkerDependencyStateUnreadable},
	} {
		_, err := f.db.ExecContext(ctx, `UPDATE worker_jobs SET scope_json='{"mode":"write"}', result_json=?, merge_status=? WHERE id='latest'`, step.result, step.status)
		testutil.FailErr(t, "set latest state", err)
		task, found, err := f.queue.reads.ReadTask(ctx, "consumer")
		if err != nil || !found || len(task.Dependencies) != 1 || task.Dependencies[0].State != step.state {
			t.Fatalf("read dependent after %s: %+v, %v", step.result, task, err)
		}
		if api.PrerequisitesReady(task) != (step.state == api.WorkerDependencyStateReady) {
			t.Fatalf("readiness disagrees with %+v", task.Dependencies)
		}
		if step.state != api.WorkerDependencyStateReady {
			if claim, err := f.queue.ClaimNext(ctx, ClaimRequest{}); !errors.Is(err, jobstate.ErrUnreadableAssignment) || claim != nil {
				t.Fatalf("claim after %s: %+v, %v", step.result, claim, err)
			}
		}
		for range 3 {
			b.Check(ctx)
		}
		if len(got) != 0 || entries() != step.logs {
			t.Fatalf("latest %s: notices=%v damage reports=%d", step.result, got, entries())
		}
	}
	_, err := f.db.ExecContext(ctx, `UPDATE worker_jobs SET result_json=CASE id WHEN 'original' THEN '[]' ELSE '{"status":"complete"}' END WHERE id IN ('original','latest')`)
	testutil.FailErr(t, "repair latest and damage original", err)
	for range 2 {
		b.Check(ctx)
	}
	if len(got) != 1 || got[0] != (notice{"coord", "consumer", "original", "latest", "rejected"}) {
		t.Fatalf("notices = %+v", got)
	}
}

// A block that clears, moves to a later round of the producer, or changes its reason raises a
// notice of its own.
func TestBlockedPrerequisitesNotifyAgainForEachNewBlock(t *testing.T) {
	type notice struct{ consumer, blocking, reason string }
	var got []notice
	var current []db.WorkerPrerequisiteStatesRow
	b := &BlockedPrerequisites{
		List: func(context.Context, string) ([]db.WorkerPrerequisiteStatesRow, error) {
			return current, nil
		},
		Notify: func(_ context.Context, _, consumer, _, blocking, reason string) error {
			got = append(got, notice{consumer, blocking, reason})
			return nil
		},
	}
	row := func(consumer, blocking string, closed bool) db.WorkerPrerequisiteStatesRow {
		out := db.WorkerPrerequisiteStatesRow{
			ConsumerID: consumer, ParentSessionID: db.NullString("coord"), WorkerID: "worker", ID: "producer", CurrentJobID: blocking,
			Status: string(api.WorkerStatusComplete), ResultJson: db.NullString(`{"status":"complete"}`), LatestChangedState: "rejected",
		}
		if closed {
			out.ClosedAt = db.NullString("2026-01-02T03:04:05Z")
		}
		return out
	}
	for _, rows := range [][]db.WorkerPrerequisiteStatesRow{
		{row("consumer-1", "round-1", false)},
		{row("consumer-1", "round-2", false)},
		nil,
		{row("consumer-1", "round-2", true), row("consumer-2", "round-2", true)},
	} {
		current = rows
		for range 2 {
			b.Check(t.Context())
		}
	}
	want := []notice{{"consumer-1", "round-1", "rejected"}, {"consumer-1", "round-2", "rejected"}, {"consumer-1", "round-2", "closed"}, {"consumer-2", "round-2", "closed"}}
	if !slices.Equal(got, want) {
		t.Fatalf("notices = %+v, want %+v", got, want)
	}
}
