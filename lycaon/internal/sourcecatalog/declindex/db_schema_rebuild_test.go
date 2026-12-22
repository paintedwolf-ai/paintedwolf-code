package declindex

import (
	"bytes"
	"context"
	"net/url"
	"os"
	"path/filepath"
	"testing"

	catalogdb "github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestOpenDBRebuildsIncompatibleDerivedSchema(t *testing.T) {
	rootDir := t.TempDir()
	storeDir := t.TempDir()
	testutil.FailErr(t, "write live.go", os.WriteFile(filepath.Join(rootDir, "live.go"), []byte("DECL function LiveSym\n"), 0o644))

	mgr := NewManager(Host{
		DirPath: func() (string, error) { return storeDir, nil },
	})
	t.Cleanup(func() { testutil.FailErr(t, "drain manager", mgr.Drain(context.Background())) })

	store, err := mgr.StoreFor("k-legacy", "p1", "r1", rootDir)
	testutil.FailErr(t, "StoreFor", err)

	// Seed an older derived SQLite store at the exact store path lacking
	// content_hash and scanned_at in decl_files.
	u := url.URL{Scheme: "file", Path: store.File()}
	legacyDB, err := catalogdb.OpenCatalog(u.String() + "?mode=rwc&_pragma=journal_mode(WAL)")
	testutil.FailErr(t, "open legacy db", err)
	const legacySchema = `
CREATE TABLE decl_incarnation (
	id INTEGER PRIMARY KEY CHECK(id=1),
	token BLOB NOT NULL CHECK(length(token)=16)
);
INSERT INTO decl_incarnation(id, token) VALUES(1, randomblob(16));
CREATE TABLE decl_meta (
	id INTEGER PRIMARY KEY CHECK(id=1),
	parser_version TEXT NOT NULL,
	revision INTEGER NOT NULL,
	updated_at INTEGER NOT NULL,
	catalog_instance INTEGER NOT NULL DEFAULT 0,
	catalog_revision INTEGER NOT NULL DEFAULT 0,
	verified_seq INTEGER NOT NULL DEFAULT 0,
	verified_scope INTEGER NOT NULL DEFAULT 0,
	complete_snapshot INTEGER NOT NULL DEFAULT 0,
	total_files INTEGER NOT NULL DEFAULT 0
);
INSERT INTO decl_meta(id, parser_version, revision, updated_at, total_files) VALUES(1, 'v1', 9, 100, 1);
CREATE TABLE decl_files (
	path TEXT PRIMARY KEY,
	revision_key TEXT NOT NULL,
	parser_version TEXT NOT NULL,
	state TEXT NOT NULL CHECK(state IN ('complete','empty','error','oversized')),
	error_msg TEXT NOT NULL DEFAULT '',
	verified_seq INTEGER NOT NULL DEFAULT 0,
	write_gen INTEGER NOT NULL DEFAULT 0
) WITHOUT ROWID;
INSERT INTO decl_files(path, revision_key, parser_version, state) VALUES('stale.go', 'old', 'v1', 'complete');
CREATE TABLE decl_rows (
	name TEXT NOT NULL,
	fold_key TEXT NOT NULL,
	kind TEXT NOT NULL,
	path TEXT NOT NULL,
	line INTEGER NOT NULL,
	ordinal INTEGER NOT NULL,
	revision_key TEXT NOT NULL
);
INSERT INTO decl_rows(name, fold_key, kind, path, line, ordinal, revision_key) VALUES('StaleSym', 'stalesym', 'function', 'stale.go', 1, 0, 'old');
`
	ctx := context.Background()
	_, err = legacyDB.ExecContext(ctx, legacySchema)
	testutil.FailErr(t, "seed legacy schema", err)
	var legacyToken []byte
	testutil.FailErr(t, "read legacy incarnation", legacyDB.QueryRowContext(ctx, "SELECT token FROM decl_incarnation WHERE id=1").Scan(&legacyToken))
	testutil.FailErr(t, "close legacy db", legacyDB.Close())

	// Opening through Manager.Enumerate must detect the missing columns,
	// invalidate and recreate the derived store, and index live files cleanly.
	res, err := mgr.Enumerate(ctx, "k-legacy", Query{
		ProjectID: "p1",
		RootID:    "r1",
		RootPath:  rootDir,
		Scope:     Scope{HumanAudience: true, IncludeHidden: true},
		Extractor: &testVersionedExtractor{version: "v1"},
	})
	testutil.FailErr(t, "enumerate after legacy schema rebuild", err)
	if res.Incomplete || res.FilesScanned != 1 || len(res.Rows) != 1 || res.Rows[0].Name != "LiveSym" {
		t.Fatalf("rebuild result = incomplete=%v scanned=%d rows=%+v, want false/1/[LiveSym]",
			res.Incomplete, res.FilesScanned, res.Rows)
	}

	db, _, release, err := store.acquireDB(ctx, "v1")
	testutil.FailErr(t, "acquire rebuilt db", err)
	defer release()

	var rebuiltToken []byte
	testutil.FailErr(t, "read rebuilt incarnation", db.QueryRowContext(ctx, "SELECT token FROM decl_incarnation WHERE id=1").Scan(&rebuiltToken))
	if bytes.Equal(legacyToken, rebuiltToken) {
		t.Fatal("expected derived store rebuild to rotate decl_incarnation token")
	}
	files, _, err := loadFiles(ctx, db)
	testutil.FailErr(t, "loadFiles on rebuilt db", err)
	rec, ok := files["live.go"]
	if !ok || rec.contentHash == "" || rec.scannedAt <= 0 {
		t.Fatalf("rebuilt decl_files record = %+v (ok=%v), want populated content_hash and scanned_at", rec, ok)
	}
}
