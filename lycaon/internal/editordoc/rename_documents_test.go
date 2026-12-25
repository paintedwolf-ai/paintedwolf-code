package editordoc

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/projectsource"
	"github.com/lycaon/lycaon/internal/sourceledger"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

type stepFixture struct {
	agentFixture
	mutations *projectsource.SourceMutationService
	id        string
}

// newStepFixture opens a.txt, which holds "base", and types "mine" below it.
func newStepFixture(t *testing.T) *stepFixture {
	t.Helper()
	fixture, ledger := newLedgerAgentFixture(t, map[string]string{"a.txt": "base\n"})
	f := &stepFixture{agentFixture: fixture, mutations: projectsource.NewSourceMutationService(fixture.store.db, ledger)}
	f.service.SetSourceMutations(f.mutations)
	opened, err := f.service.Open(t.Context(), f.project, "a.txt", f.rootID, "", "window", nil)
	testutil.FailErr(t, "open the file", err)
	f.id = opened.ID
	_, err = f.service.ReplaceSnapshot(t.Context(), f.id, f.project.ID, SnapshotReplacement{DocumentCommand: DocumentCommand{ClientID: "window", OperationID: uuid.NewString(), ExpectedRevision: opened.Revision}, Content: "base\nmine\n", EOL: "lf"})
	testutil.FailErr(t, "type", err)
	return f
}

func (f *stepFixture) document(t *testing.T) *Document {
	t.Helper()
	d, err := f.store.Get(t.Context(), f.id)
	testutil.FailErr(t, "read the document", err)
	return d
}

func (f *stepFixture) rename(ctx context.Context, operation, from, to string) error {
	_, err := f.mutations.Rename(ctx, operation, f.project, projectsource.SourceRenameRequest{RootID: f.rootID, From: from, To: to})
	return err
}

type documentView struct {
	Path, Draft, Base, EOL  string
	Dirty, Diverged, Absent bool
}

// view is what a person can see: the documents by path, and the files.
type view struct {
	documents []documentView
	files     map[string]string
}

func (v view) String() string { return fmt.Sprintf("documents %+v, files %q", v.documents, v.files) }

func (v view) equal(other view) bool {
	return slices.Equal(v.documents, other.documents) && maps.Equal(v.files, other.files)
}

func (f *stepFixture) view(t *testing.T) view {
	t.Helper()
	documents, err := f.store.ListProject(t.Context(), f.project.ID, "")
	testutil.FailErr(t, "list the documents", err)
	v := view{files: map[string]string{}}
	for _, d := range documents {
		v.documents = append(v.documents, documentView{Path: d.Path, Draft: d.Draft, Base: d.BaseContent, EOL: d.EOL, Dirty: d.Dirty, Diverged: d.Diverged, Absent: d.Absent})
	}
	entries, err := os.ReadDir(f.root)
	testutil.FailErr(t, "list the files", err)
	for _, entry := range entries {
		v.files[entry.Name()] = f.disk(t, entry.Name())
	}
	return v
}

// stepGate counts the rows an operation writes, in every table of the store,
// and refuses one of them, or the commit that would keep it.
type stepGate struct{ f *stepFixture }

func newStepGate(t *testing.T, f *stepFixture, tables []string) stepGate {
	t.Helper()
	g := stepGate{f: f}
	g.exec(t, `CREATE TABLE step_gate(armed INTEGER NOT NULL, refused INTEGER NOT NULL, at_commit INTEGER NOT NULL)`)
	g.exec(t, `INSERT INTO step_gate VALUES(0,0,0)`)
	g.exec(t, `CREATE TABLE step_log(step INTEGER PRIMARY KEY, target TEXT NOT NULL)`)
	g.exec(t, `CREATE TABLE step_nothing(id INTEGER PRIMARY KEY)`)
	g.exec(t, `CREATE TABLE step_commit(id INTEGER REFERENCES step_nothing(id) DEFERRABLE INITIALLY DEFERRED)`)
	for _, table := range tables {
		for _, event := range []string{"INSERT", "UPDATE", "DELETE"} {
			g.exec(t, fmt.Sprintf(`CREATE TRIGGER "step_%[1]s_%[2]s" BEFORE %[2]s ON "%[1]s" WHEN (SELECT armed FROM step_gate) BEGIN
				INSERT INTO step_log(target) VALUES('%[1]s');
				SELECT RAISE(ABORT,'step refused') FROM step_gate WHERE at_commit=0 AND refused=(SELECT count(*) FROM step_log);
				INSERT INTO step_commit SELECT 1 FROM step_gate WHERE at_commit=1 AND refused=(SELECT count(*) FROM step_log);
			END`, table, event))
		}
	}
	return g
}

