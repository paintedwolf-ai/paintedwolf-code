package worker

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io/fs"
	"math/rand/v2"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter/platform"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/scan/obligation"
	"github.com/lycaon/lycaon/internal/session"
	"github.com/lycaon/lycaon/internal/sourceledger"
	"github.com/lycaon/lycaon/internal/testbaseline"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/timelayout"
	"github.com/lycaon/lycaon/internal/workerlane"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/internal/workspace"
	"github.com/lycaon/lycaon/pkg/api"
)

func (f *workerToolsFixture) changeStates(t *testing.T) map[string]workerrecords.Disposition {
	t.Helper()
	ds, err := f.records.Dispositions(t.Context(), f.coord, f.workerID)
	testutil.FailErr(t, "dispositions", err)
	out := map[string]workerrecords.Disposition{}
	for _, d := range ds {
		out[d.ResultID] = d
	}
	return out
}

// A worker's later rounds carry an earlier round's changes in its lane, so
// rejecting the earlier result rejects the later ones; while a later round
// still runs, the rejection is refused.
func TestRejectionReachesLaterRoundsOfTheLane(t *testing.T) {
	f := newWorkerToolsFixture(t)
	merge := &MergeService{Queue: f.queue, Branches: f.queue.Branches, Store: f.promotions, DataDir: t.TempDir()}
	f.deliverWith(t, "job-1", "checkpoint-1")
	f.deliverWith(t, "job-2", "checkpoint-2")
	f.deliverWith(t, "job-3", "")

	testutil.FailErr(t, "insert running round", f.queue.store.InsertTask(t.Context(), api.WorkerTask{
		ID: "job-4", ProjectID: testdbseed.DefaultProjectID, ParentSessionID: "coord", ChildSessionID: "child",
		AgentType: "repo-researcher", Status: api.WorkerStatusRunning, ExecutionTarget: api.ExecutionTargetLocal,
		Prompt: "survey", Brief: "survey",
	}))
	_, err := f.records.AdmitRound(t.Context(), f.coord, workerrecords.Op{ID: "admit-job-4"}, f.workerID, workerrecords.RoundSpec{JobID: "job-4", ExecutionTarget: "local"})
	testutil.FailErr(t, "admit running round", err)
	_, err = merge.RejectOverlay(t.Context(), "coord", "job-1", "wrong approach")
	wantReject(t, err, OverlayRejectWorkerWorkingCode)
	if states := f.changeStates(t); len(states) != 0 {
		t.Fatalf("refused rejection disposed results: %+v", states)
	}

	n, err := db.New(f.db).SettleWorkerRoundByJob(t.Context(), db.SettleWorkerRoundByJobParams{SettledAt: db.NullString(timelayout.Format(time.Now().UTC())), JobID: "job-4"})
	if err != nil || n != 1 {
		t.Fatalf("settle running round: n=%d err=%v", n, err)
	}
	out, err := merge.RejectOverlay(t.Context(), "coord", "job-1", "wrong approach")
	testutil.FailErr(t, "reject", err)
	if len(out.Later) != 1 || out.Later[0] != "job-2" {
		t.Fatalf("later rounds rejected = %v", out.Later)
	}
	states := f.changeStates(t)
	for _, id := range []string{"result-job-1", "result-job-2"} {
		if states[id].ChangeState != workerrecords.ChangeRejected || states[id].AccountedAt == "" {
			t.Fatalf("%s = %+v", id, states[id])
		}
	}
	if task, ok := f.queue.Get("job-2"); !ok || task.MergeStatus != api.WorkerMergeStatusRejected {
		t.Fatalf("job-2 = %+v", task)
	}
}

// Shelving a result sets aside the earlier pending changes its lane carried.
func TestShelvingCarriesEarlierPendingChanges(t *testing.T) {
	f := newWorkerToolsFixture(t)
	f.deliverWith(t, "job-1", "checkpoint-1")
	f.deliverWith(t, "job-2", "")
	f.deliverWith(t, "job-3", "checkpoint-3")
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
	testutil.FailErr(t, "insert job", f.queue.store.InsertTask(t.Context(), api.WorkerTask{
		ID: jobID, ProjectID: testdbseed.DefaultProjectID, ParentSessionID: "coord", ChildSessionID: "child",
		AgentType: "implementer", Status: api.WorkerStatusPending, ExecutionTarget: api.ExecutionTargetLocal,
		Prompt: "fix", Brief: "fix", Scope: &api.TaskScope{Mode: api.TaskScopeModeWrite},
	}))
	_, err := f.records.AdmitRound(t.Context(), f.coord, workerrecords.Op{ID: "admit-" + jobID}, f.workerID, workerrecords.RoundSpec{JobID: jobID, ExecutionTarget: "local"})
	testutil.FailErr(t, "admit", err)
	claimed, err := f.queue.store.ClaimNext(t.Context(), ClaimRequest{ProjectID: testdbseed.DefaultProjectID, ExecutionTarget: api.ExecutionTargetLocal}, 0, nil)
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
	f := newWorkerToolsFixture(t)
	claimed := f.claimRound(t, "job-1")
	won, err := f.queue.store.FailJob(t.Context(), claimed, "limit", nil, "checkpoint-1", "")
	if err != nil || !won {
		t.Fatalf("fail: won=%v err=%v", won, err)
	}
	if task, ok := f.queue.Get("job-1"); !ok || task.MergeStatus != api.WorkerMergeStatusPending {
		t.Fatalf("failed round = %+v", task)
	}
	var resultID string
	testutil.FailErr(t, "read result", f.db.QueryRowContext(t.Context(), `SELECT id FROM worker_results WHERE worker_job_id = 'job-1'`).Scan(&resultID))
	_, err = f.run(t, ShelveOverlayTool, "call-shelve", map[string]any{"overlay_id": resultID, "reason": "later"})
	testutil.FailErr(t, "shelve the failed round's changes", err)

	f.claimRound(t, "job-2")
	won, err = f.queue.store.CancelJob(t.Context(), "job-2", nil, "checkpoint-2")
	if err != nil || !won {
		t.Fatalf("cancel: won=%v err=%v", won, err)
	}
	rounds, err := f.records.Rounds(t.Context(), f.coord, f.workerID)
	testutil.FailErr(t, "rounds", err)
	if len(rounds) != 2 || rounds[0].CheckpointID != "checkpoint-1" || rounds[1].CheckpointID != "checkpoint-2" {
		t.Fatalf("rounds = %+v", rounds)
	}
	if task, ok := f.queue.Get("job-2"); !ok || task.MergeStatus != api.WorkerMergeStatusPending {
		t.Fatalf("stopped round = %+v", task)
	}

	claimed = f.claimRound(t, "job-3")
	won, err = f.queue.store.FailJob(t.Context(), claimed, "error", nil, "", "")
	if err != nil || !won {
		t.Fatalf("fail without changes: won=%v err=%v", won, err)
	}
	if task, ok := f.queue.Get("job-3"); !ok || task.MergeStatus != api.WorkerMergeStatusAborted {
		t.Fatalf("round without changes = %+v", task)
	}
}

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

