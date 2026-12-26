package backup_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/backup"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestRestoreKeepsEditAfterFinishedWorkerCheckpoint(t *testing.T) {
	t.Parallel()
	fx := setupCheckpointBackupFixture(t)
	ctx := t.Context()
	tree := filepath.Join(fx.root, fx.branchRel)
	testutil.FailErr(t, "create working tree", os.MkdirAll(tree, 0o700))
	file := filepath.Join(tree, "main.go")
	checkpointBytes, err := os.ReadFile(fx.finalPath)
	testutil.FailErr(t, "read published contents", err)
	testutil.FailErr(t, "materialize published file", os.WriteFile(file, checkpointBytes, 0o644))
	_, err = fx.database.ExecContext(ctx, "UPDATE worker_jobs SET status='complete', completed_at='2026-01-01T00:01:00Z', merge_status='pending' WHERE id='job-cp'")
	testutil.FailErr(t, "complete worker round", err)
	const edit = "package later\n"
	testutil.FailErr(t, "edit after completion", os.WriteFile(file, []byte(edit), 0o644))

	archive := filepath.Join(t.TempDir(), "worker.zip")
	manifest, err := backup.Create(ctx, backup.CreateOpts{
		ConfigDir: fx.root, DBPath: filepath.Join(fx.root, "store.db"), SQLDB: fx.database,
		AppVersion: "test", SchemaUserVersion: db.SchemaVersion,
	}, archive)
	testutil.FailErr(t, "create backup", err)
	testutil.FailErr(t, "close source database", fx.database.Close())
	testutil.FailErr(t, "remove source installation", os.RemoveAll(fx.root))

	restored := t.TempDir()
	_, err = backup.Stage(ctx, backup.StageOpts{ConfigDir: restored, ArchivePath: archive, SchemaVersion: db.SchemaVersion})
	testutil.FailErr(t, "stage backup", err)
	testutil.FailErr(t, "apply backup", backup.ApplyPending(ctx, restored))
	blob, err := os.ReadFile(filepath.Join(restored, "worker-recovery", "checkpoints", "blobs", fx.finalSHA))
	testutil.FailErr(t, "read restored checkpoint", err)
	if string(blob) != "package after\n" {
		t.Fatalf("restored checkpoint = %q", blob)
	}
	got, err := os.ReadFile(filepath.Join(restored, fx.branchRel, "main.go"))
	if err != nil || string(got) != edit {
		t.Fatalf("restored checkpoint = %q, retained trees = %v, restored file = %q (%v), want %q", blob, manifest.RetainedBranchTrees, got, err, edit)
	}
}
