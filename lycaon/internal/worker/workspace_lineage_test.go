package worker

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter/platform"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/projectroot"
	sessiondecisions "github.com/lycaon/lycaon/internal/session/decisions"
	"github.com/lycaon/lycaon/internal/sourcebranch"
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

func TestDecisionBranchStaysAttachedButCannotBePromoted(t *testing.T) {
	canonical := t.TempDir()
	testutil.FailErr(t, "write canonical file", os.WriteFile(filepath.Join(canonical, "main.go"), []byte("package original\n"), 0o644))
	database := testdbfixture.Open(t, "workers.db")
	projects := project.NewSQLRegistry(database)
	p, err := projects.Create(t.Context(), project.CreateParams{Roots: []project.AttachRootParams{{Path: canonical, Label: "app"}}})
	testutil.FailErr(t, "create project", err)
	testdbseed.InsertSession(t, database, "parent", p.ID)
	queue := newTestQueueOnDatabase(database, 1)
	queue.Branches.SetProjectStore(projects)
	queue.Branches.SetWorkerWorkspaceManager(workspace.NewManager(filepath.Join(db.DataDir(queue.store.db), "worker-branches"), platform.NewSelector(platform.Config{}), workspace.Filesystem{}))
	id, err := queue.Enqueue(t.Context(), api.WorkerTask{
		ProjectID: p.ID, ParentSessionID: "parent", WorkspaceRootID: p.Roots[0].ID, WorkspacePath: canonical,
		AgentType: "implementer", Prompt: "choose", Brief: "choose",
		Scope: &api.TaskScope{Mode: api.TaskScopeModeWrite, Paths: []string{"main.go"}},
	})
	testutil.FailErr(t, "enqueue worker", err)
	_, err = queue.ClaimNext(t.Context(), ClaimRequest{ProjectID: p.ID, ExecutionTarget: api.ExecutionTargetLocal})
	testutil.FailErr(t, "claim worker", err)
	claimed, err := queue.Branches.ClaimWorkerBranch(t.Context(), id)
	testutil.FailErr(t, "claim worker branch", err)
	testutil.FailErr(t, "edit decision branch", os.WriteFile(filepath.Join(claimed.WorkspaceRoot, "main.go"), []byte("package undecided\n"), 0o644))
	testdbseed.InsertChildSession(t, queue.store.db, "child", "parent")
	testutil.FailErr(t, "bind child", queue.SetChildSessionID(t.Context(), id, "child"))
	testdbseed.InsertWorkerRound(t, queue.store.db, id)
	if _, putErr := sessiondecisions.NewSQL(queue.store.db).Put(t.Context(), api.WorkerDecisionRequest{
		ChildSessionID: "child", WorkerID: id, Question: "Choose the implementation", Options: []string{"A", "B"},
	}); putErr != nil {
		testutil.FailErr(t, "request decision", putErr)
	}
	won, err := queue.Complete(t.Context(), claimed, api.WorkerResult{Status: "needs_decision"})
	testutil.FailErr(t, "complete decision turn", err)
	if !won {
		t.Fatal("decision turn completion lost its worker claim")
	}
	task, ok := queue.reads.Get(id)
	if !ok || task == nil {
		t.Fatal("decision worker missing")
	}
	if task.Status != api.WorkerStatusHeld {
		t.Fatalf("decision worker status = %q want held", task.Status)
	}
	// A branch keeps its base either as a checkpoint or as a captured baseline.
	checkpoints, formatErr := workspace.BranchUsesCheckpoints(task.WorkspaceRoot)
	testutil.FailErr(t, "read folder format", formatErr)
	attached := checkpoints || task.WorkspaceBaselinePath != ""
	if present, readErr := workspace.BranchTreePresent(task.WorkspaceRoot); readErr != nil || task.WorkspaceRoot == "" || !present || !attached {
		t.Fatalf("decision branch detached: %+v", task)
	}
	if task.MergeStatus != "" {
		t.Fatalf("decision branch became promotable with status %q", task.MergeStatus)
	}
}