type workspaceSnapshot map[string]workspaceEntry

type workspaceEntry struct {
	mode       fs.FileMode
	content    []byte
	linkTarget string
}

func snapshotWorkspaceTree(t *testing.T, root string) workspaceSnapshot {
	t.Helper()
	snap := make(workspaceSnapshot)
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if p == root {
			return nil
		}
		rel, err := filepath.Rel(root, p)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		info, err := os.Lstat(p)
		if err != nil {
			return err
		}
		entry := workspaceEntry{mode: info.Mode()}
		switch {
		case info.Mode()&os.ModeSymlink != 0:
			target, err := os.Readlink(p)
			if err != nil {
				return err
			}
			entry.linkTarget = target
		case info.Mode().IsRegular():
			raw, err := os.ReadFile(p)
			if err != nil {
				return err
			}
			entry.content = raw
		}
		snap[rel] = entry
		return nil
	})
	testutil.FailErr(t, "snapshot workspace", err)
	return snap
}

func assertTreeByteIdentical(t *testing.T, label string, before, after workspaceSnapshot) {
	t.Helper()
	if len(before) != len(after) {
		t.Fatalf("%s: entry count changed %d -> %d", label, len(before), len(after))
	}
	for rel, b := range before {
		a, ok := after[rel]
		if !ok {
			t.Fatalf("%s: path %q vanished", label, rel)
		}
		if a.mode != b.mode || a.linkTarget != b.linkTarget || !bytes.Equal(a.content, b.content) {
			t.Fatalf("%s: path %q mutated (mode %v->%v, link %q->%q, bytes %d->%d)",
				label, rel, b.mode, a.mode, b.linkTarget, a.linkTarget, len(b.content), len(a.content))
		}
	}
}

type retainedLaneFixture struct {
	source     string
	extraRoot  string
	roots      []projectroot.RootRef
	db         *db.Store
	queue      *SQLQueue
	promotions *PromotionStore
	manager    *workspace.Manager
	records    *workerrecords.Store
	lanes      *WorkerLanes
	merge      *MergeService
	coord      workerrecords.Actor
	workerID   string
	dataDir    string
}

func newRetainedLaneFixture(t *testing.T, initialFiles map[string][]byte, multiRoot bool) *retainedLaneFixture {
	t.Helper()
	source, err := filepath.EvalSymlinks(t.TempDir())
	testutil.FailErr(t, "eval source", err)
	for rel, data := range initialFiles {
		full := filepath.Join(source, filepath.FromSlash(rel))
		testutil.FailErr(t, "mkdir "+rel, os.MkdirAll(filepath.Dir(full), 0o755))
		testutil.FailErr(t, "seed "+rel, os.WriteFile(full, data, 0o644))
	}
	sqlDB := testdbfixture.Open(t, "retained-lane.db")
	testdbseed.InsertProjectRootWithID(t, sqlDB, testdbseed.DefaultProjectID, "root-id", source)
	roots := []projectroot.RootRef{{ID: "root-id", Label: "primary", Path: source, IsPrimary: true}}

	var extraRoot string
	if multiRoot {
		extraRoot, err = filepath.EvalSymlinks(t.TempDir())
		testutil.FailErr(t, "eval extra root", err)
		testutil.FailErr(t, "seed extra root", os.WriteFile(filepath.Join(extraRoot, "extra.txt"), []byte("extra-v0\n"), 0o644))
		testdbseed.InsertProjectRootWithID(t, sqlDB, testdbseed.DefaultProjectID, "extra-id", extraRoot)
		roots = append(roots, projectroot.RootRef{ID: "extra-id", Label: "extra", Path: extraRoot, IsPrimary: false})
	}

	testdbseed.InsertSession(t, sqlDB, "coord", testdbseed.DefaultProjectID)
	now := timelayout.Format(time.Now().UTC())
	_, err = sqlDB.ExecContext(t.Context(), `INSERT INTO sessions (id, project_id, owner_person_id, posture, status, parent_session_id, agent_type, created_at, activity_at, updated_at, root_session_id, mode)
		VALUES ('child', ?, (SELECT id FROM people WHERE role = 'owner'), 'build', 'idle', 'coord', 'implementer', ?, ?, ?, 'coord', NULL)`, testdbseed.DefaultProjectID, now, now, now)
	testutil.FailErr(t, "insert child session", err)

	services := NewSQLServices(sqlDB, 4)
	q := services.Queue
	dataDir := testbaseline.DataDir(t, sqlDB)
	q.Branches.SetBaselineStore(sourceledger.New(sqlDB, filepath.Join(dataDir, "source-content"), sourceledger.Timing{}).Baselines)
	manager := workspace.NewManager(filepath.Join(dataDir, "worker-branches"), platform.NewSelector(platform.Config{}), workspace.Filesystem{})
	q.Branches.SetWorkerWorkspaceManager(manager)
	records := workerrecords.New(sqlDB)
	lanes := &WorkerLanes{Lanes: workerlane.New(manager, records), Records: records, State: workerlane.NewM14State(q)}
	q.Branches.SetWorkerLanes(lanes)

	session.SetRoundCheckpoints(func(jobID string) (string, bool) {
		r, ok, rErr := records.RoundByJob(context.Background(), jobID)
		if rErr != nil || !ok {
			return "", false
		}
		return r.CheckpointID, r.CheckpointID != ""
	})
	t.Cleanup(func() { session.SetRoundCheckpoints(nil) })

	coord := workerrecords.Actor{SessionID: "coord", Role: workerrecords.RoleCoordinator, PrincipalID: "coord"}
	w, err := records.CreateWorker(t.Context(), coord, workerrecords.Op{ID: "create-worker"}, workerrecords.WorkerSpec{
		Name: "fixer", AgentType: "implementer", ScopeMode: "write", ChildSessionID: "child",
	})
	testutil.FailErr(t, "create worker", err)

	var projects ProjectStore
	if multiRoot {
		projects = project.NewSQLRegistry(sqlDB)
		q.Branches.SetProjectStore(projects)
	}

	merge := &MergeService{
		Queue: q, Branches: q.Branches, Store: services.Promotions,
		Sessions: q, DataDir: dataDir, Workspace: manager, Lanes: lanes, Projects: projects,
	}
	return &retainedLaneFixture{
		source: source, extraRoot: extraRoot, roots: roots, db: sqlDB, queue: q,
		promotions: services.Promotions, manager: manager, records: records,
		lanes: lanes, merge: merge, coord: coord, workerID: w.WorkerID, dataDir: dataDir,
	}
}

