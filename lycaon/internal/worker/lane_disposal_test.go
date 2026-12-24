package worker

import (
	"encoding/json"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/pkg/api"
)

func (f *workerToolsFixture) changeStates(t *testing.T) map[string]workerrecords.Disposition {
	t.Helper()
	ds, err := f.Records.Dispositions(t.Context(), f.Coord, f.WorkerID)
	testutil.FailErr(t, "dispositions", err)
	out := map[string]workerrecords.Disposition{}
	for _, d := range ds {
		out[d.ResultID] = d
	}
	return out
}

// Shelving a result sets aside the earlier pending changes its lane carried.
func TestShelvingCarriesEarlierPendingChanges(t *testing.T) {
	f := NewWorkerToolsFixture(t)
	f.DeliverWith(t, "job-1", "checkpoint-1")
	f.DeliverWith(t, "job-2", "")
	f.DeliverWith(t, "job-3", "checkpoint-3")
	_, err := f.run(t, ShelveOverlayTool, "call-shelve", map[string]any{"overlay_id": "result-job-3", "reason": "later"})
	testutil.FailErr(t, "shelve", err)
	states := f.changeStates(t)
	for _, id := range []string{"result-job-1", "result-job-3"} {
		if states[id].ChangeState != workerrecords.ChangeShelved || states[id].AccountedAt == "" {
			t.Fatalf("%s = %+v", id, states[id])
		}
	}
	if _, ok := states["result-job-2"]; ok {
		t.Fatalf("a round without changes was shelved: %+v", states["result-job-2"])
	}
}

func (f *workerToolsFixture) claimRound(t *testing.T, jobID string) *api.WorkerTask {
	t.Helper()
	testutil.FailErr(t, "insert job", f.Queue.store.InsertTask(t.Context(), api.WorkerTask{
		ID: jobID, ProjectID: testdbseed.DefaultProjectID, ParentSessionID: "coord", ChildSessionID: "child",
		AgentType: "implementer", Status: api.WorkerStatusPending, ExecutionTarget: api.ExecutionTargetLocal,
		Prompt: "fix", Brief: "fix", Scope: &api.TaskScope{Mode: api.TaskScopeModeWrite},
	}))
	_, err := f.Records.AdmitRound(t.Context(), f.Coord, workerrecords.Op{ID: "admit-" + jobID}, f.WorkerID, workerrecords.RoundSpec{JobID: jobID, ExecutionTarget: "local"})
	testutil.FailErr(t, "admit", err)
	claimed, err := f.Queue.store.ClaimNext(t.Context(), ClaimRequest{ProjectID: testdbseed.DefaultProjectID, ExecutionTarget: api.ExecutionTargetLocal}, 0, nil)
	testutil.FailErr(t, "claim", err)
	if claimed == nil || claimed.ID != jobID {
		t.Fatalf("claimed %+v, want %s", claimed, jobID)
	}
	return claimed
}

// A write round that fails or is stopped keeps the changes its branch
// published under its result, which then admits the change tools; one
// without changes is aborted.
func TestEndedRoundsKeepTheirChanges(t *testing.T) {
	f := NewWorkerToolsFixture(t)
	claimed := f.claimRound(t, "job-1")
	won, err := f.Queue.store.FailJob(t.Context(), claimed, "limit", nil, nil, "checkpoint-1", "")
	if err != nil || !won {
		t.Fatalf("fail: won=%v err=%v", won, err)
	}
	testutil.FailErr(t, "mark job-1 delivered", f.Queue.MarkOutcomeDelivered(t.Context(), "job-1"))
	if task, ok := f.Queue.reads.Get("job-1"); !ok || task.MergeStatus != api.WorkerMergeStatusPending {
		t.Fatalf("failed round = %+v", task)
	}
	var resultID string
	testutil.FailErr(t, "read result", f.DB.QueryRowContext(t.Context(), `SELECT id FROM worker_results WHERE worker_job_id = 'job-1'`).Scan(&resultID))
	_, err = f.run(t, ShelveOverlayTool, "call-shelve", map[string]any{"overlay_id": resultID, "reason": "later"})
	testutil.FailErr(t, "shelve the failed round's changes", err)

	f.claimRound(t, "job-2")
	won, err = f.Queue.store.CancelJob(t.Context(), "job-2", nil, "checkpoint-2")
	if err != nil || !won {
		t.Fatalf("cancel: won=%v err=%v", won, err)
	}
	testutil.FailErr(t, "mark job-2 delivered", f.Queue.MarkOutcomeDelivered(t.Context(), "job-2"))
	rounds, err := f.Records.Rounds(t.Context(), f.Coord, f.WorkerID)
	testutil.FailErr(t, "rounds", err)
	if len(rounds) != 2 || rounds[0].CheckpointID != "checkpoint-1" || rounds[1].CheckpointID != "checkpoint-2" {
		t.Fatalf("rounds = %+v", rounds)
	}
	if task, ok := f.Queue.reads.Get("job-2"); !ok || task.MergeStatus != api.WorkerMergeStatusPending {
		t.Fatalf("stopped round = %+v", task)
	}

	claimed = f.claimRound(t, "job-3")
	won, err = f.Queue.store.FailJob(t.Context(), claimed, "error", nil, nil, "", "")
	if err != nil || !won {
		t.Fatalf("fail without changes: won=%v err=%v", won, err)
	}
	if task, ok := f.Queue.reads.Get("job-3"); !ok || task.MergeStatus != api.WorkerMergeStatusAborted {
		t.Fatalf("round without changes = %+v", task)
	}
}

// worker_history returns per-result admitted operations matching workerstate.DeriveResult.
func TestWorkerHistoryIncludesPerResultOperations(t *testing.T) {
	f := NewWorkerToolsFixture(t)
	f.DeliverWith(t, "job-1", "checkpoint-1")
	// Start round 2 so round 1 is an earlier open result while round 2 is working.
	_, err := f.run(t, InstructWorkerTool, "call-start-2", map[string]any{"worker": "surveyor", "instructions": "continue"})
	testutil.FailErr(t, "start round 2", err)

	raw, err := f.run(t, WorkerHistoryTool, "call-hist", map[string]any{"worker": "surveyor"})
	testutil.FailErr(t, "worker_history", err)
	var out struct {
		Rounds []struct {
			Round      int64    `json:"round"`
			OverlayID  string   `json:"overlay_id"`
			Operations []string `json:"operations"`
		} `json:"rounds"`
	}
	testutil.FailErr(t, "unmarshal history", json.Unmarshal([]byte(raw), &out))
	if len(out.Rounds) < 2 || out.Rounds[0].OverlayID != "result-job-1" {
		t.Fatalf("rounds = %+v", out.Rounds)
	}
	ops := out.Rounds[0].Operations
	if !slices.Contains(ops, "preview") || !slices.Contains(ops, "promote") || !slices.Contains(ops, "review") {
		t.Fatalf("earlier open result while working missing preview/promote/review: %v", ops)
	}
	if slices.Contains(ops, "reject") || slices.Contains(ops, "shelve") {
		t.Fatalf("earlier open result while working admitted reject/shelve: %v", ops)
	}
}
