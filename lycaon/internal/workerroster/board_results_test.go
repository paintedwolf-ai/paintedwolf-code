package workerroster_test

import (
	"encoding/json"
	"testing"

	"github.com/lycaon/lycaon/internal/board"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/session/workercompletion"
	"github.com/lycaon/lycaon/internal/session/workeroutcomes"
	"github.com/lycaon/lycaon/internal/testdbseed"
	repotest "github.com/lycaon/lycaon/internal/testsetup/repoinfo"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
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
	builder := &board.SnapshotBuilder{Tasks: reader, Repo: repotest.NewProvider(t), NamedWorkers: f.source.Board, OverlayMergePlan: f.source.MergePlan}
	reg := tools.NewDefaultRegistry()
	testutil.FailErr(t, "register", board.RegisterBoardTools(reg, board.ToolDeps{Builder: builder, ChangedSummary: changedSummaries.Summary}))
	dir := t.TempDir()
	read := func(want string, n int) *api.ChangedPathSummary {
		t.Helper()
		tasks, err := reader.ListBySession(ctx, "", "coord")
		testutil.FailErr(t, "load jobs", err)
		plan, err := f.source.MergePlan(ctx, "coord", tasks)
		testutil.FailErr(t, "select open result", err)
		if len(plan.Entries) != 1 || plan.Entries[0].OverlayID != want || len(plan.Entries[0].ChangedPaths) != n {
			t.Fatalf("selection %+v", plan)
		}
		raw, err := reg.Run(ctx, "pack_board", nil, tools.ToolContext{Identity: tools.InvocationIdentity{SessionID: "coord", ProjectID: testdbseed.DefaultProjectID}, Source: tools.InvocationSource{Roots: []projectroot.RootRef{{ID: "r1", Label: "root", Path: dir, IsPrimary: true}}, ActiveRootID: "r1"}})
		testutil.FailErr(t, "pack board", err)
		var view struct {
			Workers []struct {
				Changed *api.ChangedPathSummary `json:"changed"`
			} `json:"workers"`
			Plan struct {
				Entries []struct {
					Handle  string                  `json:"overlay_id"`
					Changed *api.ChangedPathSummary `json:"changed"`
				} `json:"entries"`
			} `json:"overlay_merge_plan"`
		}
		testutil.FailErr(t, "decode", json.Unmarshal([]byte(raw), &view))
		if len(view.Plan.Entries) != 1 || view.Plan.Entries[0].Handle != want {
			t.Fatalf("entries %+v", view.Plan)
		}
		if len(view.Workers) != 1 || view.Workers[0].Changed == nil || view.Workers[0].Changed.Files != 1 || view.Workers[0].Changed.Directories != 0 {
			t.Fatalf("latest worker job lost its own summary: %+v", view.Workers)
		}
		return view.Plan.Entries[0].Changed
	}
	if got := read("result-second", 2); got != nil {
		t.Errorf("single-round summary for carried changes: %+v", got)
	}
	_, err = f.records.SetChange(ctx, f.coord, workerrecords.Op{ID: "shelve-second"}, "result-second", workerrecords.Change{State: workerrecords.ChangeShelved, ShelveReason: "later"})
	testutil.FailErr(t, "shelve", err)
	if got := read("result-first", 1); got == nil || got.Directories != 1 || got.Files != 0 {
		t.Errorf("first job has a stored directory summary, got %+v", got)
	}
	changedSummaries.Forget("first")
	if got := read("result-first", 1); got != nil {
		t.Errorf("summary invented after cache eviction: %+v", got)
	}
}