func (f *retainedLaneFixture) startRound(t *testing.T, jobID string, first bool) *api.WorkerTask {
	t.Helper()
	_, err := f.queue.Enqueue(t.Context(), api.WorkerTask{
		ID: jobID, ProjectID: testdbseed.DefaultProjectID, ParentSessionID: "coord", ChildSessionID: "child",
		WorkspacePath: f.source, WorkspaceRootID: "root-id", Scope: &api.TaskScope{Mode: api.TaskScopeModeWrite},
		AgentType: "implementer", Prompt: "round " + jobID, Brief: "round " + jobID,
	})
	testutil.FailErr(t, "enqueue "+jobID, err)
	if first {
		_, err = f.records.AdmitRound(t.Context(), f.coord, workerrecords.Op{ID: "admit-" + jobID}, f.workerID, workerrecords.RoundSpec{JobID: jobID, ExecutionTarget: "local"})
	} else {
		_, err = f.records.StartRound(t.Context(), f.coord, workerrecords.Op{ID: "start-" + jobID}, f.workerID, workerrecords.RoundStart{JobID: jobID, ExecutionTarget: "local", Instruction: "next " + jobID})
	}
	testutil.FailErr(t, "admit/start "+jobID, err)
	claimed, err := f.queue.ClaimNext(t.Context(), ClaimRequest{ProjectID: testdbseed.DefaultProjectID, ClaimedBy: "test", ExecutionTarget: api.ExecutionTargetLocal})
	testutil.FailErr(t, "claim "+jobID, err)
	if claimed == nil || claimed.ID != jobID {
		t.Fatalf("claimed %+v, want %s", claimed, jobID)
	}
	branch, err := f.queue.Branches.ClaimWorkerBranch(t.Context(), jobID)
	testutil.FailErr(t, "claim branch "+jobID, err)
	branch.ClaimToken = claimed.ClaimToken
	return branch
}

func (f *retainedLaneFixture) completeRound(t *testing.T, task *api.WorkerTask) *api.WorkerTask {
	t.Helper()
	won, err := f.queue.Complete(t.Context(), task, api.WorkerResult{Status: "complete"})
	if err != nil || !won {
		t.Fatalf("complete %s: won=%v err=%v", task.ID, won, err)
	}
	done, ok := f.queue.Get(task.ID)
	if !ok || done == nil {
		t.Fatalf("completed task %s missing", task.ID)
	}
	return done
}

