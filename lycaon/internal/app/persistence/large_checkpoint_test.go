package persistence

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/backup"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/exec"
	"github.com/lycaon/lycaon/internal/gitexec"
	"github.com/lycaon/lycaon/internal/layeredfs/checkpoint"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/gittest"
)

const retainedGitObjects = "worker-branches/.adapter/privategit/retained-store/objects"

// seedCheckpointedWorker records a worker whose only copy is a published checkpoint over a
// repository with fileCount files, and returns the repository's commit.
func seedCheckpointedWorker(t *testing.T, database *db.Store, root string, fileCount int) string {
	t.Helper()
	repo := t.TempDir()
	gittest.Run(t, repo, "init", "--bare", "-q")
	var stream bytes.Buffer
	stream.WriteString("commit refs/heads/main\ncommitter Test <test@example.com> 1700000000 +0000\ndata 6\nworker\n")
	for i := range fileCount {
		body := fmt.Sprintf("blob-%05d\n", i)
		fmt.Fprintf(&stream, "M 100644 inline f/%05d\ndata %d\n%s\n", i, len(body), body)
	}
	// The second line of this name reads like an object.
	fmt.Fprintf(&stream, "M 100644 inline \"line\\n%s\"\ndata 0\n\n", strings.Repeat("a", 40))
	out, code, err := gitexec.Run(t.Context(), repo, []string{"fast-import", "--quiet"}, gitexec.Opts{Profile: gitexec.ProfileHermetic, Input: stream.Bytes()})
	if err != nil || code != 0 {
		t.Fatalf("import worker repository: code %d, %v: %s", code, err, out)
	}
	gittest.Run(t, repo, "repack", "-a", "-d", "-q")
	commit := strings.TrimSpace(gittest.Run(t, repo, "rev-parse", "refs/heads/main"))
	objects := filepath.Join(root, filepath.FromSlash(retainedGitObjects))
	testutil.FailErr(t, "create retained store", os.MkdirAll(filepath.Dir(objects), 0o700))
	testutil.FailErr(t, "retain worker objects", os.CopyFS(objects, os.DirFS(filepath.Join(repo, "objects"))))

	const branch = "worker-branches/0123456789abcdef/job-large"
	testdbseed.InsertProject(t, database, testdbseed.DefaultProjectID)
	_, err = database.ExecContext(t.Context(),
		`INSERT INTO worker_jobs(id,project_id,agent_type,prompt,brief,workspace_relpath,created_at) VALUES('job-large',?,'implementer','work','work',?,'2026-01-01T00:00:00Z')`,
		testdbseed.DefaultProjectID, branch)
	testutil.FailErr(t, "insert worker", err)
	storeDir := filepath.Join(root, "worker-recovery", "checkpoints")
	write := func(path string, value any) {
		raw, err := json.Marshal(value)
		testutil.FailErr(t, "encode "+filepath.Base(path), err)
		testutil.FailErr(t, "create folder of "+filepath.Base(path), os.MkdirAll(filepath.Dir(path), 0o700))
		testutil.FailErr(t, "write "+filepath.Base(path), os.WriteFile(path, raw, 0o600))
	}
	write(filepath.Join(storeDir, "checkpoints", "cp-1", "manifest.json"), checkpoint.Manifest{
		CheckpointID: "cp-1", FormatVersion: checkpoint.FormatVersion, WorkerID: "job-large", TaskID: "job-large", ProjectID: testdbseed.DefaultProjectID,
		PrivateGit: checkpoint.PrivateGitSnapshot{HeadRef: "refs/heads/main", Refs: map[string]string{"refs/heads/main": commit}, RetainedObjects: []string{commit}},
	})
	write(filepath.Join(root, branch+".meta", "state.json"), map[string]any{
		"format_version": 2, "snapshot_complete": true, "last_published_checkpoint_id": "cp-1", "checkpoint_store_dir": storeDir,
		"roots": []map[string]any{{"id": "primary", "path": "/tmp/project", "label": "primary", "is_primary": true}},
	})
	return commit
}

