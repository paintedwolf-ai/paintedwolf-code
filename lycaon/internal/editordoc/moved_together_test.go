package editordoc

import (
	"database/sql"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/projectsource"
	"github.com/lycaon/lycaon/internal/testutil"
)

// Files that move in one step keep their own documents, in whatever order the
// moves were written down and whichever texts are unsaved. A document stays
// behind only for unsaved text at its new place, and ends only without any.
func TestDocumentsOfOneStepFollowTheirOwnFiles(t *testing.T) {
	type move struct{ file, from, to string }
	steps := map[string]struct {
		// documents names each file by the path it has before the step.
		documents []string
		moves     []move
		// places is where the step leaves the files that moved.
		places map[string]string
	}{
		"trade places":          {[]string{"a", "b"}, []move{{"a", "a", "b"}, {"b", "b", "a"}}, map[string]string{"a": "b", "b": "a"}},
		"round of three":        {[]string{"a", "b", "c"}, []move{{"a", "a", "b"}, {"b", "b", "c"}, {"c", "c", "a"}}, map[string]string{"a": "b", "b": "c", "c": "a"}},
		"chain":                 {[]string{"a", "b", "c"}, []move{{"a", "a", "b"}, {"b", "b", "c"}}, map[string]string{"a": "b", "b": "c"}},
		"chain, last one first": {[]string{"a", "b", "c"}, []move{{"b", "b", "c"}, {"a", "a", "b"}}, map[string]string{"a": "b", "b": "c"}},
		"there and back":        {[]string{"a", "b"}, []move{{"a", "a", "b"}, {"a", "b", "a"}}, map[string]string{"a": "a"}},
		"by way of a document":  {[]string{"a", "b", "c"}, []move{{"a", "a", "b"}, {"a", "b", "c"}}, map[string]string{"a": "c"}},
		"folder, then a file":   {[]string{"x/1", "x/2", "z"}, []move{{"x", "x", "y"}, {"x/1", "y/1", "z"}}, map[string]string{"x/1": "z", "x/2": "y/2"}},
		"file, then its folder": {[]string{"x/1", "x/2", "z"}, []move{{"x/1", "x/1", "z"}, {"x", "x", "y"}}, map[string]string{"x/1": "z", "x/2": "y/2"}},
	}
	f := newStepFixture(t)
	for _, step := range steps {
		for _, file := range step.documents {
			_, err := f.store.db.ExecContext(t.Context(), `INSERT OR IGNORE INTO source_files (id, project_id, entry_kind, created_ts) VALUES (?, ?, 'file', '2026-10-02T12:00:00Z')`, file, f.project.ID)
			testutil.FailErr(t, "know the file "+file, err)
		}
	}
	for name, step := range steps {
		for unsaved := range 1 << len(step.documents) {
			t.Run(fmt.Sprintf("%s, unsaved %0*b", name, len(step.documents), unsaved), func(t *testing.T) {
				_, err := f.store.db.ExecContext(t.Context(), `DELETE FROM editor_documents`)
				testutil.FailErr(t, "start without documents", err)
				ids := map[string]string{}
				dirty := map[string]bool{}
				now := time.Now().UTC()
				for i, file := range step.documents {
					dirty[file] = unsaved&(1<<i) != 0
					d := &Document{ID: uuid.NewString(), ProjectID: f.project.ID, FileID: file, RootID: f.rootID, Path: file, Draft: "text of " + file, Revision: 1, Dirty: dirty[file],
						DocumentBase: DocumentBase{BaseContent: "base", Encoding: "utf-8", EOL: "lf", BaseEOL: "lf", CreatedAt: now, DocumentState: DocumentState{UpdatedAt: now}}}
					testutil.FailErr(t, "insert the document of "+file, f.store.Insert(t.Context(), d))
					ids[file] = d.ID
				}
				place := func(path string) db.EditorPlace {
					return db.EditorPlace{ProjectID: f.project.ID, RootID: f.rootID, Path: path}
				}
				moves := make([]db.EditorDocumentMove, len(step.moves))
				for i, m := range step.moves {
					moves[i] = db.EditorDocumentMove{FileID: m.file, From: place(m.from), To: place(m.to), At: now}
				}
				testutil.FailErr(t, "move the documents", f.store.Tx(t.Context(), func(tx *sql.Tx) error {
					_, err := db.MoveEditorDocuments(t.Context(), db.New(tx), moves, func(db.EditorPlace) (bool, error) { return false, nil })
					return err
				}))

				at, holder := map[string]string{}, map[string]string{}
				for _, file := range step.documents {
					d, err := f.store.Get(t.Context(), ids[file])
					if errors.Is(err, ErrNotFound) {
						continue
					}
					testutil.FailErr(t, "read the document of "+file, err)
					if d.Draft != "text of "+file {
						t.Fatalf("the document of %s holds %q", file, d.Draft)
					}
					at[file], holder[d.Path] = d.Path, file
				}
				for _, file := range step.documents {
					want, moved := step.places[file]
					if !moved {
						want = file
					}
					switch got, exists := at[file]; {
					case exists && got == want:
					case exists && got == file && dirty[holder[want]]:
					case !exists && !dirty[file] && holder[want] != "":
					default:
						t.Errorf("the document of %s is at %q, want %s; places %v, unsaved %v", file, got, want, at, dirty)
					}
				}
			})
		}
	}
}

