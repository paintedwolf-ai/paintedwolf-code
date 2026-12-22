package worker

import (
	"bytes"
	"context"
	"io/fs"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter/platform"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/projectroot"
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
		_, err = f.records.AdmitRound(t.Context(), f.coord, workerrecords.Op{ID: "start-" + jobID}, f.workerID, workerrecords.RoundSpec{JobID: jobID, StartedBy: api.WorkerRoundStartedByInstruction, ExecutionTarget: "local", Instruction: "next " + jobID})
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
