package workerroster_test

import (
	"encoding/json"
	"testing"

	"github.com/lycaon/lycaon/internal/session/workercompletion"
	"github.com/lycaon/lycaon/internal/session/workeroutcomes"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestBoardSummaryCoversOnlyTheSelectedChanges(t *testing.T) {
	ctx := t.Context()
	f := newFixture(t)
	id := f.worker(t, "builder", "implementer")
	reader := worker.NewSQLServices(f.db, 1).Tasks
	f.source.Reader.Jobs = reader
	changedSummaries := workeroutcomes.NewChangedSummaries()
	f.source.ChangedSummary = changedSummaries.Summary
	f.admit(t, id, "first", api.WorkerStatusRunning)
	settle := func(job string, entry workercompletion.ChangedEntry) {
		t.Helper()
		f.settle(t, id, job, "cp-"+job, []string{entry.Path})
		summary, err := workercompletion.SummarizeChangedEntries([]workercompletion.ChangedEntry{entry}, nil)
		testutil.FailErr(t, "summarize", err)
		result := f.jobs[job].Result
		result.Status = "complete"
		result.ChangeReport.Changed = &summary
		raw, err := json.Marshal(result)
		testutil.FailErr(t, "encode", err)
		_, err = f.db.ExecContext(ctx, `UPDATE worker_jobs SET status='complete',merge_status='pending',result_json=?,completed_at=? WHERE id=?`, string(raw), now(), job)
		testutil.FailErr(t, "complete", err)
		changedSummaries.Put(job, summary)
	}
	settle("first", workercompletion.ChangedEntry{Kind: workercompletion.ChangedEntryKindDirectory, Path: "empty"})
	_, err := f.records.AccountResult(ctx, f.coord, workerrecords.Op{ID: "read"}, "result-first")
	testutil.FailErr(t, "account first", err)
	_, err = f.db.ExecContext(ctx, `INSERT INTO worker_jobs(id,project_id,parent_session_id,child_session_id,agent_type,status,prompt,brief,created_at)
 VALUES ('second',?,'coord','child-builder','implementer','running','p','b',?)`, testdbseed.DefaultProjectID, now())
	testutil.FailErr(t, "insert second", err)
	_, err = f.records.AdmitRound(ctx, f.coord, workerrecords.Op{ID: "start-second"}, id, workerrecords.RoundSpec{JobID: "second", ExecutionTarget: "local", Instruction: "more"})
	testutil.FailErr(t, "start second", err)
	settle("second", workercompletion.ChangedEntry{Kind: workercompletion.ChangedEntryKindFile, Path: "edit.go"})
	read := func(want string, n int) {
		t.Helper()
		tasks, err := reader.ListBySession(ctx, "", "coord")
		testutil.FailErr(t, "load jobs", err)
		plan, err := f.source.MergePlan(ctx, "coord", tasks)
		testutil.FailErr(t, "select open result", err)
		if len(plan.Entries) != 1 || plan.Entries[0].OverlayID != want || len(plan.Entries[0].ChangedPaths) != n {
			t.Fatalf("selection %+v", plan)
		}
		workers, err := f.source.Board(ctx, "coord")
		testutil.FailErr(t, "read workers", err)
		if len(workers) != 1 || workers[0].Changed == nil || workers[0].Changed.Files != 1 || workers[0].Changed.Directories != 0 {
			t.Fatalf("latest worker job lost its own summary: %+v", workers)
		}
	}
	read("result-second", 2)
	_, err = f.records.SetChange(ctx, f.coord, workerrecords.Op{ID: "shelve-second"}, "result-second", workerrecords.Change{State: workerrecords.ChangeShelved, ShelveReason: "later"})
	testutil.FailErr(t, "shelve", err)
	read("result-first", 1)
}
