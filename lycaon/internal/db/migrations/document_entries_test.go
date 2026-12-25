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
	notes := []struct{ operation, status, from, to, branch, plan, planned string }{
		{operation: "file-1", status: "committed", from: "first.txt", to: "second.txt", plan: `{}`},
		{operation: "file-2", status: "committed", from: "second.txt", to: "third.txt", plan: `{}`},
		{operation: "folder", status: "committed", from: "früher", to: "später", plan: `{}`},
		{operation: "aside", status: "committed", from: "left.txt", to: "aside.txt", plan: `{}`},
		{operation: "right", status: "committed", from: "right.txt", to: "left.txt", plan: `{}`},
		{operation: "left", status: "committed", from: "aside.txt", to: "right.txt", plan: `{}`},
		{operation: "away", status: "committed", from: "home.txt", to: "abroad.txt", plan: `{}`},
		{operation: "back", status: "committed", from: "abroad.txt", to: "home.txt", plan: `{}`},
		{operation: "chain-1", status: "committed", from: "one.txt", to: "two.txt", plan: `{}`},
		{operation: "chain-2", status: "prepared", from: "two.txt", to: "three.txt", plan: `{}`},
		{operation: "chain-3", status: "committed", from: "three.txt", to: "four.txt", plan: `{}`},
		{operation: "refused", status: "failed", from: "kept.txt", to: "other.txt", plan: `{}`},
		{operation: "worktree", status: "file_applied", from: "a.txt", to: "b.txt", branch: "worktree:w1", plan: `{"kind":"rename"}`, planned: "worktree:w1"},
		{operation: "worktree, unread", status: "prepared", from: "a.txt", to: "c.txt", branch: "worktree:w1", plan: ``},
	}
	documents := []struct{ id, path, created, want string }{
		{"twice", "first.txt", early, "third.txt"},
		{"since", "second.txt", late, "second.txt"},
		{"below", "früher/deep/a.txt", early, "später/deep/a.txt"},
		{"beside", "früher-notes.txt", early, "früher-notes.txt"},
		{"blocked", "früher/taken.txt", early, "früher/taken.txt"},
		{"holder", "später/taken.txt", early, "später/taken.txt"},
		{"left", "left.txt", early, "right.txt"},
		{"right", "right.txt", early, "left.txt"},
		{"returned", "home.txt", early, "home.txt"},
		{"halted", "one.txt", early, "two.txt"},
		{"ahead", "three.txt", early, "four.txt"},
		{"refused", "kept.txt", early, "kept.txt"},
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
			exec(`INSERT INTO source_mutations(id,project_id,kind,input_digest,plan_json,status,response_json,created_at,updated_at) VALUES(?,?,'rename','digest',?,?,'{}',?,?)`,
				note.operation, project, note.plan, note.status, noted, noted)
			exec(`INSERT INTO editor_retargets(branch_id,id,project_id,root_id,source_operation_id,from_path,to_path,created_at) VALUES(?,?,?,?,?,?,?,?)`,
				note.branch, "note-"+note.operation, project, root, note.operation, note.from, note.to, noted)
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
		for _, note := range notes {
			var branch string
			testutil.FailErr(t, "read the plan of "+note.operation, current.QueryRowContext(t.Context(),
				`SELECT CASE WHEN json_valid(plan_json) THEN COALESCE(json_extract(plan_json,'$.branch_id'),'') ELSE '' END FROM source_mutations WHERE id=?`, note.operation).Scan(&branch))
			if branch != note.planned {
				t.Errorf("%s: the rename %s is planned in branch %q, want %q", path, note.operation, branch, note.planned)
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