// Invariant I10: preview, review, failed landing, successful landing, and
// recovery from an interrupted landing of an earlier result leave the running
// round's workspace byte-identical, including uncheckpointed edits, deleted and
// renamed paths, binary files, multiple roots, and a missing checkpoint mark.
func TestI10EarlierResultOperationsNeverWriteRunningWorkspace(t *testing.T) {
	t.Run("single-root full lifecycle", func(t *testing.T) {
		f := newRetainedLaneFixture(t, map[string][]byte{
			"main.go":    []byte("package main\nfunc a() {}\n"),
			"keep.txt":   []byte("keep-v0\n"),
			"delete.txt": []byte("delete-v0\n"),
			"rename.txt": []byte("rename-v0\n"),
		}, false)

		// Round 1 makes changes and delivers.
		r1 := f.startRound(t, "job-r1", true)
		testutil.FailErr(t, "r1 main.go", os.WriteFile(filepath.Join(r1.WorkspaceRoot, "main.go"), []byte("package main\nfunc a() { /* r1 */ }\n"), 0o644))
		testutil.FailErr(t, "r1 bin", os.WriteFile(filepath.Join(r1.WorkspaceRoot, "data.bin"), []byte{0x00, 0x01, 0x02, 0xff}, 0o644))
		r1Done := f.completeRound(t, r1)

		// Round 2 starts on the same retained lane and makes uncheckpointed edits:
		// edits main.go, writes new binary bytes, deletes delete.txt, renames rename.txt.
		r2 := f.startRound(t, "job-r2", false)
		if r2.WorkspaceRoot != r1.WorkspaceRoot {
			t.Fatalf("round 2 moved lane: %s -> %s", r1.WorkspaceRoot, r2.WorkspaceRoot)
		}
		testutil.FailErr(t, "r2 edit main.go", os.WriteFile(filepath.Join(r2.WorkspaceRoot, "main.go"), []byte("package main\nfunc a() { /* r2-wip */ }\n"), 0o644))
		testutil.FailErr(t, "r2 edit bin", os.WriteFile(filepath.Join(r2.WorkspaceRoot, "data.bin"), []byte{0xde, 0xad, 0xbe, 0xef, 0x00}, 0o644))
		testutil.FailErr(t, "r2 delete", os.Remove(filepath.Join(r2.WorkspaceRoot, "delete.txt")))
		testutil.FailErr(t, "r2 rename", os.Rename(filepath.Join(r2.WorkspaceRoot, "rename.txt"), filepath.Join(r2.WorkspaceRoot, "renamed.txt")))
		testutil.FailErr(t, "r2 scratch", os.WriteFile(filepath.Join(r2.WorkspaceRoot, "wip.tmp"), []byte("uncheckpointed\n"), 0o644))
		// Clear checkpoint mark to ensure a missing mark does not trigger workspace rehydration.
		testutil.FailErr(t, "clear mark", session.ClearWorkspaceCheckpointMark(r1Done))

		before := snapshotWorkspaceTree(t, r2.WorkspaceRoot)

		// 1. Preview of Round 1.
		prev, err := f.merge.PreviewForSession(t.Context(), "coord", r1Done.ID, "", nil)
		testutil.FailErr(t, "preview r1", err)
		if prev.Status != api.WorkerMergeStatusPending {
			t.Fatalf("preview r1 status = %s", prev.Status)
		}
		assertTreeByteIdentical(t, "after preview", before, snapshotWorkspaceTree(t, r2.WorkspaceRoot))

		// 2. Review inspection of Round 1.
		_, err = session.InspectOverlayChanges(t.Context(), r1Done, f.roots, "")
		testutil.FailErr(t, "inspect changes r1", err)
		_, err = session.InspectOverlayChangedEntries(t.Context(), r1Done, f.roots, "")
		testutil.FailErr(t, "inspect entries r1", err)
		assertTreeByteIdentical(t, "after review inspection", before, snapshotWorkspaceTree(t, r2.WorkspaceRoot))

		// 3. Failed landing of Round 1 (injected SQL commit fault).
		_, err = f.db.ExecContext(t.Context(), `CREATE TRIGGER fail_r1_commit BEFORE UPDATE OF merge_status ON worker_jobs WHEN NEW.merge_status='merged' BEGIN SELECT RAISE(ABORT, 'injected'); END`)
		testutil.FailErr(t, "install fault trigger", err)
		if _, err := f.merge.PromoteOverlay(t.Context(), "coord", r1Done.ID, api.PromoteOverlayInput{}); err == nil {
			t.Fatal("expected failed promote under fault trigger")
		}
		_, err = f.db.ExecContext(t.Context(), `DROP TRIGGER fail_r1_commit`)
		testutil.FailErr(t, "drop fault trigger", err)
		assertTreeByteIdentical(t, "after failed landing", before, snapshotWorkspaceTree(t, r2.WorkspaceRoot))

		// 4. Recovery from an interrupted landing of Round 1.
		hook := &stackedPromotionHook{crash: true}
		f.merge.Scans = hook
		crashDuring(t, func() { _, _ = f.merge.PromoteOverlay(t.Context(), "coord", r1Done.ID, api.PromoteOverlayInput{}) })
		hook.crash = false
		_, err = f.db.ExecContext(t.Context(), `UPDATE worker_jobs SET merge_lease_expires_at = '2000-01-01T00:00:00Z' WHERE id = ?`, r1Done.ID)
		testutil.FailErr(t, "expire lease", err)
		testutil.FailErr(t, "recover orphaned apply", f.merge.RecoverOrphanedMergeApplies(t.Context()))
		assertTreeByteIdentical(t, "after interrupted landing recovery", before, snapshotWorkspaceTree(t, r2.WorkspaceRoot))

		// 5. Successful landing of Round 1 while Round 2 is still running.
		f.merge.Scans = nil
		promoted, err := f.merge.PromoteOverlay(t.Context(), "coord", r1Done.ID, api.PromoteOverlayInput{})
		testutil.FailErr(t, "promote r1 while r2 running", err)
		if promoted.Status != api.WorkerMergeStatusMerged {
			t.Fatalf("promote r1 status = %s, want merged", promoted.Status)
		}
		assertTreeByteIdentical(t, "after successful landing", before, snapshotWorkspaceTree(t, r2.WorkspaceRoot))

		// Project received Round 1's sealed changes (not Round 2's WIP).
		assertFileHolds(t, filepath.Join(f.source, "main.go"), "package main\nfunc a() { /* r1 */ }\n")
		gotBin, err := os.ReadFile(filepath.Join(f.source, "data.bin"))
		testutil.FailErr(t, "read project data.bin", err)
		if !bytes.Equal(gotBin, []byte{0x00, 0x01, 0x02, 0xff}) {
			t.Fatalf("project data.bin = %x, want r1 bytes", gotBin)
		}
		// RefreshIdle must refuse while Round 2 is unsettled.
		refreshed, err := f.lanes.Refresh(t.Context(), r1Done, f.roots)
		testutil.FailErr(t, "refresh while unsettled", err)
		if refreshed {
			t.Fatal("RefreshIdle refreshed the lane while round 2 was unsettled")
		}
		assertTreeByteIdentical(t, "after refused refresh", before, snapshotWorkspaceTree(t, r2.WorkspaceRoot))
	})

	t.Run("multi-root isolation", func(t *testing.T) {
		f := newRetainedLaneFixture(t, map[string][]byte{
			"main.go": []byte("package main\n"),
		}, true)
		r1 := f.startRound(t, "job-mr1", true)
		primarySub, err := projectroot.BranchDirForID("root-id")
		testutil.FailErr(t, "primary branch dir", err)
		extraSub, err := projectroot.BranchDirForID("extra-id")
		testutil.FailErr(t, "extra branch dir", err)
		testutil.FailErr(t, "r1 primary edit", os.WriteFile(filepath.Join(r1.WorkspaceRoot, primarySub, "main.go"), []byte("package main // r1\n"), 0o644))
		testutil.FailErr(t, "r1 extra edit", os.WriteFile(filepath.Join(r1.WorkspaceRoot, extraSub, "extra.txt"), []byte("extra-r1\n"), 0o644))
		r1Done := f.completeRound(t, r1)

		r2 := f.startRound(t, "job-mr2", false)
		testutil.FailErr(t, "r2 primary wip", os.WriteFile(filepath.Join(r2.WorkspaceRoot, primarySub, "main.go"), []byte("package main // r2-wip\n"), 0o644))
		testutil.FailErr(t, "r2 extra wip", os.WriteFile(filepath.Join(r2.WorkspaceRoot, extraSub, "extra.txt"), []byte("extra-r2-wip\n"), 0o644))
		testutil.FailErr(t, "clear mark", session.ClearWorkspaceCheckpointMark(r1Done))

		before := snapshotWorkspaceTree(t, r2.WorkspaceRoot)
		_, err = f.merge.PreviewForSession(t.Context(), "coord", r1Done.ID, "", nil)
		testutil.FailErr(t, "preview multi-root r1", err)
		assertTreeByteIdentical(t, "multi-root after preview", before, snapshotWorkspaceTree(t, r2.WorkspaceRoot))

		promoted, err := f.merge.PromoteOverlay(t.Context(), "coord", r1Done.ID, api.PromoteOverlayInput{})
		testutil.FailErr(t, "promote multi-root r1", err)
		if promoted.Status != api.WorkerMergeStatusMerged {
			t.Fatalf("multi-root promote status = %s", promoted.Status)
		}
		assertTreeByteIdentical(t, "multi-root after promote", before, snapshotWorkspaceTree(t, r2.WorkspaceRoot))
		assertFileHolds(t, filepath.Join(f.source, "main.go"), "package main // r1\n")
		assertFileHolds(t, filepath.Join(f.extraRoot, "extra.txt"), "extra-r1\n")
	})
}