func (g stepGate) exec(t *testing.T, query string, args ...any) {
	t.Helper()
	_, err := g.f.store.db.ExecContext(t.Context(), query, args...)
	testutil.FailErr(t, "prepare the steps", err)
}

func (g stepGate) targets(t *testing.T) []string {
	t.Helper()
	return g.names(t, `SELECT target FROM step_log ORDER BY step`)
}

func (g stepGate) names(t *testing.T, query string) []string {
	t.Helper()
	rows, err := g.f.store.db.QueryContext(t.Context(), query)
	testutil.FailErr(t, "read names", err)
	defer func() { _ = rows.Close() }()
	var names []string
	for rows.Next() {
		var name string
		testutil.FailErr(t, "read a name", rows.Scan(&name))
		names = append(names, name)
	}
	testutil.FailErr(t, "read all names", rows.Err())
	return names
}

// A rename records the file's new place and its document's in one step. After a
// failure at any write, the document is before or after that step; finishing the
// rename then leaves what an undisturbed one does.
func TestARenameTakesItsDocumentAlongOrLeavesItWhole(t *testing.T) {
	whole := newStepFixture(t)
	tables := stepGate{f: whole}.names(t, `SELECT name FROM pragma_table_list WHERE schema='main' AND type='table' AND name NOT LIKE 'sqlite_%'`)
	start := whole.view(t)
	gate := newStepGate(t, whole, tables)
	gate.exec(t, `UPDATE step_gate SET armed=1`)
	testutil.FailErr(t, "rename without a failure", whole.rename(t.Context(), uuid.NewString(), "a.txt", "b.txt"))
	targets, after := gate.targets(t), whole.view(t)
	if !slices.Contains(targets, "editor_documents") {
		t.Fatalf("the rename wrote %v and no document", targets)
	}
	for i, target := range targets {
		for at, moment := range []string{"writing", "committing"} {
			t.Run(fmt.Sprintf("%s step %d %s", moment, i+1, target), func(t *testing.T) {
				f := newStepFixture(t)
				announced, operation := len(*f.changes), uuid.NewString()
				gate := newStepGate(t, f, tables)
				gate.exec(t, `UPDATE step_gate SET armed=1,refused=?,at_commit=?`, i+1, at)
				_ = f.rename(t.Context(), operation, "a.txt", "b.txt") // Work after the record may absorb its own failure.
				gate.exec(t, `UPDATE step_gate SET armed=0`)

				left, d := f.view(t), f.document(t)
				if !slices.Equal(left.documents, start.documents) && !slices.Equal(left.documents, after.documents) {
					t.Fatalf("a failed step left a state between\n  before %v\n  left   %v\n  after  %v", start, left, after)
				}
				for _, change := range (*f.changes)[announced:] {
					if change.Document.Revision > d.Revision {
						t.Fatalf("revision %d was announced, revision %d is stored", change.Document.Revision, d.Revision)
					}
				}
				testutil.FailErr(t, "finish what stopped", f.mutations.Recover(t.Context()))
				if _, moved := f.view(t).files["b.txt"]; !moved {
					testutil.FailErr(t, "repeat the rename", f.rename(t.Context(), operation, "a.txt", "b.txt"))
				}
				if finished := f.view(t); !finished.equal(after) {
					t.Fatalf("the finished rename left %v, want %v", finished, after)
				}
			})
		}
	}
}

