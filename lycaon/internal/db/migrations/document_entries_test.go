package migrations_test

import (
	"database/sql"
	"testing"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/testutil"
)

// An installed version can stop between moving a file and taking its documents
// along. The upgrade finishes that from the notes it left, before it drops them.
func TestUpgradeSettlesInterruptedDocumentMoves(t *testing.T) {
	testutil.SkipIfRace(t, "single-goroutine corpus replay; test:full runs it")
	const early, noted, late = "2026-10-02T12:00:00.5Z", "2026-10-02T12:00:00.51Z", "2026-10-02T12:00:00.512Z"
	// The operations of the notes, in the order in which they were written.
	notes := []struct{ operation, status, from, to string }{
		{"file-1", "committed", "first.txt", "second.txt"},
		{"file-2", "committed", "second.txt", "third.txt"},
		{"folder", "committed", "früher", "später"},
		{"refused", "failed", "kept.txt", "other.txt"},
		{"shift-1", "committed", "b.txt", "c.txt"},
		{"shift-2", "committed", "a.txt", "b.txt"},
	}
	documents := []struct{ id, path, created, want string }{
		{"twice", "first.txt", early, "third.txt"},
		{"since", "second.txt", late, "second.txt"},
		{"below", "früher/deep/a.txt", early, "später/deep/a.txt"},
		{"beside", "früher-notes.txt", early, "früher-notes.txt"},
		{"blocked", "früher/taken.txt", early, "früher/taken.txt"},
		{"holder", "später/taken.txt", early, "später/taken.txt"},
		{"refused", "kept.txt", early, "kept.txt"},
		{"shift-a", "a.txt", early, "b.txt"},
		{"shift-b", "b.txt", early, "c.txt"},
	}
	upgraded := 0
	for _, path := range retirementCorpusStores(t) {
		store := openCorpusCopy(t, path)
		columns := corpusColumns(t, store)
		if _, holds := columns["editor_retargets"]; !holds {
			testutil.FailErr(t, "close corpus store", store.Close())
			continue
		}
		upgraded++
		exec := func(query string, args ...any) {
			t.Helper()
			_, err := store.ExecContext(t.Context(), query, args...)
			testutil.FailErr(t, "seed "+path, err)
		}
		var model, project, root string
		testutil.FailErr(t, "read a released document", store.QueryRowContext(t.Context(), `SELECT id, project_id, root_id FROM editor_documents ORDER BY id LIMIT 1`).Scan(&model, &project, &root))
		for _, document := range documents {
			changed := map[string]any{"id": document.id, "path": document.path, "created_at": document.created, "draft": "unsaved " + document.id, "dirty": 1}
			insertLike(t, store, "editor_documents", columns["editor_documents"], model, changed)
			exec(`INSERT INTO editor_mutations(branch_id,id,input_digest,document_id,project_id,file_id,root_id,path,expected_sha256,after_sha256,encoding,content,draft_revision,eol,status,created_at,updated_at,origin)
 SELECT branch_id,'save-'||id,'digest',id,project_id,file_id,root_id,path,'','',encoding,draft,revision,eol,'prepared',created_at,created_at,'agent' FROM editor_documents WHERE id=?`, document.id)
		}
		for _, note := range notes {
			exec(`INSERT INTO source_mutations(id,project_id,kind,input_digest,plan_json,status,response_json,created_at,updated_at) VALUES(?,?,'rename','digest','{}',?,'{}',?,?)`,
				note.operation, project, note.status, noted, noted)
			exec(`INSERT INTO editor_retargets(branch_id,id,project_id,root_id,source_operation_id,from_path,to_path,created_at) VALUES('',?,?,?,?,?,?,?)`,
				"note-"+note.operation, project, root, note.operation, note.from, note.to, noted)
		}
		var file string
		testutil.FailErr(t, "locate corpus copy", store.QueryRowContext(t.Context(), `SELECT file FROM pragma_database_list WHERE name='main'`).Scan(&file))
		testutil.FailErr(t, "close corpus store", store.Close())
		testutil.FailErr(t, "upgrade "+path, db.UpgradeStaged(t.Context(), file))

		current, err := db.OpenReadOnly(t.Context(), file)
		testutil.FailErr(t, "open upgraded store", err)
		for _, document := range documents {
			var place, draft, save string
			testutil.FailErr(t, "read "+document.id, current.QueryRowContext(t.Context(),
				`SELECT d.path, d.draft, m.path FROM editor_documents d JOIN editor_mutations m ON m.document_id=d.id WHERE d.id=?`, document.id).Scan(&place, &draft, &save))
			if place != document.want || save != document.want || draft != "unsaved "+document.id {
				t.Errorf("%s: document %s is at %s with %q, its save at %s; want %s", path, document.id, place, draft, save, document.want)
			}
		}
		testutil.FailErr(t, "close upgraded store", current.Close())
	}
	if upgraded == 0 {
		t.Fatal("no released store has the notes")
	}
}

// insertLike copies the row with an id under other values.
func insertLike(t *testing.T, store *sql.DB, table string, columns []string, id string, changed map[string]any) {
	t.Helper()
	var names, values string
	var args []any
	for i, column := range columns {
		if i > 0 {
			names, values = names+",", values+","
		}
		names += column
		if value, other := changed[column]; other {
			values += "?"
			args = append(args, value)
		} else {
			values += column
		}
	}
	_, err := store.ExecContext(t.Context(), `INSERT INTO `+table+`(`+names+`) SELECT `+values+` FROM `+table+` WHERE id=?`, append(args, id)...)
	testutil.FailErr(t, "copy a released row", err)
}