// Invariant I9: landing each result oldest-first (with later rounds started
// before earlier results landed) leaves the project identical to landing the
// last result alone, including reverts, deletes, re-edits, and renames.
func TestI9LandingOrderMatchesFinalResultAlone(t *testing.T) {
	t.Run("revert delete reedit rename", func(t *testing.T) {
		initial := map[string][]byte{
			"app.go":    []byte("line1\nline2\nline3\nline4\n"),
			"keep.txt":  []byte("keep-orig\n"),
			"drop.txt":  []byte("drop-orig\n"),
		}
		runScenario := func(t *testing.T, landEachRound bool) workspaceSnapshot {
			t.Helper()
			f := newRetainedLaneFixture(t, initial, false)

			// Round 1: edit line2, create added.txt, create move_me.txt.
			r1 := f.startRound(t, "job-1", true)
			testutil.FailErr(t, "r1 app.go", os.WriteFile(filepath.Join(r1.WorkspaceRoot, "app.go"), []byte("line1\nline2-r1\nline3\nline4\n"), 0o644))
			testutil.FailErr(t, "r1 added.txt", os.WriteFile(filepath.Join(r1.WorkspaceRoot, "added.txt"), []byte("added-in-r1\n"), 0o644))
			testutil.FailErr(t, "r1 move_me.txt", os.WriteFile(filepath.Join(r1.WorkspaceRoot, "move_me.txt"), []byte("moved-body\n"), 0o644))
			r1Done := f.completeRound(t, r1)

			// Start Round 2 BEFORE Round 1 lands (retained lane).
			r2 := f.startRound(t, "job-2", false)
			if landEachRound {
				// Land Round 1 while Round 2 is working.
				out, err := f.merge.PromoteOverlay(t.Context(), "coord", r1Done.ID, api.PromoteOverlayInput{})
				testutil.FailErr(t, "promote r1", err)
				if out.Status != api.WorkerMergeStatusMerged {
					t.Fatalf("promote r1 status = %s", out.Status)
				}
			}

			// Round 2: revert line2 back to original, delete added.txt, rename move_me.txt -> moved.txt.
			testutil.FailErr(t, "r2 revert app.go", os.WriteFile(filepath.Join(r2.WorkspaceRoot, "app.go"), []byte("line1\nline2\nline3\nline4\n"), 0o644))
			testutil.FailErr(t, "r2 delete added.txt", os.Remove(filepath.Join(r2.WorkspaceRoot, "added.txt")))
			testutil.FailErr(t, "r2 rename move_me.txt", os.Rename(filepath.Join(r2.WorkspaceRoot, "move_me.txt"), filepath.Join(r2.WorkspaceRoot, "moved.txt")))
			r2Done := f.completeRound(t, r2)

			// Start Round 3 BEFORE Round 2 lands.
			r3 := f.startRound(t, "job-3", false)
			if landEachRound {
				// Preview then promote Round 2 (tests stacked preview + revalidate + promote).
				_, err := f.merge.PreviewForSession(t.Context(), "coord", r2Done.ID, "", nil)
				testutil.FailErr(t, "preview r2", err)
				out, err := f.merge.PromoteOverlay(t.Context(), "coord", r2Done.ID, api.PromoteOverlayInput{})
				testutil.FailErr(t, "promote r2", err)
				if out.Status != api.WorkerMergeStatusMerged {
					t.Fatalf("promote r2 status = %s", out.Status)
				}
			}

			// Round 3: edit line2 again (no false conflict) and delete drop.txt.
			testutil.FailErr(t, "r3 reedit app.go", os.WriteFile(filepath.Join(r3.WorkspaceRoot, "app.go"), []byte("line1\nline2-r3\nline3\nline4\n"), 0o644))
			testutil.FailErr(t, "r3 delete drop.txt", os.Remove(filepath.Join(r3.WorkspaceRoot, "drop.txt")))
			r3Done := f.completeRound(t, r3)

			out, err := f.merge.PromoteOverlay(t.Context(), "coord", r3Done.ID, api.PromoteOverlayInput{})
			testutil.FailErr(t, "promote r3", err)
			if out.Status != api.WorkerMergeStatusMerged {
				t.Fatalf("promote r3 status = %s", out.Status)
			}
			return snapshotWorkspaceTree(t, f.source)
		}

		seq := runScenario(t, true)
		finalOnly := runScenario(t, false)
		assertTreeByteIdentical(t, "sequential vs final-only", finalOnly, seq)
		if string(seq["app.go"].content) != "line1\nline2-r3\nline3\nline4\n" {
			t.Fatalf("app.go = %q", seq["app.go"].content)
		}
		if _, exists := seq["added.txt"]; exists {
			t.Fatal("added.txt should be deleted")
		}
		if _, exists := seq["move_me.txt"]; exists {
			t.Fatal("move_me.txt should be renamed")
		}
		if string(seq["moved.txt"].content) != "moved-body\n" {
			t.Fatalf("moved.txt = %q", seq["moved.txt"].content)
		}
		if _, exists := seq["drop.txt"]; exists {
			t.Fatal("drop.txt should be deleted")
		}
	})

	t.Run("generated multi-round sequences", func(t *testing.T) {
		files := []string{"f0.txt", "f1.txt", "f2.txt"}
		for seed := uint64(1); seed <= 4; seed++ {
			t.Run(fmt.Sprintf("seed-%d", seed), func(t *testing.T) {
				initial := map[string][]byte{
					"f0.txt": []byte("a0\nb0\nc0\n"),
					"f1.txt": []byte("x0\ny0\nz0\n"),
				}
				type op struct {
					file   string
					delete bool
					body   string
				}
				rng := rand.New(rand.NewPCG(seed, seed*19+3))
				rounds := make([][]op, 3)
				for r := range rounds {
					for range 2 {
						name := files[rng.IntN(len(files))]
						switch rng.IntN(4) {
						case 0:
							rounds[r] = append(rounds[r], op{file: name, delete: true})
						case 1:
							if orig, ok := initial[name]; ok {
								rounds[r] = append(rounds[r], op{file: name, body: string(orig)})
							} else {
								rounds[r] = append(rounds[r], op{file: name, body: fmt.Sprintf("r%d-s%d\n", r, seed)})
							}
						default:
							rounds[r] = append(rounds[r], op{file: name, body: fmt.Sprintf("a%d\nb%d\nc%d\n", r+1, rng.IntN(5), seed)})
						}
					}
				}
				applyOps := func(root string, ops []op) {
					for _, o := range ops {
						p := filepath.Join(root, o.file)
						if o.delete {
							_ = os.Remove(p)
						} else {
							testutil.FailErr(t, "write "+o.file, os.WriteFile(p, []byte(o.body), 0o644))
						}
					}
				}
				run := func(landEach bool) workspaceSnapshot {
					f := newRetainedLaneFixture(t, initial, false)
					var prevDone *api.WorkerTask
					for r, ops := range rounds {
						task := f.startRound(t, fmt.Sprintf("gen-r%d", r+1), r == 0)
						if landEach && prevDone != nil && prevDone.MergeStatus == api.WorkerMergeStatusPending {
							out, err := f.merge.PromoteOverlay(t.Context(), "coord", prevDone.ID, api.PromoteOverlayInput{})
							testutil.FailErr(t, fmt.Sprintf("promote r%d", r), err)
							if out.Status != api.WorkerMergeStatusMerged {
								t.Fatalf("promote r%d status = %s", r, out.Status)
							}
						}
						applyOps(task.WorkspaceRoot, ops)
						prevDone = f.completeRound(t, task)
					}
					if prevDone != nil && prevDone.MergeStatus == api.WorkerMergeStatusPending {
						out, err := f.merge.PromoteOverlay(t.Context(), "coord", prevDone.ID, api.PromoteOverlayInput{})
						testutil.FailErr(t, "promote final", err)
						if out.Status != api.WorkerMergeStatusMerged {
							t.Fatalf("promote final status = %s", out.Status)
						}
					}
					return snapshotWorkspaceTree(t, f.source)
				}
				seq := run(true)
				finalOnly := run(false)
				assertTreeByteIdentical(t, fmt.Sprintf("seed %d", seed), finalOnly, seq)
			})
		}
	})
}