// A rename can stop between the file and its record. Whatever moves the entry
// next, and whatever appears at the old path since, the text goes with its file.
func TestAStoppedRenameIsFinishedBeforeTheNext(t *testing.T) {
	stopped := func(t *testing.T) *stepFixture {
		f := newStepFixture(t)
		f.exec(t, `CREATE TRIGGER stop_record BEFORE UPDATE OF path ON editor_documents BEGIN SELECT RAISE(ABORT,'stopped'); END`)
		if err := f.rename(t.Context(), uuid.NewString(), "a.txt", "b.txt"); err == nil {
			t.Fatal("the stopped rename reported success")
		}
		if _, moved := f.view(t).files["b.txt"]; !moved {
			t.Fatal("the rename stopped before the file moved")
		}
		f.exec(t, `DROP TRIGGER stop_record`)
		return f
	}
	requireText := func(t *testing.T, f *stepFixture, path string) {
		t.Helper()
		if d := f.document(t); d.Path != path || d.Draft != "base\nmine\n" || !d.Dirty || d.Absent {
			t.Fatalf("the document is at %s with %q, dirty %v, absent %v; want %s", d.Path, d.Draft, d.Dirty, d.Absent, path)
		}
	}
	t.Run("two renames in a row", func(t *testing.T) {
		f := stopped(t)
		testutil.FailErr(t, "rename again", f.rename(t.Context(), uuid.NewString(), "b.txt", "c.txt"))
		requireText(t, f, "c.txt")
	})
	t.Run("a new file at the old path", func(t *testing.T) {
		f := stopped(t)
		f.write(t, "a.txt", "another file\n")
		testutil.FailErr(t, "finish the rename", f.mutations.Recover(t.Context()))
		requireText(t, f, "b.txt")
		if fresh := f.open(t, "a.txt"); fresh.ID == f.id || fresh.Draft != "another file\n" {
			t.Fatalf("the new file opens as %s with %q", fresh.ID, fresh.Draft)
		}
	})
}

// A document at the destination of a rename has no file there, but can hold
// unsaved text. The rename is refused as long as it does, also when the text
// came between a request and its repetition.
func TestARenameOntoUnsavedTextIsRefused(t *testing.T) {
	for name, paths := range map[string]struct{ from, to, moving, waiting string }{
		"a file":   {"a.txt", "b.txt", "a.txt", "b.txt"},
		"a folder": {"früher", "später", "früher/deep/a.txt", "später/deep/a.txt"},
	} {
		for _, repeated := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, repeated request %v", name, repeated), func(t *testing.T) {
				f := newStepFixture(t)
				edit := func(path, text string) string {
					testutil.FailErr(t, "make the folder", os.MkdirAll(filepath.Dir(filepath.Join(f.root, path)), 0o755))
					f.write(t, path, "file\n")
					return f.typeInto(t, f.open(t, path).ID, text)
				}
				moving, operation := edit(paths.moving, "moving\n"), uuid.NewString()
				if repeated {
					f.exec(t, `CREATE TRIGGER stop_effect BEFORE UPDATE ON source_mutations BEGIN SELECT RAISE(ABORT,'stopped'); END`)
					if err := f.rename(t.Context(), operation, paths.from, paths.to); err == nil {
						t.Fatal("the stopped rename reported success")
					}
					f.exec(t, `DROP TRIGGER stop_effect`)
				}
				waiting := edit(paths.waiting, "waiting\n")
				testutil.FailErr(t, "remove the destination", os.RemoveAll(filepath.Join(f.root, paths.to)))

				var unsaved *projectsource.UnsavedTextError
				if err := f.rename(t.Context(), operation, paths.from, paths.to); !errors.As(err, &unsaved) || unsaved.Path != paths.waiting {
					t.Fatalf("the rename did not name the unsaved text: %v", err)
				}
				for id, want := range map[string]struct{ path, draft string }{moving: {paths.moving, "moving\n"}, waiting: {paths.waiting, "waiting\n"}} {
					d, err := f.store.Get(t.Context(), id)
					testutil.FailErr(t, "read a document after the rename", err)
					if d.Path != want.path || d.Draft != want.draft || !d.Dirty {
						t.Fatalf("%s holds %q, want %s with %q", d.Path, d.Draft, want.path, want.draft)
					}
				}

				d, err := f.store.Get(t.Context(), waiting)
				testutil.FailErr(t, "read the waiting document", err)
				_, err = f.service.Discard(t.Context(), waiting, f.project.ID, DocumentCommand{ClientID: "window", OperationID: uuid.NewString(), ExpectedRevision: d.Revision})
				testutil.FailErr(t, "discard the waiting text", err)
				testutil.FailErr(t, "rename after discarding", f.rename(t.Context(), operation, paths.from, paths.to))
				d, err = f.store.Get(t.Context(), moving)
				testutil.FailErr(t, "read the moved document", err)
				if d.Path != paths.waiting || d.Draft != "moving\n" {
					t.Fatalf("after discarding, the document is at %s with %q", d.Path, d.Draft)
				}
			})
		}
	}
}