// A worker's repository whose object lists pass the capture limit goes through an application
// update, the start after it, and a backup, and comes back whole from both copies.
func TestLargeWorkerRepositorySurvivesUpdateAndBackup(t *testing.T) {
	ctx := t.Context()
	root := t.TempDir()
	dbPath := filepath.Join(root, "store.db")
	database := testdbfixture.OpenPath(t, dbPath)
	const files = 24000
	commit := seedCheckpointedWorker(t, database, root, files)
	testutil.FailErr(t, "stamp older application", db.New(database).UpsertStoreMeta(ctx, db.UpsertStoreMetaParams{Key: "app_version", Value: "0.0.1"}))
	testutil.FailErr(t, "close source", database.Close())

	verify := func(name, dataDir string) {
		t.Helper()
		repo := t.TempDir()
		gittest.Run(t, repo, "init", "--bare", "-q")
		testutil.FailErr(t, "remove empty objects", os.RemoveAll(filepath.Join(repo, "objects")))
		testutil.FailErr(t, "read objects of "+name, os.CopyFS(filepath.Join(repo, "objects"), os.DirFS(filepath.Join(dataDir, filepath.FromSlash(retainedGitObjects)))))
		listed := 0
		_, code, err := gitexec.RunLines(ctx, repo, []string{"rev-list", "--objects", commit}, gitexec.Opts{Profile: gitexec.ProfileHermetic}, func(line []byte) error {
			listed += len(line) + 1
			return nil
		})
		if err != nil || code != 0 || listed <= exec.DefaultMaxOutputBytes {
			t.Fatalf("%s lists %d bytes of objects (code %d, %v), want more than %d", name, listed, code, err, exec.DefaultMaxOutputBytes)
		}
		if got, want := gittest.Run(t, repo, "cat-file", "-p", fmt.Sprintf("%s:f/%05d", commit, files-1)), fmt.Sprintf("blob-%05d\n", files-1); got != want {
			t.Fatalf("%s: last file = %q, want %q", name, got, want)
		}
	}
	verify("the source", root)

	runtime := &Runtime{logger: slog.Default()}
	database, err := runtime.openUpgradeableStore(ctx, dbPath)
	testutil.FailErr(t, "start after the application update", err)
	defer database.Close()

	restored := t.TempDir()
	testutil.FailErr(t, "relocate recovery", os.CopyFS(filepath.Join(restored, db.UpgradeRecoveryDirName), os.DirFS(filepath.Join(root, db.UpgradeRecoveryDirName))))
	_, err = backup.StageLatestUpgradeRecovery(ctx, backup.StageOpts{ConfigDir: restored, SchemaVersion: db.SchemaVersion})
	testutil.FailErr(t, "stage the copy made before the update", err)
	testutil.FailErr(t, "apply the copy made before the update", backup.ApplyPending(ctx, restored))
	verify("the copy made before the update", restored)

	archive := filepath.Join(t.TempDir(), "backup.zip")
	_, err = backup.Create(ctx, backup.CreateOpts{ConfigDir: root, DBPath: dbPath, SQLDB: database, AppVersion: "1.0.0", SchemaUserVersion: db.SchemaVersion}, archive)
	testutil.FailErr(t, "create backup", err)
	fromBackup := t.TempDir()
	_, err = backup.Stage(ctx, backup.StageOpts{ConfigDir: fromBackup, ArchivePath: archive, SchemaVersion: db.SchemaVersion})
	testutil.FailErr(t, "stage backup", err)
	testutil.FailErr(t, "apply backup", backup.ApplyPending(ctx, fromBackup))
	verify("the backup", fromBackup)
}

// The start after an update names damage only when a retained file was read and found wrong.
func TestStartAfterUpdateSeparatesDamageFromAnUnreadCheckpoint(t *testing.T) {
	for _, tc := range []struct {
		name   string
		spoil  func(manifest string) error
		reason db.RecoveryReason
	}{
		{"damaged", func(manifest string) error { return os.WriteFile(manifest, []byte("{"), 0o600) }, db.RecoveryReasonIntegrityFailed},
		{"unreadable", func(manifest string) error { return os.Chmod(manifest, 0) }, db.RecoveryReasonStorageUnavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			dbPath := filepath.Join(root, "store.db")
			database := testdbfixture.OpenPath(t, dbPath)
			seedCheckpointedWorker(t, database, root, 1)
			pending := filepath.Join(root, db.UpgradeRecoveryDirName, "pending.json")
			testutil.FailErr(t, "create recovery folder", os.MkdirAll(filepath.Dir(pending), 0o700))
			testutil.FailErr(t, "mark the update unfinished", os.WriteFile(pending, []byte("{}"), 0o600))
			testutil.FailErr(t, "spoil manifest", tc.spoil(filepath.Join(root, "worker-recovery", "checkpoints", "checkpoints", "cp-1", "manifest.json")))

			err := (&Runtime{logger: slog.Default()}).prepareUpgradeReadiness(t.Context(), database, dbPath)
			var refused *db.StoreIncompatibleError
			if !errors.As(recoveryStateFailure(err, db.SchemaVersion, "test"), &refused) || refused.Reason != tc.reason {
				t.Fatalf("start failed with %v, want reason %v", err, tc.reason)
			}
		})
	}
}