// Invariant I21: with an earlier result landed and the project then edited,
// edits outside the later result's remaining changes survive, edits to the same
// lines conflict without overwriting, and canceled/shelved/partial-path cases
// behave consistently.
func TestI21LandingKeepsProjectEditsAndReportsConflicts(t *testing.T) {
	t.Run("non-overlapping project edit survives and same-line edit conflicts", func(t *testing.T) {
		f := newRetainedLaneFixture(t, map[string][]byte{
			"doc.txt":  []byte("line1\nline2\nline3\nline4\nline5\nline6\nline7\nline8\n"),
			"conf.txt": []byte("alpha\nbeta\ngamma\n"),
		}, false)

		r1 := f.startRound(t, "job-1", true)
		testutil.FailErr(t, "r1 doc", os.WriteFile(filepath.Join(r1.WorkspaceRoot, "doc.txt"), []byte("line1-r1\nline2\nline3\nline4\nline5\nline6\nline7\nline8\n"), 0o644))
		testutil.FailErr(t, "r1 conf", os.WriteFile(filepath.Join(r1.WorkspaceRoot, "conf.txt"), []byte("alpha-r1\nbeta\ngamma\n"), 0o644))
		r1Done := f.completeRound(t, r1)

		r2 := f.startRound(t, "job-2", false)
		// Land Round 1 while Round 2 is working.
		out1, err := f.merge.PromoteOverlay(t.Context(), "coord", r1Done.ID, api.PromoteOverlayInput{})
		testutil.FailErr(t, "promote r1", err)
		if out1.Status != api.WorkerMergeStatusMerged {
			t.Fatalf("r1 status = %s", out1.Status)
		}

		// Person edits doc.txt line 8 (non-overlapping) and conf.txt line 1 (overlapping with r2's edit).
		testutil.FailErr(t, "person doc", os.WriteFile(filepath.Join(f.source, "doc.txt"), []byte("line1-r1\nline2\nline3\nline4\nline5\nline6\nline7\nline8-person\n"), 0o644))
		testutil.FailErr(t, "person conf", os.WriteFile(filepath.Join(f.source, "conf.txt"), []byte("alpha-person\nbeta\ngamma\n"), 0o644))

		// Round 2 reverts doc.txt line 1 and edits conf.txt line 1.
		testutil.FailErr(t, "r2 doc", os.WriteFile(filepath.Join(r2.WorkspaceRoot, "doc.txt"), []byte("line1\nline2\nline3\nline4\nline5\nline6\nline7\nline8\n"), 0o644))
		testutil.FailErr(t, "r2 conf", os.WriteFile(filepath.Join(r2.WorkspaceRoot, "conf.txt"), []byte("alpha-r2\nbeta\ngamma\n"), 0o644))
		r2Done := f.completeRound(t, r2)

		// Promoting Round 2 without resolutions must conflict on conf.txt and overwrite nothing.
		conflictOut, err := f.merge.PromoteOverlay(t.Context(), "coord", r2Done.ID, api.PromoteOverlayInput{})
		wantReject(t, err, OverlayPromoteConflictCode)
		if len(conflictOut.Conflicts) != 1 || conflictOut.Conflicts[0].Path != "conf.txt" {
			t.Fatalf("conflicts = %+v, want [conf.txt]", conflictOut.Conflicts)
		}
		assertFileHolds(t, filepath.Join(f.source, "conf.txt"), "alpha-person\nbeta\ngamma\n")
		assertFileHolds(t, filepath.Join(f.source, "doc.txt"), "line1-r1\nline2\nline3\nline4\nline5\nline6\nline7\nline8-person\n")

		// Resolving conf.txt with keep_ours lands doc.txt cleanly, keeping person's line8 edit AND r2's line1 revert!
		out2, err := f.merge.PromoteOverlay(t.Context(), "coord", r2Done.ID, api.PromoteOverlayInput{
			Resolutions: []api.WorkerPromoteResolution{{Path: "conf.txt", Action: api.WorkerPromoteResolutionActionKeepOurs}},
		})
		testutil.FailErr(t, "promote r2 with keep_ours", err)
		if out2.Status != api.WorkerMergeStatusMerged {
			t.Fatalf("r2 status = %s", out2.Status)
		}
		assertFileHolds(t, filepath.Join(f.source, "doc.txt"), "line1\nline2\nline3\nline4\nline5\nline6\nline7\nline8-person\n")
		assertFileHolds(t, filepath.Join(f.source, "conf.txt"), "alpha-person\nbeta\ngamma\n")
	})

	t.Run("person revert after round 1 stays reverted when round 2 changes another file", func(t *testing.T) {
		f := newRetainedLaneFixture(t, map[string][]byte{
			"a.txt": []byte("a-orig\n"),
			"b.txt": []byte("b-orig\n"),
		}, false)

		r1 := f.startRound(t, "job-i34-1", true)
		testutil.FailErr(t, "r1 a.txt", os.WriteFile(filepath.Join(r1.WorkspaceRoot, "a.txt"), []byte("a-r1\n"), 0o644))
		r1Done := f.completeRound(t, r1)

		r2 := f.startRound(t, "job-i34-2", false)
		out1, err := f.merge.PromoteOverlay(t.Context(), "coord", r1Done.ID, api.PromoteOverlayInput{})
		testutil.FailErr(t, "promote r1", err)
		if out1.Status != api.WorkerMergeStatusMerged {
			t.Fatalf("r1 status = %s", out1.Status)
		}

		// Person restores a.txt back to original.
		testutil.FailErr(t, "person restore a.txt", os.WriteFile(filepath.Join(f.source, "a.txt"), []byte("a-orig\n"), 0o644))

		// Round 2 only edits b.txt.
		testutil.FailErr(t, "r2 b.txt", os.WriteFile(filepath.Join(r2.WorkspaceRoot, "b.txt"), []byte("b-r2\n"), 0o644))
		r2Done := f.completeRound(t, r2)

		out2, err := f.merge.PromoteOverlay(t.Context(), "coord", r2Done.ID, api.PromoteOverlayInput{})
		testutil.FailErr(t, "promote r2", err)
		if out2.Status != api.WorkerMergeStatusMerged {
			t.Fatalf("r2 status = %s", out2.Status)
		}
		assertFileHolds(t, filepath.Join(f.source, "a.txt"), "a-orig\n")
		assertFileHolds(t, filepath.Join(f.source, "b.txt"), "b-r2\n")
	})

	t.Run("canceled later round retains edits and shelved earlier result still composes", func(t *testing.T) {
		f := newRetainedLaneFixture(t, map[string][]byte{
			"a.txt": []byte("a0\n"),
			"b.txt": []byte("b0\n"),
		}, false)

		r1 := f.startRound(t, "job-s1", true)
		testutil.FailErr(t, "r1 a.txt", os.WriteFile(filepath.Join(r1.WorkspaceRoot, "a.txt"), []byte("a1\n"), 0o644))
		r1Done := f.completeRound(t, r1)

		// Shelve round 1.
		rounds, err := f.records.Rounds(t.Context(), f.coord, f.workerID)
		testutil.FailErr(t, "rounds", err)
		_, err = f.records.SetChange(t.Context(), f.coord, workerrecords.Op{ID: "shelve-r1"}, rounds[0].ResultID, workerrecords.Change{State: workerrecords.ChangeShelved, ShelveReason: "hold"})
		testutil.FailErr(t, "shelve r1", err)

		// Round 2 runs on the retained lane, edits b.txt, and is canceled keeping its checkpoint.
		r2 := f.startRound(t, "job-s2", false)
		testutil.FailErr(t, "r2 b.txt", os.WriteFile(filepath.Join(r2.WorkspaceRoot, "b.txt"), []byte("b2\n"), 0o644))
		keptCP := f.queue.Branches.keptCheckpoint(t.Context(), r2)
		if keptCP == "" {
			t.Fatal("expected kept checkpoint for canceled round 2")
		}
		won, err := f.queue.store.CancelJob(t.Context(), r2.ID, nil, keptCP)
		if err != nil || !won {
			t.Fatalf("cancel r2: won=%v err=%v", won, err)
		}

		// Landing the canceled round 2 composes shelved r1 + r2 cleanly.
		out, err := f.merge.PromoteOverlay(t.Context(), "coord", r2.ID, api.PromoteOverlayInput{})
		testutil.FailErr(t, "promote canceled r2", err)
		if out.Status != api.WorkerMergeStatusMerged {
			t.Fatalf("promote r2 status = %s", out.Status)
		}
		assertFileHolds(t, filepath.Join(f.source, "a.txt"), "a1\n")
		assertFileHolds(t, filepath.Join(f.source, "b.txt"), "b2\n")
		_ = r1Done
	})
}

