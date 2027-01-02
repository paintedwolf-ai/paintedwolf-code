package worker

import (
	"bytes"
	"database/sql"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/layeredfs/checkpoint"
	"github.com/lycaon/lycaon/internal/sourceblob"
	"github.com/lycaon/lycaon/internal/testbaseline"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/workspacebaseline"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestLargeFileLandingDecidesByDigest(t *testing.T) {
	size := workspacebaseline.MaxContentBytes + 1
	baseBytes := bytes.Repeat([]byte("A"), size)
	workerBytes := bytes.Repeat([]byte("W"), size)
	projectBytes := bytes.Repeat([]byte("P"), size)
	sameBytes := bytes.Repeat([]byte("S"), size)

	t.Run("changed by worker only", func(t *testing.T) {
		f := overlayNewSQLFixture(t, map[string][]byte{
			"large.bin": baseBytes,
			"note.txt":  []byte("start\n"),
		})
		f.seedPendingWorker(t, "job-worker-edit", []string{"."}, map[string][]byte{"large.bin": workerBytes}, nil)

		res, err := f.merge.PromoteOverlay(t.Context(), f.parent, "job-worker-edit", api.PromoteOverlayInput{})
		testutil.FailErr(t, "promote", err)
		if res.Status != api.WorkerMergeStatusMerged || len(res.Conflicts) != 0 {
			t.Fatalf("promote = %+v, want clean merge", res)
		}
		got, err := os.ReadFile(filepath.Join(f.primary, "large.bin"))
		testutil.FailErr(t, "read landed", err)
		if !bytes.Equal(got, workerBytes) {
			t.Fatalf("project file did not receive worker bytes (len=%d)", len(got))
		}
	})

	t.Run("deleted by worker only", func(t *testing.T) {
		f := overlayNewSQLFixture(t, map[string][]byte{
			"large.bin": baseBytes,
			"note.txt":  []byte("start\n"),
		})
		f.seedPendingWorker(t, "job-worker-del", []string{"."}, nil, []string{"large.bin"})

		res, err := f.merge.PromoteOverlay(t.Context(), f.parent, "job-worker-del", api.PromoteOverlayInput{})
		testutil.FailErr(t, "promote", err)
		if res.Status != api.WorkerMergeStatusMerged || len(res.Conflicts) != 0 {
			t.Fatalf("promote = %+v, want clean delete", res)
		}
		if _, err := os.Stat(filepath.Join(f.primary, "large.bin")); !os.IsNotExist(err) {
			t.Fatalf("expected large.bin deleted, stat err = %v", err)
		}
	})

	t.Run("changed by project only", func(t *testing.T) {
		f := overlayNewSQLFixture(t, map[string][]byte{
			"large.bin": baseBytes,
			"note.txt":  []byte("start\n"),
		})
		f.seedPendingWorker(t, "job-proj-edit", []string{"."}, map[string][]byte{"note.txt": []byte("done\n")}, nil)
		testutil.FailErr(t, "project edit", os.WriteFile(filepath.Join(f.primary, "large.bin"), projectBytes, 0o644))

		stored, found := f.svcs.Queue.reads.Get("job-proj-edit")
		if !found {
			t.Fatal("stored task missing")
		}
		liveTask := *stored
		liveTask.WorkspaceOverlayPath = ""
		assessment, err := AssessPromotePaths3Way(t.Context(), f.merge, ChatResults{SessionID: f.parent}, &liveTask, []string{"large.bin", "note.txt"})
		testutil.FailErr(t, "assess", err)
		if len(assessment.Conflicts) != 0 {
			t.Fatalf("conflicts = %+v, want none when only project changed large.bin", assessment.Conflicts)
		}

		res, err := f.merge.PromoteOverlay(t.Context(), f.parent, "job-proj-edit", api.PromoteOverlayInput{})
		testutil.FailErr(t, "promote", err)
		if res.Status != api.WorkerMergeStatusMerged || len(res.Conflicts) != 0 {
			t.Fatalf("promote = %+v, want clean merge", res)
		}
		got, err := os.ReadFile(filepath.Join(f.primary, "large.bin"))
		testutil.FailErr(t, "read project", err)
		if !bytes.Equal(got, projectBytes) {
			t.Fatalf("project version was not preserved")
		}
	})

	t.Run("both changed", func(t *testing.T) {
		f := overlayNewSQLFixture(t, map[string][]byte{
			"large.bin": baseBytes,
			"note.txt":  []byte("start\n"),
		})
		f.seedPendingWorker(t, "job-both-edit", []string{"."}, map[string][]byte{"large.bin": workerBytes}, nil)
		testutil.FailErr(t, "project edit", os.WriteFile(filepath.Join(f.primary, "large.bin"), projectBytes, 0o644))

		stored, found := f.svcs.Queue.reads.Get("job-both-edit")
		if !found {
			t.Fatal("stored task missing")
		}
		assessment, err := AssessPromotePaths3Way(t.Context(), f.merge, ChatResults{SessionID: f.parent}, stored, []string{"large.bin"})
		testutil.FailErr(t, "assess", err)
		if len(assessment.Conflicts) != 1 {
			t.Fatalf("conflicts = %+v, want 1 conflict", assessment.Conflicts)
		}
		if len(assessment.Conflicts[0].why) == 0 || assessment.Conflicts[0].why[0] != (conflictWhy{Cause: CauseBaseTooLarge}) {
			t.Fatalf("why = %+v, want %+v", assessment.Conflicts[0].why, conflictWhy{Cause: CauseBaseTooLarge})
		}

		res, err := f.merge.PromoteOverlay(t.Context(), f.parent, "job-both-edit", api.PromoteOverlayInput{})
		if err == nil || len(res.Conflicts) != 1 {
			t.Fatalf("promote = (%+v, %v), want conflict rejection", res, err)
		}
		got, err := os.ReadFile(filepath.Join(f.primary, "large.bin"))
		testutil.FailErr(t, "read project", err)
		if !bytes.Equal(got, projectBytes) {
			t.Fatalf("project version should remain untouched on conflict")
		}
	})

	t.Run("both the same", func(t *testing.T) {
		f := overlayNewSQLFixture(t, map[string][]byte{
			"large.bin": baseBytes,
			"note.txt":  []byte("start\n"),
		})
		f.seedPendingWorker(t, "job-both-same", []string{"."}, map[string][]byte{"large.bin": sameBytes}, nil)
		testutil.FailErr(t, "project edit", os.WriteFile(filepath.Join(f.primary, "large.bin"), sameBytes, 0o644))

		res, err := f.merge.PromoteOverlay(t.Context(), f.parent, "job-both-same", api.PromoteOverlayInput{})
		testutil.FailErr(t, "promote", err)
		if res.Status != api.WorkerMergeStatusMerged || len(res.Conflicts) != 0 {
			t.Fatalf("promote = %+v, want clean merge", res)
		}
		got, err := os.ReadFile(filepath.Join(f.primary, "large.bin"))
		testutil.FailErr(t, "read project", err)
		if !bytes.Equal(got, sameBytes) {
			t.Fatalf("project bytes mismatch")
		}
	})

	t.Run("mode only", func(t *testing.T) {
		f := overlayNewSQLFixture(t, map[string][]byte{
			"large.bin": baseBytes,
			"note.txt":  []byte("start\n"),
		})
		ctx := t.Context()
		var rootID string
		testutil.FailErr(t, "lookup project root id", f.sqlDB.QueryRowContext(
			ctx, `SELECT id FROM project_roots WHERE project_id = ? AND path = ? LIMIT 1`,
			testdbseed.DefaultProjectID, f.primary,
		).Scan(&rootID))
		_, err := f.svcs.Queue.Enqueue(ctx, api.WorkerTask{
			ID:              "job-mode-only",
			ParentSessionID: f.parent,
			ProjectID:       testdbseed.DefaultProjectID,
			WorkspacePath:   f.primary,
			WorkspaceRootID: rootID,
			AgentType:       "implementer",
			Prompt:          "chmod large.bin",
			Brief:           "chmod large.bin",
			Scope:           &api.TaskScope{Mode: api.TaskScopeModeWrite, Paths: []string{"."}},
		})
		testutil.FailErr(t, "enqueue", err)
		_, err = f.svcs.Queue.ClaimNext(ctx, ClaimRequest{
			ProjectID:       testdbseed.DefaultProjectID,
			ClaimedBy:       "overlay-poller",
			ExecutionTarget: api.ExecutionTargetLocal,
		})
		testutil.FailErr(t, "claim", err)
		branch := filepath.Join(f.dataDir, "worker-branches", "job-mode-only")
		overlayCopyDirFiles(t, f.primary, branch)
		baselinePath := testbaseline.Durable(t, rootID, f.sqlDB, "job-mode-only", f.primary)
		testbaseline.RecordBranch(t, rootID, f.primary, branch)
		bound, err := f.svcs.Queue.store.SetWorkerWorkspace(ctx, "job-mode-only", branch, baselinePath)
		testutil.FailErr(t, "bind workspace", err)
		if !bound {
			t.Fatal("SetWorkerWorkspace returned false")
		}
		testutil.FailErr(t, "worker chmod", os.Chmod(filepath.Join(branch, "large.bin"), 0o755))
		claimed := readBoundWorker(t, f.svcs.Queue.reads, "job-mode-only")
		won, err := f.svcs.Queue.Complete(ctx, claimed, api.WorkerResult{Status: "complete", Summary: "chmod done"})
		testutil.FailErr(t, "complete", err)
		if !won {
			t.Fatal("Complete did not commit")
		}
		// Live mode-only landing through PromoteOverlay (keeps WorkspaceOverlayPath empty
		// so observeLiveLanding merges mode bits on the live branch).
		_, err = f.sqlDB.ExecContext(ctx, `UPDATE worker_jobs SET workspace_overlay_path = '' WHERE id = 'job-mode-only'`)
		testutil.FailErr(t, "clear overlay for live mode landing", err)

		res, err := f.merge.PromoteOverlay(ctx, f.parent, "job-mode-only", api.PromoteOverlayInput{})
		testutil.FailErr(t, "promote", err)
		if res.Status != api.WorkerMergeStatusMerged || len(res.Conflicts) != 0 {
			t.Fatalf("promote = %+v, want clean mode landing", res)
		}
		info, err := os.Stat(filepath.Join(f.primary, "large.bin"))
		testutil.FailErr(t, "stat project", err)
		if info.Mode().Perm() != 0o755 {
			t.Fatalf("mode = %o, want 0755", info.Mode().Perm())
		}
		got, err := os.ReadFile(filepath.Join(f.primary, "large.bin"))
		testutil.FailErr(t, "read project", err)
		if !bytes.Equal(got, baseBytes) {
			t.Fatalf("content changed on mode-only landing")
		}
	})
}