func (f *stepFixture) exec(t *testing.T, query string) {
	t.Helper()
	_, err := f.store.db.ExecContext(t.Context(), query)
	testutil.FailErr(t, "change the store", err)
}

func (f *stepFixture) typeInto(t *testing.T, id, text string) string {
	t.Helper()
	d, err := f.store.Get(t.Context(), id)
	testutil.FailErr(t, "read the document", err)
	_, err = f.service.ReplaceSnapshot(t.Context(), id, f.project.ID, SnapshotReplacement{
		DocumentCommand: DocumentCommand{ClientID: "window", OperationID: uuid.NewString(), ExpectedRevision: d.Revision}, Content: text, EOL: "lf"})
	testutil.FailErr(t, "type", err)
	return id
}

// A query and the document itself agree on what unsaved text is.
func TestUnsavedTextIsTheSameInAQuery(t *testing.T) {
	f := newStepFixture(t)
	for _, dirty := range []bool{false, true} {
		for _, held := range []string{"", "version"} {
			_, err := f.store.db.ExecContext(t.Context(), `UPDATE editor_documents SET dirty=?, held_agent_version_id=? WHERE id=?`, dirty, held, f.id)
			testutil.FailErr(t, "change the document", err)
			var unsaved bool
			testutil.FailErr(t, "ask the store", f.store.db.QueryRowContext(t.Context(), `SELECT `+db.UnsavedEditorText+` FROM editor_documents WHERE id=?`, f.id).Scan(&unsaved))
			if d := f.document(t); unsaved != d.HoldsDraft() {
				t.Fatalf("dirty %v, held version %q: the query says %v, the document %v", dirty, held, unsaved, d.HoldsDraft())
			}
		}
	}
}

// Whether a name in other letter case is the same file is a fact of the
// destination folder. Where it is, unsaved text under that name is in the way.
func TestUnsavedTextInOtherLetterCaseHoldsItsPlaceWhereNamesFold(t *testing.T) {
	for _, folds := range []bool{false, true} {
		for name, paths := range map[string]struct{ waiting, asked, arriving string }{
			"a file":   {"B.txt", "b.txt", "b.txt"},
			"a folder": {"Später/b.txt", "später", "später/b.txt"},
		} {
			t.Run(fmt.Sprintf("%s, names fold %v", name, folds), func(t *testing.T) {
				f := newStepFixture(t)
				testutil.FailErr(t, "make the folder", os.MkdirAll(filepath.Dir(filepath.Join(f.root, paths.waiting)), 0o755))
				f.write(t, paths.waiting, "file\n")
				waiting := f.typeInto(t, f.open(t, paths.waiting).ID, "waiting\n")
				place := func(path string) db.EditorPlace {
					return db.EditorPlace{ProjectID: f.project.ID, RootID: f.rootID, Path: path}
				}
				held, err := db.UnsavedTextAt(t.Context(), f.store.db, place(paths.asked), folds, "a.txt")
				testutil.FailErr(t, "ask for unsaved text", err)
				if found := slices.Equal(held, []string{paths.waiting}); found != folds || !folds && len(held) != 0 {
					t.Fatalf("unsaved text at %s: %q", paths.asked, held)
				}

				testutil.FailErr(t, "move the document", f.store.Tx(t.Context(), func(tx *sql.Tx) error {
					_, err := db.MoveEditorDocuments(t.Context(), db.New(tx), []db.EditorDocumentMove{{FileID: f.document(t).FileID, From: place("a.txt"), To: place(paths.arriving), At: time.Now()}},
						func(db.EditorPlace) (bool, error) { return folds, nil })
					return err
				}))
				want := paths.arriving
				if folds {
					want = "a.txt"
				}
				if d := f.document(t); d.Path != want || d.Absent != folds || d.Draft != "base\nmine\n" {
					t.Fatalf("the moving document is at %s with %q, absent %v; want %s", d.Path, d.Draft, d.Absent, want)
				}
				d, err := f.store.Get(t.Context(), waiting)
				testutil.FailErr(t, "read the waiting document", err)
				if d.Path != paths.waiting || d.Draft != "waiting\n" {
					t.Fatalf("the waiting document is at %s with %q", d.Path, d.Draft)
				}
			})
		}
	}
}

