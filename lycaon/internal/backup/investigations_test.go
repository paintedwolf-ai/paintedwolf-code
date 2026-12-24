package backup_test

import (
	"database/sql"
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/backup"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testutil"
)

const (
	investigationOwner = "saved"
	ledgerFile         = "bindings.sqlite"
)

func openInvestigation(t *testing.T, path string) *sql.DB {
	t.Helper()
	database, err := sql.Open("sqlite", path)
	testutil.FailErr(t, "open "+path, err)
	database.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = database.Close() })
	return database
}

func investigationValue(t *testing.T, root string) string {
	t.Helper()
	var value string
	database := openInvestigation(t, filepath.Join(root, enginepaths.SessionDatabaseDirName, "chat", investigationOwner+".sqlite"))
	testutil.FailErr(t, "read saved table", database.QueryRowContext(t.Context(), "SELECT value FROM saved").Scan(&value))
	testutil.FailErr(t, "close saved table", database.Close())
	return value
}

func TestSavedInvestigationsReturnWithARestore(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	storePath := filepath.Join(root, "store.db")
	store := testdbfixture.OpenPath(t, storePath)
	chat := filepath.Join(root, enginepaths.SessionDatabaseDirName, "chat")
	testutil.FailErr(t, "chat folder", os.MkdirAll(chat, 0o700))
	ledger := openInvestigation(t, filepath.Join(chat, ledgerFile))
	_, err := ledger.ExecContext(t.Context(), "CREATE TABLE activations(owner TEXT PRIMARY KEY, ready INTEGER); INSERT INTO activations VALUES(?,1)", investigationOwner)
	testutil.FailErr(t, "record investigation", err)
	image := openInvestigation(t, filepath.Join(chat, investigationOwner+".sqlite"))
	_, err = image.ExecContext(t.Context(), "CREATE TABLE saved(value); INSERT INTO saved VALUES('archived')")
	testutil.FailErr(t, "save table", err)

	opts := backup.CreateOpts{ConfigDir: root, DBPath: storePath, SQLDB: store, SchemaUserVersion: db.SchemaVersion, AppVersion: "test"}
	_, err = image.ExecContext(t.Context(), "BEGIN EXCLUSIVE")
	testutil.FailErr(t, "keep the database from being read", err)
	if _, _, err := createArchive(t, t.Context(), opts); !errors.Is(err, backup.ErrCaptureIncomplete) {
		t.Errorf("back up without one investigation: %v", err)
	}
	_, err = image.ExecContext(t.Context(), "ROLLBACK")
	testutil.FailErr(t, "let the database be read", err)

	archive, _, err := createArchive(t, t.Context(), opts)
	testutil.FailErr(t, "back up with the databases open", err)
	_, err = image.ExecContext(t.Context(), "UPDATE saved SET value='later'")
	testutil.FailErr(t, "change after the backup", err)

	result, err := backup.Stage(t.Context(), backup.StageOpts{ConfigDir: root, DBPath: storePath, SQLDB: store, ArchivePath: archivePath(t, archive), SchemaVersion: db.SchemaVersion})
	testutil.FailErr(t, "stage", err)
	for _, database := range []io.Closer{ledger, image, store} {
		testutil.FailErr(t, "close before restart", database.Close())
	}
	testutil.FailErr(t, "apply", backup.ApplyPending(t.Context(), root))
	if got := investigationValue(t, root); got != "archived" {
		t.Errorf("restored value = %q", got)
	}
	if got := investigationValue(t, result.RecoveryCopyPath); got != "later" {
		t.Errorf("recovery copy value = %q", got)
	}
}
