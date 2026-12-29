package migrations

import (
	"database/sql"
	"os"
	"path/filepath"
	"testing"

	_ "modernc.org/sqlite"

	"github.com/lycaon/lycaon/internal/testutil"
)

// The step rewrites every recorded effect, so its bound covers what a long
// history makes it write.
func TestSourceHistoryEpochBoundsItsWrites(t *testing.T) {
	path := filepath.Join(t.TempDir(), "store.db")
	database, err := sql.Open("sqlite", path)
	testutil.FailErr(t, "open store", err)
	defer func() { _ = database.Close() }()
	database.SetMaxOpenConns(1)
	_, err = database.ExecContext(t.Context(), `
		PRAGMA journal_mode = WAL;
		PRAGMA wal_autocheckpoint = 0;
		CREATE TABLE projects (id TEXT PRIMARY KEY, name TEXT NOT NULL) STRICT;
		CREATE TABLE source_effects (
			id TEXT PRIMARY KEY, project_id TEXT NOT NULL, path TEXT NOT NULL, op TEXT NOT NULL,
			entry_kind TEXT NOT NULL, ordinal INTEGER NOT NULL
		) STRICT;
		CREATE UNIQUE INDEX idx_source_effects_project_ordinal ON source_effects(project_id, ordinal);
		INSERT INTO projects VALUES ('715a7f9f-5149-4afb-962e-2f21803efcd0', 'demo');
		WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM n WHERE i < 20000)
		INSERT INTO source_effects
		SELECT lower(hex(randomblob(16))), '715a7f9f-5149-4afb-962e-2f21803efcd0', 'src/file-' || (i % 500) || '.go', 'write', 'file', i FROM n;
		PRAGMA wal_checkpoint(TRUNCATE);`)
	testutil.FailErr(t, "seed history", err)

	part := SourceHistoryEpoch()
	bound, err := part.Writes(t.Context(), database, 0)
	testutil.FailErr(t, "bound writes", err)
	tx, err := database.BeginTx(t.Context(), nil)
	testutil.FailErr(t, "begin", err)
	testutil.FailErr(t, "apply", part.Apply(t.Context(), tx))
	testutil.FailErr(t, "validate", part.Validate(t.Context(), tx))
	testutil.FailErr(t, "commit", tx.Commit())
	wal, err := os.Stat(path + "-wal")
	testutil.FailErr(t, "stat log", err)
	if written := uint64(wal.Size()); written == 0 || written > bound {
		t.Fatalf("wrote %d bytes, bound is %d", written, bound)
	}
}