func TestLegacyDigestlessLargeBaselineAnswersAsBefore(t *testing.T) {
	storage := t.TempDir()
	blobs := sourceblob.New(filepath.Join(storage, "blobs"))
	legacyPath := filepath.Join(storage, "legacy-digestless.db")
	dbHandle, err := sql.Open("sqlite", legacyPath)
	testutil.FailErr(t, "open legacy db", err)
	_, err = dbHandle.ExecContext(t.Context(), `
		CREATE TABLE manifest(version INTEGER PRIMARY KEY CHECK(version=2)) STRICT;
		CREATE TABLE files(root_id TEXT NOT NULL CHECK(root_id <> ''), scope_rel TEXT NOT NULL CHECK(scope_rel <> ''), path TEXT NOT NULL, size INTEGER NOT NULL, mtime_ns INTEGER NOT NULL, sha256 TEXT NOT NULL, opaque INTEGER NOT NULL, mode INTEGER NOT NULL, link_target TEXT NOT NULL, deleted INTEGER NOT NULL, PRIMARY KEY(root_id, scope_rel)) STRICT, WITHOUT ROWID;
		CREATE INDEX files_path ON files(path);
		INSERT INTO manifest VALUES(2);
		INSERT INTO files(root_id, scope_rel, path, size, mtime_ns, sha256, opaque, mode, link_target, deleted)
		VALUES('root', 'large.bin', 'large.bin', 2097153, 123456, '', 1, 420, '', 0);
	`)
	testutil.FailErr(t, "seed legacy db", err)
	testutil.FailErr(t, "close legacy db", dbHandle.Close())

	baseline, err := workspacebaseline.Open(t.Context(), legacyPath, blobs)
	testutil.FailErr(t, "open legacy baseline", err)
	defer func() { _ = baseline.Close() }()

	size := workspacebaseline.MaxContentBytes + 1
	projContent := checkpoint.HeldContent(bytes.Repeat([]byte("A"), size))
	workContent := checkpoint.HeldContent(bytes.Repeat([]byte("W"), size))
	projectSnap := promotePrimarySnapshot{exists: true, content: projContent, mode: 0o644}

	// Worker modified -> base_too_large (no digest to prove project was unchanged).
	liveEdit := &liveLanding{mode: 0o644, worker: promotePrimarySnapshot{exists: true, content: workContent, mode: 0o644}}
	verdict := assessFileContent(t.Context(), "large.bin", baseline, projectSnap, liveEdit, workContent, true)
	if !verdict.isConflict || len(verdict.conflict.why) == 0 || verdict.conflict.why[0] != (conflictWhy{Cause: CauseBaseTooLarge}) {
		t.Fatalf("worker edit on legacy baseline = %+v, want base_too_large", verdict.conflict)
	}

	// Worker deleted -> base_too_large with side=worker.
	liveDel := &liveLanding{mode: 0o644}
	verdict = assessFileContent(t.Context(), "large.bin", baseline, projectSnap, liveDel, checkpoint.Content{}, false)
	if !verdict.isConflict || len(verdict.conflict.why) == 0 || verdict.conflict.why[0] != (conflictWhy{Cause: CauseBaseTooLarge, Side: sideWorker}) {
		t.Fatalf("worker delete on legacy baseline = %+v, want base_too_large/worker", verdict.conflict)
	}

	// Project deleted -> base_too_large with side=project.
	verdict = assessFileContent(t.Context(), "large.bin", baseline, promotePrimarySnapshot{}, liveEdit, workContent, true)
	if !verdict.isConflict || len(verdict.conflict.why) == 0 || verdict.conflict.why[0] != (conflictWhy{Cause: CauseBaseTooLarge, Side: sideProject}) {
		t.Fatalf("project delete on legacy baseline = %+v, want base_too_large/project", verdict.conflict)
	}
}
