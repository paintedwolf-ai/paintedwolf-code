package projectremoval

import (
	"archive/zip"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/backup"
	"github.com/lycaon/lycaon/internal/bloblifecycle"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/eventoutbox"
	"github.com/lycaon/lycaon/internal/events"
	sessionstore "github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	wire "github.com/lycaon/lycaon/pkg/api"
)

func openReplyStore(t *testing.T, dataDir string) (*db.Store, *sessionstore.Repositories, string) {
	t.Helper()
	sqlDB := testdbfixture.OpenPath(t, filepath.Join(dataDir, "store.db"))
	repos := sessionstore.NewSQL(sqlDB)
	repos.SetDataDir(dataDir)
	repos.SetEventOutbox(eventoutbox.New(sqlDB, events.NewMemoryHub()), &events.Publisher{})
	sess, err := repos.Sessions.Create(t.Context(), wire.CreateSessionRequest{Posture: wire.SessionPostureBuild}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)
	return sqlDB, repos, sess.ID
}

func saveReply(t *testing.T, repos *sessionstore.Repositories, sessionID, text string) {
	t.Helper()
	ctx := t.Context()
	exec, err := repos.Turns.BeginTurn(ctx, sessionstore.TurnStart{
		SessionID: sessionID,
		ProjectID: testdbseed.DefaultProjectID,
		Origin:    sessionstore.TurnOriginUser,
		InputJSON: "{}",
	})
	testutil.FailErr(t, "begin turn", err)
	_, err = repos.Turns.SettleModelOutput(ctx, sessionstore.ModelOutput{
		ID:            uuid.NewString(),
		TurnAttemptID: exec.Attempt.ID,
		SessionID:     sessionID,
		Iteration:     1,
		MessageID:     uuid.NewString(),
		Content:       text,
	})
	testutil.FailErr(t, "settle reply", err)
}

func seedManagedProjectFiles(t *testing.T, dataDir, projectID string) (string, map[string]string) {
	t.Helper()
	original, _, err := (ManagedFiles{DataDir: dataDir}).paths(projectID, uuid.NewString())
	testutil.FailErr(t, "managed paths", err)
	files := map[string]string{
		"a.txt":        "alpha payload",
		"nested/b.txt": "beta payload",
	}
	for rel, body := range files {
		full := filepath.Join(original, filepath.FromSlash(rel))
		testutil.FailErr(t, "mkdir "+rel, os.MkdirAll(filepath.Dir(full), 0o700))
		testutil.FailErr(t, "write "+rel, os.WriteFile(full, []byte(body), 0o600))
	}
	return original, files
}

func assertBackupProjectFiles(t *testing.T, dataDir string, sqlDB *db.Store, projectID string, expected map[string]string, wantPresent bool) {
	t.Helper()
	dest := filepath.Join(t.TempDir(), "backup.zip")
	_, err := backup.Create(t.Context(), backup.CreateOpts{
		ConfigDir:         dataDir,
		SQLDB:             sqlDB,
		DBPath:            filepath.Join(dataDir, "store.db"),
		AppVersion:        "test",
		SchemaUserVersion: db.SchemaVersion,
		Now:               time.Date(2026, 7, 28, 15, 0, 0, 0, time.UTC),
	}, dest)
	testutil.FailErr(t, "backup.Create", err)

	zr, err := zip.OpenReader(dest)
	testutil.FailErr(t, "open backup zip", err)
	defer func() { _ = zr.Close() }()

	prefix := "projects/" + projectID + "/"
	found := map[string]string{}
	for _, f := range zr.File {
		if strings.HasPrefix(f.Name, "pending-project-removals/") {
			t.Fatalf("backup included staged removal entry %q", f.Name)
		}
		if !strings.HasPrefix(f.Name, prefix) {
			continue
		}
		rel := strings.TrimPrefix(f.Name, prefix)
		if strings.HasPrefix(rel, ".removal-") {
			continue
		}
		rc, err := f.Open()
		testutil.FailErr(t, "open zip entry "+f.Name, err)
		body, err := io.ReadAll(rc)
		_ = rc.Close()
		testutil.FailErr(t, "read zip entry "+f.Name, err)
		found[rel] = string(body)
	}
	if !wantPresent {
		if len(found) != 0 {
			t.Fatalf("expected project files absent from backup, got %v", found)
		}
		return
	}
	if len(found) != len(expected) {
		t.Fatalf("backup project files = %v, want whole set %v", found, expected)
	}
	for rel, want := range expected {
		if found[rel] != want {
			t.Fatalf("backup file %s = %q, want %q", rel, found[rel], want)
		}
	}
}

