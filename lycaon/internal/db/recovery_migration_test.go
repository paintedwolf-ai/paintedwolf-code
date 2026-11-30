package db

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

func TestRecoveryMigrationRollsBackBeforeRecordingAndCompletesOnce(t *testing.T) {
	ctx := t.Context()
	database, err := Open(filepath.Join(t.TempDir(), "store.db"))
	testutil.FailErr(t, "open migration fixture", err)
	t.Cleanup(func() { testutil.FailErr(t, "close migration fixture", database.Close()) })
	_, err = database.ExecContext(ctx, "CREATE TABLE recovery_witness(value TEXT NOT NULL)")
	testutil.FailErr(t, "create migration witness", err)

	const owner = "fixture-editor"
	incomplete := errors.New("migration did not finish rewriting")
	migrate := func(problem error) func(context.Context, *sql.Tx) (bool, error) {
		return func(ctx context.Context, tx *sql.Tx) (bool, error) {
			if _, err := tx.ExecContext(ctx, "INSERT INTO recovery_witness VALUES('rewritten')"); err != nil {
				return false, err
			}
			return true, problem
		}
	}
	if err := MigrateRecoveryStorage(ctx, database, owner, migrate(incomplete)); !errors.Is(err, incomplete) {
		t.Fatalf("failed rewrite returned %v, want the original migration failure", err)
	}
	var count int
	err = database.QueryRowContext(ctx, "SELECT count(*) FROM recovery_witness").Scan(&count)
	testutil.FailErr(t, "read failed transaction witness", err)
	if count != 0 {
		t.Fatalf("failed transaction retained %d rewritten rows", count)
	}
	var state string
	err = database.QueryRowContext(ctx, "SELECT state FROM recovery_storage WHERE owner=?", owner).Scan(&state)
	if !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("failed migration recorded state %q with error %v", state, err)
	}

	testutil.FailErr(t, "run successful rewrite and compaction", MigrateRecoveryStorage(ctx, database, owner, migrate(nil)))
	testutil.FailErr(t, "repeat completed migration", MigrateRecoveryStorage(ctx, database, owner, migrate(incomplete)))
	err = database.QueryRowContext(ctx, "SELECT state FROM recovery_storage WHERE owner=?", owner).Scan(&state)
	testutil.FailErr(t, "load completed recovery state", err)
	err = database.QueryRowContext(ctx, "SELECT count(*) FROM recovery_witness WHERE value='rewritten'").Scan(&count)
	testutil.FailErr(t, "read final migration witness", err)
	if state != "complete" || count != 1 {
		t.Fatalf("final migration state %q retained %d rewritten rows, want complete with one row", state, count)
	}
}