// What the host recorded about an operation can be more than this version
// understands. That operation keeps its own paths, and all others go on.
func TestAnUnreadableOperationHoldsOnlyItsOwnPaths(t *testing.T) {
	f := newStepFixture(t)
	f.write(t, "held.txt", "held\n")
	for _, plan := range []string{``, fmt.Sprintf(`{"kind":"later","root_id":%q,"from_path":"held.txt"}`, f.rootID)} {
		_, err := f.store.db.ExecContext(t.Context(), `INSERT INTO source_mutations(id,project_id,kind,input_digest,plan_json,status,error,created_at,updated_at) VALUES(?,?,'rename','digest',?,'prepared','','2026-10-02T12:00:00Z','2026-10-02T12:00:00Z')`,
			uuid.NewString(), f.project.ID, plan)
		testutil.FailErr(t, "leave an operation", err)
	}
	testutil.FailErr(t, "rename another file", f.rename(t.Context(), uuid.NewString(), "a.txt", "b.txt"))
	if d := f.document(t); d.Path != "b.txt" {
		t.Fatalf("the document is at %s", d.Path)
	}
	var unfinished *projectsource.UnfinishedOperationError
	if err := f.rename(t.Context(), uuid.NewString(), "held.txt", "free.txt"); !errors.As(err, &unfinished) || unfinished.Path != "held.txt" {
		t.Fatalf("the held file was not refused by its name: %v", err)
	}
	if err := f.mutations.Recover(t.Context()); err == nil {
		t.Fatal("recovery kept quiet about operations it cannot read")
	}
	if held := f.disk(t, "held.txt"); held != "held\n" {
		t.Fatalf("the held file holds %q", held)
	}
}

// A result that lands while its document's path is busy or its document has
// just left does not fail for it.
func TestPromotionGoesOnWithoutADocumentItCannotHold(t *testing.T) {
	f := newStepFixture(t)
	f.write(t, "b.txt", "b\n")
	other := f.open(t, "b.txt")
	_, err := f.store.db.ExecContext(t.Context(), `CREATE TRIGGER interrupt_move BEFORE UPDATE OF path ON editor_documents BEGIN SELECT RAISE(ABORT,'interrupted'); END`)
	testutil.FailErr(t, "interrupt the record", err)
	if err := f.rename(t.Context(), uuid.NewString(), "a.txt", "c.txt"); err == nil {
		t.Fatal("the interrupted rename succeeded")
	}
	hold := holdPromoted(t, f.externalFixture, "a.txt", "b.txt")
	f.write(t, "b.txt", "landed\n")
	results := promote(t, f.externalFixture, hold, promotedSync(f.externalFixture, "a.txt", 1), promotedSync(f.externalFixture, "b.txt", 1))
	if len(results) != 1 || results[PathRef{RootID: f.rootID, Path: "b.txt"}].DocumentID != other.ID {
		t.Fatalf("the landing reached %+v, want only b.txt", results)
	}
	if d := f.document(t); d.Draft != "base\nmine\n" {
		t.Fatalf("the busy document holds %q", d.Draft)
	}
}
