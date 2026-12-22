package worker

import (
	"encoding/json"
	"path/filepath"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/scan/obligation"
	"github.com/lycaon/lycaon/internal/testbaseline"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/pkg/api"
)

// Invariant I26: A review of one result leaves every later result of the
// worker unreviewed, including one that carries it; a landing that carries
// earlier results records them and copies no review.
func TestLandingRecordsCarriedResultsWithoutCopyingReview(t *testing.T) {
	f := newWorkerToolsFixture(t)
	// Round 1 (landed separately), Round 2 (open, will be carried), Round 3 (open, will land and carry round 2).
	f.deliverWith(t, "job-1", "checkpoint-1")
	f.deliverWith(t, "job-2", "checkpoint-2")
	f.deliverWith(t, "job-3", "checkpoint-3")

	// Bind a review specifically to round 2.
	subject, err := f.ops.Review(t.Context(), f.coord, "result-job-2")
	testutil.FailErr(t, "review result-job-2", err)
	if subject.ResultID != "result-job-2" || subject.CheckpointID != "checkpoint-2" {
		t.Fatalf("review subject = %+v, want result-job-2 / checkpoint-2", subject)
	}
	testutil.FailErr(t, "review started", f.ops.ReviewStarted(t.Context(), f.coord, workerrecords.Op{ID: "rev-start-2"}, subject))

	// Create a reviewer worker with its own child session bound to result-job-2 so review evidence exists in worker_rounds.
	_, err = f.db.ExecContext(t.Context(), `INSERT INTO sessions (id, project_id, owner_person_id, posture, status, parent_session_id, agent_type, created_at, activity_at, updated_at, root_session_id, mode)
		VALUES ('child-rev', ?, (SELECT id FROM people WHERE role = 'owner'), 'build', 'idle', 'coord', 'code-reviewer', '2026-01-01T00:00:00Z', '2026-01-01T00:00:00Z', '2026-01-01T00:00:00Z', 'coord', NULL)`, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "insert reviewer child session", err)
	reviewer, err := f.records.CreateWorker(t.Context(), f.coord, workerrecords.Op{ID: "create-rev"}, workerrecords.WorkerSpec{
		Name: "rev-1", AgentType: "code-reviewer", ScopeMode: "read", ChildSessionID: "child-rev",
	})
	testutil.FailErr(t, "create reviewer", err)
	rawSubj, err := json.Marshal(subject)
	testutil.FailErr(t, "marshal review subject", err)
	testutil.FailErr(t, "insert reviewer job", f.queue.store.InsertTask(t.Context(), api.WorkerTask{
		ID: "rev-job-1", ProjectID: testdbseed.DefaultProjectID, ParentSessionID: "coord", ChildSessionID: "child-rev",
		AgentType: "code-reviewer", Status: api.WorkerStatusComplete, ExecutionTarget: api.ExecutionTargetLocal,
		Prompt: "review", Brief: "review",
	}))
	_, err = f.records.AdmitRound(t.Context(), f.coord, workerrecords.Op{ID: "admit-rev"}, reviewer.WorkerID, workerrecords.RoundSpec{
		JobID: "rev-job-1", ExecutionTarget: "local", ReviewSubject: rawSubj,
	})
	testutil.FailErr(t, "admit reviewer round", err)

	// Land round 1 first; nothing earlier to carry.
	projDir := t.TempDir()
	root1 := filepath.Join(testbaseline.DataDir(t, f.db), "worker-branches", "lane.r1")
	bound, err := f.queue.store.SetWorkerWorkspace(t.Context(), "job-1", root1, testbaseline.Durable(t, "root1", f.db, "job-1", projDir))
	if err != nil || !bound {
		t.Fatalf("bind workspace job-1: bound=%v err=%v", bound, err)
	}
	tok1, ok, err := f.queue.store.BeginMergeApply(t.Context(), "job-1")
	if err != nil || !ok {
		t.Fatalf("begin apply job-1: ok=%v err=%v", ok, err)
	}
	var carried1 []string
	testutil.FailErr(t, "commit job-1", f.queue.store.CommitPromotion(t.Context(), "job-1", tok1, PromotionCommit{
		Plan:        obligation.Plan{ID: "lc-1", WorkerJobID: "job-1", CanonicalPath: projDir},
		CarriedJobs: &carried1,
	}))
	if len(carried1) != 0 {
		t.Fatalf("job-1 carried = %v, want empty", carried1)
	}

	// Land round 3; it must carry round 2 and skip already-landed round 1.
	root3 := filepath.Join(testbaseline.DataDir(t, f.db), "worker-branches", "lane.r3")
	bound, err = f.queue.store.SetWorkerWorkspace(t.Context(), "job-3", root3, testbaseline.Durable(t, "root3", f.db, "job-3", projDir))
	if err != nil || !bound {
		t.Fatalf("bind workspace job-3: bound=%v err=%v", bound, err)
	}
	tok3, ok, err := f.queue.store.BeginMergeApply(t.Context(), "job-3")
	if err != nil || !ok {
		t.Fatalf("begin apply job-3: ok=%v err=%v", ok, err)
	}
	var carried3 []string
	testutil.FailErr(t, "commit job-3", f.queue.store.CommitPromotion(t.Context(), "job-3", tok3, PromotionCommit{
		Plan:        obligation.Plan{ID: "lc-3", WorkerJobID: "job-3", CanonicalPath: projDir},
		CarriedJobs: &carried3,
	}))
	if !slices.Equal(carried3, []string{"job-2"}) {
		t.Fatalf("job-3 carried = %v, want [job-2]", carried3)
	}

	// Both result-job-2 and result-job-3 share landed_change_id lc-3, while result-job-1 keeps lc-1.
	ds, err := f.records.Dispositions(t.Context(), f.coord, f.workerID)
	testutil.FailErr(t, "dispositions", err)
	byID := map[string]workerrecords.Disposition{}
	for _, d := range ds {
		byID[d.ResultID] = d
	}
	if byID["result-job-1"].LandedChangeID != "lc-1" || byID["result-job-2"].LandedChangeID != "lc-3" || byID["result-job-3"].LandedChangeID != "lc-3" {
		t.Fatalf("landed_change_ids = r1:%q r2:%q r3:%q", byID["result-job-1"].LandedChangeID, byID["result-job-2"].LandedChangeID, byID["result-job-3"].LandedChangeID)
	}

	// No review record was copied to result-job-3: the only review subject in the DB still targets result-job-2.
	var countFor3 int
	err = f.db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM worker_rounds WHERE review_subject_json LIKE '%result-job-3%'`).Scan(&countFor3)
	testutil.FailErr(t, "query review subjects for job-3", err)
	if countFor3 != 0 {
		t.Fatalf("review subject copied to result-job-3: count=%d", countFor3)
	}

	// ProjectOverlayToolResult carries carried_results in the model-facing projection.
	proj, err := ProjectOverlayToolResult(api.WorkerMergeResult{
		JobID:          "job-3",
		ResultHandle:   "result-job-3",
		Mode:           "merge",
		Status:         api.WorkerMergeStatusMerged,
		CarriedResults: []string{"result-job-2"},
	})
	testutil.FailErr(t, "project overlay result", err)
	if !slices.Equal(proj.CarriedResults, []string{"result-job-2"}) {
		t.Fatalf("projected carried_results = %v, want [result-job-2]", proj.CarriedResults)
	}
}

// worker_history returns per-result admitted operations matching workerstate.DeriveResult.
func TestWorkerHistoryIncludesPerResultOperations(t *testing.T) {
	f := newWorkerToolsFixture(t)
	f.deliverWith(t, "job-1", "checkpoint-1")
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
