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
	"github.com/lycaon/lycaon/internal/howl/workspace"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testutil"
)

const (
	investigationKey = "saved"
	ledgerFile       = "bindings.sqlite"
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
	database := openInvestigation(t, filepath.Join(root, enginepaths.SessionDatabaseDirName, "chat", investigationKey+".sqlite"))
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
	_, err := ledger.ExecContext(t.Context(), "CREATE TABLE activations(database_key TEXT PRIMARY KEY, ready INTEGER); INSERT INTO activations VALUES(?,1)", investigationKey)
	testutil.FailErr(t, "record investigation", err)
	image := openInvestigation(t, filepath.Join(chat, investigationKey+".sqlite"))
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

func TestBackupAndRestorePreserveForeignLedgerAlongsideHealthyChat(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	root := t.TempDir()
	storePath := filepath.Join(root, "store.db")
	store := testdbfixture.OpenPath(t, storePath)
	t.Cleanup(func() { _ = store.Close() })

	sessionsRoot := filepath.Join(root, enginepaths.SessionDatabaseDirName)

	// Foreign chat with same-width changed columns ("owner" instead of "database_key"/"holder").
	foreignDir := filepath.Join(sessionsRoot, "foreign")
	testutil.FailErr(t, "foreign chat folder", os.MkdirAll(foreignDir, 0o700))
	foreignLedger := openInvestigation(t, filepath.Join(foreignDir, ledgerFile))
	_, err := foreignLedger.ExecContext(ctx, `
		CREATE TABLE activations (owner TEXT PRIMARY KEY, ready INTEGER NOT NULL CHECK(ready IN (0,1)));
		CREATE TABLE namespaces (scope TEXT PRIMARY KEY, name TEXT NOT NULL);
		CREATE TABLE generations (scope TEXT PRIMARY KEY, epoch INTEGER NOT NULL);
		CREATE TABLE reservations (scope TEXT NOT NULL, name TEXT COLLATE NOCASE NOT NULL, owner TEXT NOT NULL, PRIMARY KEY(scope,name));
		CREATE TABLE incarnations (scope TEXT NOT NULL, owner TEXT NOT NULL, retired INTEGER NOT NULL DEFAULT 0, PRIMARY KEY(scope,owner));
		INSERT INTO activations VALUES('a', 1);
	`)
	testutil.FailErr(t, "seed foreign ledger", err)
	testutil.FailErr(t, "close foreign ledger", foreignLedger.Close())
	for _, key := range []string{"a", "b"} {
		img := openInvestigation(t, filepath.Join(foreignDir, key+".sqlite"))
		_, err := img.ExecContext(ctx, "CREATE TABLE saved(value); INSERT INTO saved VALUES(?)", key)
		testutil.FailErr(t, "seed foreign image "+key, err)
		testutil.FailErr(t, "close foreign image "+key, img.Close())
	}

	// Healthy chat with current ledger recording only "kept", plus an unrecorded image.
	healthyDir := filepath.Join(sessionsRoot, "healthy")
	testutil.FailErr(t, "healthy chat folder", os.MkdirAll(healthyDir, 0o700))
	healthyLedger := openInvestigation(t, filepath.Join(healthyDir, ledgerFile))
	_, err = workspace.OpenLedger(ctx, healthyLedger)
	testutil.FailErr(t, "open healthy ledger", err)
	_, err = healthyLedger.ExecContext(ctx, "INSERT INTO activations VALUES('kept', 1)")
	testutil.FailErr(t, "record healthy image", err)
	testutil.FailErr(t, "close healthy ledger", healthyLedger.Close())
	for _, key := range []string{"kept", "unrecorded"} {
		img := openInvestigation(t, filepath.Join(healthyDir, key+".sqlite"))
		_, err := img.ExecContext(ctx, "CREATE TABLE saved(value); INSERT INTO saved VALUES(?)", key)
		testutil.FailErr(t, "seed healthy image "+key, err)
		testutil.FailErr(t, "close healthy image "+key, img.Close())
	}

	opts := backup.CreateOpts{ConfigDir: root, DBPath: storePath, SQLDB: store, SchemaUserVersion: db.SchemaVersion, AppVersion: "test"}
	archive, _, err := createArchive(t, ctx, opts)
	testutil.FailErr(t, "create backup with foreign ledger", err)

	result, err := backup.Stage(ctx, backup.StageOpts{
		ConfigDir:     root,
		DBPath:        storePath,
		SQLDB:         store,
		ArchivePath:   archivePath(t, archive),
		SchemaVersion: db.SchemaVersion,
	})
	testutil.FailErr(t, "stage restore with foreign ledger", err)
	testutil.FailErr(t, "close store before apply", store.Close())
	testutil.FailErr(t, "apply pending restore", backup.ApplyPending(ctx, root))

	readValue := func(base, chat, key string) string {
		t.Helper()
		var value string
		database := openInvestigation(t, filepath.Join(base, enginepaths.SessionDatabaseDirName, chat, key+".sqlite"))
		testutil.FailErr(t, "read "+chat+"/"+key, database.QueryRowContext(ctx, "SELECT value FROM saved").Scan(&value))
		testutil.FailErr(t, "close "+chat+"/"+key, database.Close())
		return value
	}

	for _, base := range []string{root, result.RecoveryCopyPath} {
		for _, want := range [][2]string{{"foreign", "a"}, {"foreign", "b"}, {"healthy", "kept"}} {
			if got := readValue(base, want[0], want[1]); got != want[1] {
				t.Errorf("%s %s/%s = %q, want %q", base, want[0], want[1], got, want[1])
			}
		}
		if _, err := os.Stat(filepath.Join(base, enginepaths.SessionDatabaseDirName, "foreign", ledgerFile)); err != nil {
			t.Errorf("%s missing foreign ledger: %v", base, err)
		}
		healthyLedger := openInvestigation(t, filepath.Join(base, enginepaths.SessionDatabaseDirName, "healthy", ledgerFile))
		var key string
		var ready int
		testutil.FailErr(t, "read "+base+" healthy ledger", healthyLedger.QueryRowContext(ctx, "SELECT database_key, ready FROM activations").Scan(&key, &ready))
		testutil.FailErr(t, "close "+base+" healthy ledger", healthyLedger.Close())
		if key != "kept" || ready != 1 {
			t.Errorf("%s healthy ledger row = (%q, %d), want (\"kept\", 1)", base, key, ready)
		}
		if _, err := os.Stat(filepath.Join(base, enginepaths.SessionDatabaseDirName, "healthy", "unrecorded.sqlite")); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%s healthy unrecorded.sqlite stat = %v, want not exist", base, err)
		}
	}
}
