package worker

import (
	"context"
	"errors"
	"testing"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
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
	type notice struct{ parent, consumer, producer, reason string }
	var got []notice
	queries := db.New(f.db)
	unavailable := true
	b := &BlockedPrerequisites{
		List: func(ctx context.Context, id string) ([]db.WorkerPrerequisiteStatesRow, error) {
			if unavailable {
				unavailable = false
				return nil, errors.New("database unavailable")
			}
			return queries.WorkerPrerequisiteStates(ctx, id)
		},
		Notify: func(_ context.Context, parent, consumer, producer, reason string) {
			got = append(got, notice{parent, consumer, producer, reason})
		},
	}
	entries := errorEntries(t, "latest")
	for _, step := range []struct {
		result string
		status string
		logs   int
	}{
		{`[]`, "rejected", 1},
		{`{"status":"complete"}`, "merged", 1},
		{`{"status":"unknown"}`, "rejected", 2},
		{`{"status":"complete"}`, "merged", 2},
		{`{"summary":42}`, "rejected", 3},
	} {
		_, err := f.db.ExecContext(ctx, `UPDATE worker_jobs SET scope_json='{"mode":"write"}', result_json=?, merge_status=? WHERE id='latest'`, step.result, step.status)
		testutil.FailErr(t, "set latest state", err)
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
	if len(got) != 1 || got[0] != (notice{"coord", "consumer", "latest", "rejected"}) {
		t.Fatalf("notices = %+v", got)
	}
}