// Invariant I35: rejecting a result transitively rejects later rounds on the
// same lane and orphans every stacked dependent across workers (including
// in-flight/not-yet-delivered workers stacked on later rounds), while leaving
// unrelated or refreshed results untouched.
func TestI35RejectionFollowsActualBaseTransitively(t *testing.T) {
	f := newWorkerToolsFixture(t)
	merge := &MergeService{Queue: f.queue, Branches: f.queue.Branches, Store: f.promotions, Sessions: f.queue, DataDir: t.TempDir()}

	// Worker A: round 1 (job-a1) -> round 2 (job-a2) on same lane.
	f.deliverWith(t, "job-a1", "cp-a1")
	f.deliverWith(t, "job-a2", "cp-a2")

	// Helper to insert a second/third worker and its jobs.
	now := timelayout.Format(time.Now().UTC())
	insertSession := func(id string) {
		t.Helper()
		_, err := f.db.ExecContext(t.Context(), `INSERT INTO sessions (id, project_id, owner_person_id, posture, status, parent_session_id, agent_type, created_at, activity_at, updated_at, root_session_id, mode)
			VALUES (?, ?, (SELECT id FROM people WHERE role = 'owner'), 'build', 'idle', 'coord', 'implementer', ?, ?, ?, 'coord', NULL)`, id, testdbseed.DefaultProjectID, now, now, now)
		testutil.FailErr(t, "insert session "+id, err)
	}
	insertSession("child-b")
	insertSession("child-c")
	insertSession("child-d")
	insertSession("child-e")

	wb, err := f.records.CreateWorker(t.Context(), f.coord, workerrecords.Op{ID: "create-wb"}, workerrecords.WorkerSpec{Name: "worker-b", AgentType: "implementer", ScopeMode: "write", ChildSessionID: "child-b"})
	testutil.FailErr(t, "create wb", err)
	wc, err := f.records.CreateWorker(t.Context(), f.coord, workerrecords.Op{ID: "create-wc"}, workerrecords.WorkerSpec{Name: "worker-c", AgentType: "implementer", ScopeMode: "write", ChildSessionID: "child-c"})
	testutil.FailErr(t, "create wc", err)
	wd, err := f.records.CreateWorker(t.Context(), f.coord, workerrecords.Op{ID: "create-wd"}, workerrecords.WorkerSpec{Name: "worker-d", AgentType: "implementer", ScopeMode: "write", ChildSessionID: "child-d"})
	testutil.FailErr(t, "create wd", err)
	we, err := f.records.CreateWorker(t.Context(), f.coord, workerrecords.Op{ID: "create-we"}, workerrecords.WorkerSpec{Name: "worker-e", AgentType: "implementer", ScopeMode: "write", ChildSessionID: "child-e"})
	testutil.FailErr(t, "create we", err)

	insertDelivered := func(workerID, childSess, jobID, baseID, wsRoot string) {
		t.Helper()
		testutil.FailErr(t, "insert "+jobID, f.queue.store.InsertTask(t.Context(), api.WorkerTask{
			ID: jobID, ProjectID: testdbseed.DefaultProjectID, ParentSessionID: "coord", ChildSessionID: childSess,
			WorkspaceRoot: wsRoot, AgentType: "implementer", Status: api.WorkerStatusComplete,
			MergeStatus: api.WorkerMergeStatusPending, ExecutionTarget: api.ExecutionTargetLocal,
			Scope: &api.TaskScope{Mode: api.TaskScopeModeWrite, BaseOverlayID: baseID},
			Prompt: jobID, Brief: jobID,
		}))
		_, err := f.records.AdmitRound(t.Context(), f.coord, workerrecords.Op{ID: "admit-" + jobID}, workerID, workerrecords.RoundSpec{JobID: jobID, ExecutionTarget: "local"})
		testutil.FailErr(t, "admit "+jobID, err)
		_, err = f.db.ExecContext(t.Context(), `INSERT INTO worker_results (id, worker_job_id, status, created_at) VALUES (?, ?, 'complete', ?)`, "result-"+jobID, jobID, now)
		testutil.FailErr(t, "insert result "+jobID, err)
		_, err = f.db.ExecContext(t.Context(), `UPDATE worker_jobs SET workspace_relpath = ?, merge_status = 'pending' WHERE id = ?`, wsRoot, jobID)
		testutil.FailErr(t, "set workspace_relpath "+jobID, err)
		_, err = f.db.ExecContext(t.Context(), `UPDATE worker_rounds SET settled_at = ?, checkpoint_id = ? WHERE job_id = ?`, now, "cp-"+jobID, jobID)
		testutil.FailErr(t, "settle "+jobID, err)
	}

	// Worker B: stacked on job-a2 (A's later round!), has delivered round 1 (job-b1) and round 2 (job-b2).
	insertDelivered(wb.WorkerID, "child-b", "job-b1", "job-a2", "worker-branches/b1")
	insertDelivered(wb.WorkerID, "child-b", "job-b2", "", "worker-branches/b1")

	// Worker C: NOT YET DELIVERED (running!) stacked on job-b2 (transitive through B's later round!).
	testutil.FailErr(t, "insert job-c1", f.queue.store.InsertTask(t.Context(), api.WorkerTask{
		ID: "job-c1", ProjectID: testdbseed.DefaultProjectID, ParentSessionID: "coord", ChildSessionID: "child-c",
		WorkspaceRoot: "worker-branches/c1", AgentType: "implementer", Status: api.WorkerStatusPending,
		ExecutionTarget: api.ExecutionTargetLocal,
		Scope: &api.TaskScope{Mode: api.TaskScopeModeWrite, BaseOverlayID: "job-b2"},
		Prompt: "job-c1", Brief: "job-c1",
	}))
	_, err = f.records.AdmitRound(t.Context(), f.coord, workerrecords.Op{ID: "admit-job-c1"}, wc.WorkerID, workerrecords.RoundSpec{JobID: "job-c1", ExecutionTarget: "local"})
	testutil.FailErr(t, "admit job-c1", err)
	claimedC, err := f.queue.store.ClaimNext(t.Context(), ClaimRequest{ProjectID: testdbseed.DefaultProjectID, ExecutionTarget: api.ExecutionTargetLocal}, 0, nil)
	testutil.FailErr(t, "claim job-c1", err)
	if claimedC == nil || claimedC.ID != "job-c1" {
		t.Fatalf("claimed %+v, want job-c1", claimedC)
	}

	// Worker D: independent (not stacked on A/B/C) -> must remain pending!
	insertDelivered(wd.WorkerID, "child-d", "job-d1", "", "worker-branches/d1")

	// Worker E: round 1 on worker-branches/e1 (stacked on job-a1) and round 2 rebuilt on a refreshed worker-branches/e2 ->
	// job-e1 is orphaned, while job-e2 (rebuilt on a refreshed lane with no checkpoint chain to e1) is untouched!
	insertDelivered(we.WorkerID, "child-e", "job-e1", "job-a1", "worker-branches/e1")
	insertDelivered(we.WorkerID, "child-e", "job-e2", "", "worker-branches/e2")

	// Reject job-a1!
	out, err := merge.RejectOverlay(t.Context(), "coord", "job-a1", "bad direction")
	testutil.FailErr(t, "reject job-a1", err)

	if !slices.Equal(out.Later, []string{"job-a2"}) {
		t.Fatalf("out.Later = %v, want [job-a2]", out.Later)
	}
	wantOrphaned := []string{"job-b1", "job-b2", "job-c1", "job-e1"}
	if !slices.Equal(out.Orphaned, wantOrphaned) {
		t.Fatalf("out.Orphaned = %v, want %v", out.Orphaned, wantOrphaned)
	}

	for _, id := range []string{"job-a1", "job-a2"} {
		if task, ok := f.queue.Get(id); !ok || task.MergeStatus != api.WorkerMergeStatusRejected {
			t.Fatalf("%s merge_status = %v, want rejected", id, task.MergeStatus)
		}
	}
	for _, id := range wantOrphaned {
		if task, ok := f.queue.Get(id); !ok || task.MergeStatus != api.WorkerMergeStatusOrphaned {
			t.Fatalf("%s merge_status = %v, want orphaned", id, task.MergeStatus)
		}
	}
	// Independent Worker D and refreshed job-e2 must remain pending!
	for _, id := range []string{"job-d1", "job-e2"} {
		if task, ok := f.queue.Get(id); !ok || task.MergeStatus != api.WorkerMergeStatusPending {
			t.Fatalf("%s merge_status = %v, want pending", id, task.MergeStatus)
		}
	}

	// If in-flight job-c1 subsequently completes, it must STAY orphaned and never become promotable!
	comp, err := f.queue.store.CompleteJob(t.Context(), claimedC.ID, api.WorkerResult{Status: "complete"}, claimedC.ClaimToken, api.WorkerMergeStatusPending, false, "", "cp-c1", "")
	testutil.FailErr(t, "complete orphaned job-c1", err)
	if !comp.Committed {
		t.Fatal("expected job-c1 completion to commit")
	}
	if task, ok := f.queue.Get("job-c1"); !ok || task.MergeStatus != api.WorkerMergeStatusOrphaned {
		t.Fatalf("completed orphaned job-c1 merge_status = %v, want orphaned", task.MergeStatus)
	}
	if _, err := merge.PromoteOverlay(t.Context(), "coord", "job-c1", api.PromoteOverlayInput{}); err == nil {
		t.Fatal("expected orphaned job-c1 to refuse promotion")
	}
}
