package migrations_test

import (
	"database/sql"
	"testing"

	"github.com/lycaon/lycaon/internal/db/migrations"
	"github.com/lycaon/lycaon/internal/testutil"
	_ "modernc.org/sqlite"
)

// A rename whose file already moved takes its documents along before the
// upgrade drops the record of it; one that never moved the file does not.
func TestUpgradeSettlesInterruptedDocumentMoves(t *testing.T) {
	t.Parallel()
	database, err := sql.Open("sqlite", ":memory:")
	testutil.FailErr(t, "open database", err)
	defer func() { _ = database.Close() }()
	database.SetMaxOpenConns(1)
	for _, statement := range []string{
		`CREATE TABLE editor_documents (id TEXT PRIMARY KEY, project_id TEXT, branch_id TEXT, root_id TEXT, path TEXT, draft TEXT, revision INTEGER, UNIQUE(project_id, branch_id, root_id, path))`,
		`CREATE TABLE editor_mutations (id TEXT PRIMARY KEY)`,
		`CREATE TABLE source_mutations (id TEXT PRIMARY KEY, project_id TEXT, status TEXT)`,
		`CREATE TABLE editor_retargets (id TEXT PRIMARY KEY, project_id TEXT, branch_id TEXT, root_id TEXT, from_path TEXT, to_path TEXT, source_operation_id TEXT, created_at TEXT)`,
		`INSERT INTO source_mutations VALUES ('moved','p','committed'),('refused','p','failed')`,
		`INSERT INTO editor_retargets VALUES ('1','p','','r','src','lib','moved','1'),('2','p','','r','kept.txt','other.txt','refused','2')`,
		`INSERT INTO editor_documents VALUES
 ('below','p','','r','src/a.txt','unsaved a',1),
 ('beside','p','','r','src-notes.txt','unsaved b',1),
 ('blocked','p','','r','src/taken.txt','unsaved c',1),
 ('holder','p','','r','lib/taken.txt','unsaved d',1),
 ('kept','p','','r','kept.txt','unsaved e',1)`,
	} {
		_, err := database.ExecContext(t.Context(), statement)
		testutil.FailErr(t, "seed database", err)
	}
	tx, err := database.BeginTx(t.Context(), nil)
	testutil.FailErr(t, "begin", err)
	testutil.FailErr(t, "upgrade", migrations.DocumentEntries().Apply(t.Context(), tx))
	testutil.FailErr(t, "commit", tx.Commit())

	for id, want := range map[string][2]string{
		"below": {"lib/a.txt", "unsaved a"}, "beside": {"src-notes.txt", "unsaved b"}, "blocked": {"src/taken.txt", "unsaved c"},
		"holder": {"lib/taken.txt", "unsaved d"}, "kept": {"kept.txt", "unsaved e"},
	} {
		var got [2]string
		testutil.FailErr(t, "read "+id, database.QueryRowContext(t.Context(), `SELECT path, draft FROM editor_documents WHERE id=?`, id).Scan(&got[0], &got[1]))
		if got != want {
			t.Fatalf("%s is %v, want %v", id, got, want)
		}
	}
}