// A document whose text is all saved gives its place to the file that arrives,
// and leaves nothing that would be read as part of the arriving one.
func TestASavedDocumentGivesWayToAnArrivingFile(t *testing.T) {
	f := newStepFixture(t)
	f.write(t, "b.txt", "file\n")
	occupant := f.typeInto(t, f.open(t, "b.txt").ID, "typed and saved\n")
	d, err := f.store.Get(t.Context(), occupant)
	testutil.FailErr(t, "read the occupant", err)
	_, err = f.service.Save(t.Context(), f.project, occupant, "window", uuid.NewString(), "", 0, d.Revision)
	testutil.FailErr(t, "save the occupant", err)
	if contributionCount(t, f.externalFixture, occupant) == 0 {
		t.Fatal("the saved typing has no authorship")
	}
	own := contributionCount(t, f.externalFixture, f.id)
	testutil.FailErr(t, "remove the destination", os.Remove(filepath.Join(f.root, "b.txt")))

	testutil.FailErr(t, "rename", f.rename(t.Context(), uuid.NewString(), "a.txt", "b.txt"))
	if _, err := f.store.Get(t.Context(), occupant); !errors.Is(err, ErrNotFound) {
		t.Fatalf("the occupant is still there: %v", err)
	}
	if left := contributionCount(t, f.externalFixture, occupant); left != 0 {
		t.Fatalf("%d records of the occupant's authorship remain", left)
	}
	if kept := contributionCount(t, f.externalFixture, f.id); kept != own {
		t.Fatalf("the arriving document has %d records of authorship, had %d", kept, own)
	}
	if arrived := f.open(t, "b.txt"); arrived.ID != f.id || arrived.Draft != "base\nmine\n" || !arrived.Dirty {
		t.Fatalf("b.txt opens as %s with %q, dirty %v", arrived.ID, arrived.Draft, arrived.Dirty)
	}
}

// Only a move that the store holds is announced.
func TestARolledBackMoveIsNotAnnounced(t *testing.T) {
	for _, committed := range []bool{false, true} {
		t.Run(fmt.Sprintf("committed %v", committed), func(t *testing.T) {
			f := newStepFixture(t)
			var announced []db.MovedEditorDocument
			f.service.ledger.OnDocumentsMoved(func(_ context.Context, moved []db.MovedEditorDocument) { announced = append(announced, moved...) })
			content := []byte("base\n")
			digest := fmt.Sprintf("%x", sha256.Sum256(content))
			prepared, err := f.service.ledger.Prepare(t.Context(), []sourceledger.RecordInput{{
				RecordLocation: sourceledger.RecordLocation{RootID: f.rootID, Path: "b.txt", FromPath: "a.txt", EntryKind: sourceledger.EntryKindFile},
				ProjectID:      f.project.ID, Op: api.SourceChangeOpRename, Origin: api.SourceChangeOriginUser,
				Before: content, After: content, BeforeSHA256: digest, AfterSHA256: digest, BeforeSize: int64(len(content)), AfterSize: int64(len(content)),
			}})
			testutil.FailErr(t, "prepare the record", err)
			tx, err := f.store.db.BeginTx(t.Context(), nil)
			testutil.FailErr(t, "begin", err)
			_, err = prepared.CommitTx(t.Context(), tx)
			testutil.FailErr(t, "record the move", err)
			if committed {
				testutil.FailErr(t, "commit", tx.Commit())
			} else {
				testutil.FailErr(t, "roll back", tx.Rollback())
			}
			prepared.Close()

			want := "a.txt"
			if committed {
				want = "b.txt"
			}
			if d := f.document(t); d.Path != want || committed != (len(announced) == 1 && announced[0].ID == f.id && announced[0].Place.Path == "b.txt") || !committed && len(announced) != 0 {
				t.Fatalf("the document is at %s and %+v was announced", d.Path, announced)
			}
		})
	}
}