// TestWorkerBranchClaimAndReusePreservesSnapshotLineage proves the repeated-content
// control through real branch claim and reuse:
//   - Round 1 claims a worker lane at trunk v1 ("A\n").
//   - Between claims, trunk advances A (v1) -> B (v2) -> A (v3).
//   - Round 2 reuses the lane (still holding "A\n" without refresh) and MUST keep
//     the v1 snapshot identity, withholding v2 (B) and v3 (later A).
//   - A fresh worker claimed after v3 holds identical bytes ("A\n") with v3 lineage
//     and sees v3, v2, and v1.
func TestWorkerBranchClaimAndReusePreservesSnapshotLineage(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	testutil.FailErr(t, "seed main.go A", os.WriteFile(filepath.Join(dir, "main.go"), []byte("A\n"), 0o644))

	sqlDB := testdbfixture.Open(t, "store.db")
	testdbseed.InsertProjectRootWithID(t, sqlDB, testdbseed.DefaultProjectID, "root-id", dir)
	testdbseed.InsertSession(t, sqlDB, "coord", testdbseed.DefaultProjectID)
	now := time.Date(2026, 12, 22, 2, 30, 0, 0, time.UTC)
	nowStr := timelayout.Format(now)
	_, err := sqlDB.ExecContext(ctx, `INSERT INTO sessions (id, project_id, owner_person_id, posture, status, parent_session_id, agent_type, created_at, activity_at, updated_at, root_session_id, mode)
		VALUES ('child', ?, (SELECT id FROM people WHERE role = 'owner'), 'build', 'idle', 'coord', 'implementer', ?, ?, ?, 'coord', NULL)`,
		testdbseed.DefaultProjectID, nowStr, nowStr, nowStr)
	testutil.FailErr(t, "insert child", err)

	ledger := sourceledger.New(sqlDB, filepath.Join(testbaseline.DataDir(t, sqlDB), "source-content"), sourceledger.Timing{})
	testutil.FailErr(t, "record trunk v1 A", ledger.Record(ctx, sourceledger.RecordInput{
		RecordLocation: sourceledger.RecordLocation{RootID: "root-id", Path: "main.go", EntryKind: sourceledger.EntryKindFile},
		ProjectID:      testdbseed.DefaultProjectID, BranchID: sourcebranch.Trunk, Op: api.SourceChangeOpCreate,
		Origin: api.SourceChangeOriginUser, After: []byte("A\n"), TS: now,
	}))
	v1, err := ledger.History.ResolveHead(ctx, testdbseed.DefaultProjectID, sourcebranch.Trunk, "root-id", "main.go")
	testutil.FailErr(t, "resolve v1", err)

	q := NewSQLServices(sqlDB, 4).Queue
	q.Branches.SetBaselineStore(ledger.Baselines)
	manager := workspace.NewManager(filepath.Join(testbaseline.DataDir(t, sqlDB), "worker-branches"), platform.NewSelector(platform.Config{}), workspace.Filesystem{})
	q.Branches.SetWorkerWorkspaceManager(manager)
	records := workerrecords.New(sqlDB)
	q.Branches.SetWorkerLanes(&WorkerLanes{Lanes: workerlane.New(manager, records), Records: records, State: workerlane.NewM14State(q.reads)})

	coord := workerrecords.Actor{SessionID: "coord", Role: workerrecords.RoleCoordinator, PrincipalID: "coord"}
	w, err := records.CreateWorker(ctx, coord, workerrecords.Op{ID: "create-worker"}, workerrecords.WorkerSpec{
		Name: "fixer", AgentType: "implementer", ScopeMode: "write", ChildSessionID: "child",
	})
	testutil.FailErr(t, "create worker", err)

	enqueue := func(id string) {
		t.Helper()
		_, err := q.Enqueue(ctx, api.WorkerTask{
			ID: id, ProjectID: testdbseed.DefaultProjectID, ParentSessionID: "coord", ChildSessionID: "child",
			WorkspacePath: dir, WorkspaceRootID: "root-id", Scope: &api.TaskScope{Mode: api.TaskScopeModeWrite},
			AgentType: "implementer", Prompt: "fix main.go", Brief: "fix main.go",
		})
		testutil.FailErr(t, "enqueue "+id, err)
	}
	claim := func(id string) *api.WorkerTask {
		t.Helper()
		claimed, err := q.ClaimNext(ctx, ClaimRequest{ProjectID: testdbseed.DefaultProjectID, ClaimedBy: "test", ExecutionTarget: api.ExecutionTargetLocal})
		testutil.FailErr(t, "claim "+id, err)
		if claimed == nil || claimed.ID != id {
			t.Fatalf("claimed %+v, want %s", claimed, id)
		}
		branch, err := q.Branches.ClaimWorkerBranch(ctx, id)
		testutil.FailErr(t, "claim branch "+id, err)
		branch.ClaimToken = claimed.ClaimToken
		return branch
	}

	// 1. Round 1 claims the worker lane at trunk v1 ("A\n"), then fails so the lane is retained unrefreshed.
	enqueue("job-round-1")
	_, err = records.AdmitRound(ctx, coord, workerrecords.Op{ID: "admit-1"}, w.WorkerID, workerrecords.RoundSpec{JobID: "job-round-1", ExecutionTarget: "local"})
	testutil.FailErr(t, "admit round 1", err)
	round1 := claim("job-round-1")
	won, err := q.Fail(ctx, round1, os.ErrDeadlineExceeded)
	if err != nil || !won {
		t.Fatalf("fail round 1: won=%v err=%v", won, err)
	}
	testutil.FailErr(t, "deliver round 1", q.MarkOutcomeDelivered(ctx, round1.ID))

	// 2. Between claims, trunk advances A (v1) -> B (v2) -> A (v3) so disk bytes return to "A\n".
	testutil.FailErr(t, "write trunk B", os.WriteFile(filepath.Join(dir, "main.go"), []byte("B\n"), 0o644))
	testutil.FailErr(t, "record trunk v2 B", ledger.Record(ctx, sourceledger.RecordInput{
		RecordLocation: sourceledger.RecordLocation{RootID: "root-id", Path: "main.go", EntryKind: sourceledger.EntryKindFile},
		ProjectID:      testdbseed.DefaultProjectID, BranchID: sourcebranch.Trunk, Op: api.SourceChangeOpWrite,
		Origin: api.SourceChangeOriginUser, Before: []byte("A\n"), After: []byte("B\n"), TS: now.Add(time.Second),
	}))
	v2, err := ledger.History.ResolveHead(ctx, testdbseed.DefaultProjectID, sourcebranch.Trunk, "root-id", "main.go")
	testutil.FailErr(t, "resolve v2", err)

	testutil.FailErr(t, "write trunk A again", os.WriteFile(filepath.Join(dir, "main.go"), []byte("A\n"), 0o644))
	testutil.FailErr(t, "record trunk v3 A", ledger.Record(ctx, sourceledger.RecordInput{
		RecordLocation: sourceledger.RecordLocation{RootID: "root-id", Path: "main.go", EntryKind: sourceledger.EntryKindFile},
		ProjectID:      testdbseed.DefaultProjectID, BranchID: sourcebranch.Trunk, Op: api.SourceChangeOpWrite,
		Origin: api.SourceChangeOriginUser, Before: []byte("B\n"), After: []byte("A\n"), TS: now.Add(2 * time.Second),
	}))
	v3, err := ledger.History.ResolveHead(ctx, testdbseed.DefaultProjectID, sourcebranch.Trunk, "root-id", "main.go")
	testutil.FailErr(t, "resolve v3", err)

	// 3. Round 2 reuses the same lane (still holding "A\n" from v1, NOT refreshed).
	enqueue("job-round-2")
	_, err = records.AdmitRound(ctx, coord, workerrecords.Op{ID: "start-2"}, w.WorkerID, workerrecords.RoundSpec{
		JobID: "job-round-2", ExecutionTarget: "local", Instruction: "retry on reused lane",
	})
	testutil.FailErr(t, "start round 2", err)
	round2 := claim("job-round-2")
	if round2.WorkspaceRoot != round1.WorkspaceRoot {
		t.Fatalf("expected round 2 to reuse lane root %s, got %s", round1.WorkspaceRoot, round2.WorkspaceRoot)
	}

	// 4. Fresh worker claims a new branch directly from trunk at v3 ("A\n").
	enqueue("job-fresh")
	fresh := claim("job-fresh")
	if fresh.WorkspaceRoot == round1.WorkspaceRoot {
		t.Fatal("fresh worker unexpectedly reused lane root")
	}

	reusedBranch, err := sourcebranch.FromKindAndJob(api.SourceWorkspaceKindWorker, "job-round-2")
	testutil.FailErr(t, "reused branch id", err)
	freshBranch, err := sourcebranch.FromKindAndJob(api.SourceWorkspaceKindWorker, "job-fresh")
	testutil.FailErr(t, "fresh branch id", err)

	reusedRoots := []projectroot.RootRef{{ID: "root-id", Label: "root", Path: round2.WorkspaceRoot, IsPrimary: true}}
	freshRoots := []projectroot.RootRef{{ID: "root-id", Label: "root", Path: fresh.WorkspaceRoot, IsPrimary: true}}

	assertVis := func(label string, br sourcebranch.ID, vid, baselinePath, branchRoot string, roots []projectroot.RootRef, want bool) {
		t.Helper()
		got, err := ledger.History.IsVersionVisibleOnBranch(ctx, testdbseed.DefaultProjectID, br, "root-id", "main.go", vid, baselinePath, branchRoot, roots)
		testutil.FailErr(t, label, err)
		if got != want {
			t.Fatalf("%s: got visible=%v want %v", label, got, want)
		}
	}

	// Reused worker: identical bytes ("A\n") but original v1 lineage -> v1 visible, v2 (B) and v3 (later A) withheld!
	assertVis("reused worker sees v1 (original lane creation)", reusedBranch, v1.VersionID, round2.WorkspaceBaselinePath, round2.WorkspaceRoot, reusedRoots, true)
	assertVis("reused worker withholds v2 (B between claims)", reusedBranch, v2.VersionID, round2.WorkspaceBaselinePath, round2.WorkspaceRoot, reusedRoots, false)
	assertVis("reused worker withholds v3 (later A between claims)", reusedBranch, v3.VersionID, round2.WorkspaceBaselinePath, round2.WorkspaceRoot, reusedRoots, false)

	// Fresh worker: identical bytes ("A\n") with v3 lineage -> v3, v2 (B), and v1 all visible!
	assertVis("fresh worker sees v3 (creation snapshot)", freshBranch, v3.VersionID, fresh.WorkspaceBaselinePath, fresh.WorkspaceRoot, freshRoots, true)
	assertVis("fresh worker sees v2 (ancestor B)", freshBranch, v2.VersionID, fresh.WorkspaceBaselinePath, fresh.WorkspaceRoot, freshRoots, true)
	assertVis("fresh worker sees v1 (ancestor first A)", freshBranch, v1.VersionID, fresh.WorkspaceBaselinePath, fresh.WorkspaceRoot, freshRoots, true)
}

