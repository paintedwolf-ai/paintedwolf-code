package worker

import (
	"errors"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestWorkerJobFileListIntegrity(t *testing.T) {
	ctx := t.Context()
	database := testdbfixture.Open(t, "files.db")
	testdbseed.InsertSession(t, database, "parent", testdbseed.DefaultProjectID)
	q := NewSQLServices(database, 4).Queue
	task := api.WorkerTask{
		ParentSessionID: "parent", ProjectID: testdbseed.DefaultProjectID,
		AgentType: "implementer", Prompt: "first", Brief: "First", Files: []string{"file", " "},
	}
	var invalid *workerrecords.TextListError
	if _, err := q.Enqueue(ctx, task); !errors.As(err, &invalid) || invalid.Index != 1 {
		t.Errorf("enqueue invalid files: %v", err)
	}
	task.Files = []string{" good "}
	id, err := q.Enqueue(ctx, task)
	testutil.FailErr(t, "enqueue good files", err)
	if row, ok := q.Get(id); !ok || !slices.Equal(row.Files, []string{"good"}) {
		t.Errorf("files after admission %+v", row)
	}
	store := func(raw any) {
		t.Helper()
		_, err := database.ExecContext(ctx, "UPDATE worker_jobs SET files_json=? WHERE id=?", raw, id)
		testutil.FailErr(t, "set files", err)
	}
	for _, raw := range []any{nil, "", "null", "[]"} {
		store(raw)
		if row, ok, err := q.ReadTask(ctx, id); err != nil || !ok || len(row.Files) != 0 {
			t.Fatalf("read absent %v: %+v %v", raw, row, err)
		}
	}
	claim := ClaimRequest{ClaimedBy: "test", ExecutionTarget: api.ExecutionTargetLocal}
	for _, raw := range []string{`["first",null]`, `["first"," "]`, `["first",7]`} {
		store(raw)
		if _, err := q.Branches.ClaimWorkerBranch(ctx, id); !errors.Is(err, db.ErrDamaged) {
			t.Fatalf("branch claim for %s: %v", raw, err)
		}
		if _, err := q.ClaimNext(ctx, claim); !errors.Is(err, ErrNoPendingJobs) {
			t.Fatalf("queue claim for %s: %v", raw, err)
		}
	}
	store(`["fixed"]`)
	row, err := q.ClaimNext(ctx, claim)
	testutil.FailErr(t, "claim repaired worker", err)
	if !slices.Equal(row.Files, []string{"fixed"}) || row.Attempt != 1 {
		t.Fatalf("repaired task %+v", row)
	}
}

func TestContinuationPreservesJobFilesApartFromScope(t *testing.T) {
	for _, tc := range []struct {
		name, plan, job string
		want            []string
	}{
		{"explicit", `["plan.go"]`, `["chosen.go"]`, []string{"chosen.go"}},
		{"empty", `["plan.go"]`, `[]`, nil},
		{"unplanned", `[]`, `["chosen.go"]`, []string{"chosen.go"}},
		{"planned", `["plan.go"]`, `["plan.go"]`, []string{"plan.go"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newWorkerToolsFixture(t)
			f.deliver(t, "job-1")
			_, err := f.db.ExecContext(t.Context(), "UPDATE workers SET files_json=? WHERE id=?", tc.plan, f.workerID)
			testutil.FailErr(t, "plan files", err)
			_, err = f.db.ExecContext(t.Context(), `UPDATE worker_jobs SET files_json=?, scope_json='{"mode":"read","paths":["docs"]}' WHERE id='job-1'`, tc.job)
			testutil.FailErr(t, "job files", err)
			_, err = f.run(t, InstructWorkerTool, "continue", map[string]any{"worker": "surveyor", "instructions": "go on"})
			testutil.FailErr(t, "continue", err)
			next, ok := f.queue.Get(latestJob(t, f.db))
			if !ok || next.ID == "job-1" || !slices.Equal(next.Files, tc.want) || !slices.Equal(next.EffectiveScope().Paths, []string{"docs"}) {
				t.Fatalf("continuation %+v, want files %v and docs scope", next, tc.want)
			}
		})
	}
}