// TestProjectRemovalWhileBackupHeldDoesNotBlockReplySave verifies that starting
// project removal while a backup holds the bloblifecycle read lock does not
// block saving a chat reply, defers managed-file cleanup cleanly, and completes
// cleanup through recovery once the backup finishes.
func TestProjectRemovalWhileBackupHeldDoesNotBlockReplySave(t *testing.T) {
	dataDir := t.TempDir()
	_, repos, sessID := openReplyStore(t, dataDir)
	o, _, projectID := fixture(t)
	o.Managed = ManagedFiles{DataDir: dataDir}
	original, _ := seedManagedProjectFiles(t, dataDir, projectID)
	req := review(t, o, projectID)

	releaseBackup := bloblifecycle.AcquirePublication(dataDir)
	result, err := o.Remove(t.Context(), projectID, req)
	testutil.FailErr(t, "remove while backup held", err)
	if result.ProjectState != "deleted" || result.ManagedFilesState != wire.ManagedFilesStatePending {
		t.Fatalf("result while backup held = %+v, want deleted + pending", result)
	}

	// Saving a reply needs the same bloblifecycle read lock and must not block.
	saveReply(t, repos, sessID, "reply saved during backup and project removal")

	if _, err := os.Stat(original); err != nil {
		t.Fatalf("original project dir disappeared while backup held: %v", err)
	}

	releaseBackup()
	testutil.FailErr(t, "recover after backup release", o.Recover(t.Context()))

	settled, err := o.Result(t.Context(), projectID, req.OperationID)
	testutil.FailErr(t, "read settled removal", err)
	if settled.ManagedFilesState != wire.ManagedFilesStateRemoved {
		t.Fatalf("managed_files_state after recovery = %q, want removed", settled.ManagedFilesState)
	}
	if _, err := os.Stat(original); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("original project dir remained after recovery: %v", err)
	}
}

// TestProjectRemovalHeldAtDeletionDoesNotBlockReplySave verifies that holding
// recursive deletion after staging does not hold the bloblifecycle write lock
// and therefore never blocks saving a chat reply.
func TestProjectRemovalHeldAtDeletionDoesNotBlockReplySave(t *testing.T) {
	dataDir := t.TempDir()
	_, repos, sessID := openReplyStore(t, dataDir)
	projectID := uuid.NewString()
	opID := uuid.NewString()
	original, _ := seedManagedProjectFiles(t, dataDir, projectID)

	enteredDelete := make(chan struct{})
	releaseDelete := make(chan struct{})
	m := ManagedFiles{
		DataDir: dataDir,
		removeAll: func(root *os.Root, staged string) error {
			close(enteredDelete)
			<-releaseDelete
			return root.RemoveAll(staged)
		},
	}
	testutil.FailErr(t, "prepare", m.Prepare(t.Context(), projectID, opID))

	type outcome struct {
		state wire.ManagedFilesState
		err   error
	}
	done := make(chan outcome, 1)
	go func() {
		state, err := m.Remove(t.Context(), projectID, opID, true)
		done <- outcome{state: state, err: err}
	}()

	<-enteredDelete
	saveReply(t, repos, sessID, "reply saved while recursive deletion runs")
	close(releaseDelete)

	got := <-done
	testutil.FailErr(t, "remove", got.err)
	if got.state != wire.ManagedFilesStateRemoved {
		t.Fatalf("state = %q, want removed", got.state)
	}
	if _, err := os.Stat(original); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("original project dir remained: %v", err)
	}
}

// TestBackupAtEachProjectRemovalStepSeesWholeOrAbsentFiles takes a real backup
// archive at every stage of project removal and verifies the project's files
// are either whole in the archive or completely absent (never half-deleted).
func TestBackupAtEachProjectRemovalStepSeesWholeOrAbsentFiles(t *testing.T) {
	dataDir := t.TempDir()
	sqlDB, _, _ := openReplyStore(t, dataDir)
	o, _, projectID := fixture(t)
	_, files := seedManagedProjectFiles(t, dataDir, projectID)
	req := review(t, o, projectID)

	// Step 1: before Prepare.
	assertBackupProjectFiles(t, dataDir, sqlDB, projectID, files, true)

	enteredDelete := make(chan struct{})
	releaseDelete := make(chan struct{})
	m := ManagedFiles{
		DataDir: dataDir,
		removeAll: func(root *os.Root, staged string) error {
			// Delete one leaf before pausing so the staged directory is half-deleted.
			if err := root.Remove(filepath.Join(staged, "a.txt")); err != nil {
				return err
			}
			close(enteredDelete)
			<-releaseDelete
			return root.RemoveAll(staged)
		},
	}
	o.Managed = m

	// Step 2: after Prepare (before deletion).
	testutil.FailErr(t, "prepare", m.Prepare(t.Context(), projectID, req.OperationID))
	assertBackupProjectFiles(t, dataDir, sqlDB, projectID, files, true)

	// Step 3: after DB deletion while Remove deferred due to an active backup lock.
	releaseBackup := bloblifecycle.AcquirePublication(dataDir)
	state, err := m.Remove(t.Context(), projectID, req.OperationID, true)
	if !errors.Is(err, errLifecycleBusy) || state != wire.ManagedFilesStatePending {
		t.Fatalf("Remove while backup held = (%q, %v), want pending + errLifecycleBusy", state, err)
	}
	releaseBackup()
	assertBackupProjectFiles(t, dataDir, sqlDB, projectID, files, true)

	// Step 4: after rename, paused mid-deletion (one leaf removed, one remaining).
	done := make(chan error, 1)
	go func() {
		st, rmErr := m.Remove(t.Context(), projectID, req.OperationID, true)
		if rmErr != nil {
			done <- rmErr
			return
		}
		if st != wire.ManagedFilesStateRemoved {
			done <- errors.New("unexpected state: " + string(st))
			return
		}
		done <- nil
	}()
	<-enteredDelete
	assertBackupProjectFiles(t, dataDir, sqlDB, projectID, files, false)
	close(releaseDelete)
	testutil.FailErr(t, "finish remove", <-done)

	// Step 5: after Remove completes.
	assertBackupProjectFiles(t, dataDir, sqlDB, projectID, files, false)
}