func TestUnboundJobStartsFromCurrentSource(t *testing.T) {
	for _, next := range []string{"held", "restart"} {
		t.Run(next, func(t *testing.T) {
			f := newLayeredWorkerFixture(t, nil)
			id, err := f.enqueueStacked(t, "")
			testutil.FailErr(t, "claim job", err)
			_, err = f.db.ExecContext(t.Context(), `CREATE TRIGGER reject_binding BEFORE UPDATE OF workspace_relpath ON worker_jobs
				BEGIN SELECT RAISE(ABORT, 'refuse binding'); END`)
			testutil.FailErr(t, "block job binding", err)
			if _, err := f.queue.Branches.ClaimWorkerBranch(t.Context(), id); err == nil {
				t.Fatal("branch accepted without recording its holder")
			}
			_, err = f.db.ExecContext(t.Context(), "DROP TRIGGER reject_binding")
			testutil.FailErr(t, "permit binding", err)
			testutil.FailErr(t, "change source", os.WriteFile(filepath.Join(f.source, "main.go"), []byte("package fresh\n"), 0o644))
			orphan := enginepaths.JobBranchDir(f.branches, f.source, id)
			assertFileHolds(t, filepath.Join(orphan, "main.go"), "package main\n")
			switch next {
			case "held":
				release, err := workspace.AcquireBranchUse(t.Context(), filepath.Dir(f.branches), orphan)
				testutil.FailErr(t, "hold prior view", err)
				_, err = f.queue.Branches.ClaimWorkerBranch(t.Context(), id)
				release()
				if !errors.Is(err, workspace.ErrBranchInUse) {
					t.Fatalf("claim during use: %v", err)
				}
				assertFileHolds(t, filepath.Join(orphan, "main.go"), "package main\n")
			case "restart":
				f.queue.Branches.SetWorkerWorkspaceManager(workspace.NewManager(f.branches, f.selector, workspace.Filesystem{}))
			}
			task, err := f.queue.Branches.ClaimWorkerBranch(t.Context(), id)
			testutil.FailErr(t, "bind job", err)
			path := filepath.Join(task.WorkspaceRoot, "main.go")
			assertFileHolds(t, path, "package fresh\n")
			testutil.FailErr(t, "edit branch", os.WriteFile(path, []byte("package edited\n"), 0o644))
			again, err := f.queue.Branches.ClaimWorkerBranch(t.Context(), id)
			testutil.FailErr(t, "repeat claim", err)
			assertFileHolds(t, filepath.Join(again.WorkspaceRoot, "main.go"), "package edited\n")
		})
	}
}

type unavailableClaimProject struct{}

func (unavailableClaimProject) Get(context.Context, string) (*project.Project, error) {
	return nil, os.ErrPermission
}

func TestClaimWaitsForTheProjectsRoots(t *testing.T) {
	f := newLayeredWorkerFixture(t, nil)
	id, err := f.enqueueStacked(t, "")
	testutil.FailErr(t, "claim job", err)
	f.queue.Branches.SetProjectStore(unavailableClaimProject{})
	if _, err := f.queue.Branches.ClaimWorkerBranch(t.Context(), id); !errors.Is(err, ErrWorkerBranchClaimFailed) {
		t.Fatalf("claim without project roots: %v", err)
	}
	f.queue.Branches.SetProjectStore(project.NewSQLRegistry(f.db))
	testutil.FailErr(t, "change source", os.WriteFile(filepath.Join(f.source, "main.go"), []byte("package recovered\n"), 0o644))
	task, err := f.queue.Branches.ClaimWorkerBranch(t.Context(), id)
	testutil.FailErr(t, "claim with readable project", err)
	assertFileHolds(t, filepath.Join(task.WorkspaceRoot, "main.go"), "package recovered\n")
}
