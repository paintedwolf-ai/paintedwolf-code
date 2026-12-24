package editordoc

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/projectsource"
	"github.com/lycaon/lycaon/internal/testutil"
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
	f.service.SetSourcePaths(f.mutations.Paths)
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

// rename moves the file and leaves its document to follow.
func (f *stepFixture) rename(t *testing.T) (id string) {
	t.Helper()
	operation := uuid.NewString()
	_, err := f.mutations.Rename(t.Context(), operation, f.project, projectsource.SourceRenameRequest{RootID: f.rootID, From: "a.txt", To: "b.txt",
		Prepare: func(ctx context.Context, plan projectsource.SourceRenamePlan) error {
			var err error
			id, err = f.service.PrepareRetarget(ctx, f.project, plan)
			return err
		}})
	testutil.FailErr(t, "rename the file", err)
	return id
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

// A rename that stopped after the document moved is over. A file opened at the
// old path since then stays, and so does the moved document.
func TestAStoppedRenameLeavesDocumentsOpenedSinceAlone(t *testing.T) {
	whole := newStepFixture(t)
	whole.rename(t)
	tables := stepGate{f: whole}.names(t, `SELECT name FROM pragma_table_list WHERE schema='main' AND type='table' AND name NOT LIKE 'sqlite_%'`)
	gate := newStepGate(t, whole, tables)
	gate.exec(t, `UPDATE step_gate SET armed=1`)
	testutil.FailErr(t, "follow without a failure", whole.service.ReconcilePendingRetargets(t.Context()))
	targets, after := gate.targets(t), whole.view(t)
	if len(targets) == 0 {
		t.Fatal("following a rename wrote nothing")
	}
	for i, target := range targets {
		for at, moment := range []string{"writing", "committing"} {
			t.Run(fmt.Sprintf("%s step %d %s", moment, i+1, target), func(t *testing.T) {
				f := newStepFixture(t)
				f.rename(t)
				before, announced := f.view(t), len(*f.changes)
				gate := newStepGate(t, f, tables)
				gate.exec(t, `UPDATE step_gate SET armed=1,refused=?,at_commit=?`, i+1, at)
				if err := f.service.ReconcilePendingRetargets(t.Context()); err == nil {
					t.Fatal("the rename hid a failed step")
				}
				gate.exec(t, `UPDATE step_gate SET armed=0`)
				if left := f.view(t); !left.equal(before) && !left.equal(after) {
					t.Fatalf("a failed step left a state between\n  before %v\n  left   %v\n  after  %v", before, left, after)
				}
				d := f.document(t)
				for _, change := range (*f.changes)[announced:] {
					if change.Document.Revision > d.Revision {
						t.Fatalf("revision %d was announced, revision %d is stored", change.Document.Revision, d.Revision)
					}
				}
				if d.Path == "b.txt" {
					f.write(t, "a.txt", "new\n")
					f.open(t, "a.txt")
				}
				opened := len(f.view(t).documents)
				testutil.FailErr(t, "finish the rename", f.service.ReconcilePendingRetargets(t.Context()))
				left := f.view(t)
				if got := f.document(t); len(left.documents) != opened || got.Path != "b.txt" || got.Draft != d.Draft {
					t.Fatalf("the finished rename left %v", left)
				}
			})
		}
	}
}

// A document at the destination of a rename has no file there, but can hold
// unsaved text. Neither that text nor the arriving one is lost, whenever it was
// typed, for a file and for a folder.
func TestARenameOntoUnsavedTextKeepsBothTexts(t *testing.T) {
	for name, paths := range map[string]struct{ from, to, moving, waiting string }{
		"a file":   {"a.txt", "b.txt", "a.txt", "b.txt"},
		"a folder": {"früher", "später", "früher/deep/a.txt", "später/deep/a.txt"},
	} {
		for _, typed := range []string{"before the rename", "during the rename"} {
			t.Run(name+" "+typed, func(t *testing.T) {
				f := newStepFixture(t)
				edit := func(path, text string) string {
					testutil.FailErr(t, "make the folder", os.MkdirAll(filepath.Dir(filepath.Join(f.root, path)), 0o755))
					f.write(t, path, "file\n")
					d := f.open(t, path)
					return f.typeInto(t, d.ID, text)
				}
				moving, waiting := edit(paths.moving, "moving\n"), ""
				if typed == "before the rename" {
					waiting = edit(paths.waiting, "waiting\n")
					testutil.FailErr(t, "remove the destination", os.RemoveAll(filepath.Join(f.root, paths.to)))
				}
				_, err := f.mutations.Rename(t.Context(), uuid.NewString(), f.project, projectsource.SourceRenameRequest{RootID: f.rootID, From: paths.from, To: paths.to,
					Prepare: func(ctx context.Context, plan projectsource.SourceRenamePlan) error {
						_, err := f.service.PrepareRetarget(ctx, f.project, plan)
						return err
					}})
				if typed == "before the rename" {
					var unsaved *UnsavedTextError
					if !errors.As(err, &unsaved) || unsaved.Path != paths.waiting {
						t.Fatalf("the rename did not name the unsaved text: %v", err)
					}
				} else {
					testutil.FailErr(t, "rename", err)
					waiting = f.typeInto(t, f.open(t, paths.waiting).ID, "waiting\n")
				}
				testutil.FailErr(t, "let the documents follow", f.service.ReconcilePendingRetargets(t.Context()))
				for id, want := range map[string]struct{ path, draft string }{moving: {paths.moving, "moving\n"}, waiting: {paths.waiting, "waiting\n"}} {
					d, err := f.store.Get(t.Context(), id)
					testutil.FailErr(t, "read a document after the rename", err)
					if d.Path != want.path || d.Draft != want.draft || !d.Dirty {
						t.Fatalf("%s holds %q, want %s with %q", d.Path, d.Draft, want.path, want.draft)
					}
				}
			})
		}
	}
}

// Another request can finish a rename first. Following it again changes nothing
// and is no failure.
func TestARenameIsFollowedOnce(t *testing.T) {
	f := newStepFixture(t)
	id := f.rename(t)
	testutil.FailErr(t, "follow through another request", f.service.ReconcilePendingRetargets(t.Context()))
	want := f.document(t)
	testutil.FailErr(t, "follow again", f.service.ReconcileRetarget(t.Context(), id))
	if got := f.document(t); got.Path != "b.txt" || got.Revision != want.Revision {
		t.Fatalf("the second pass moved the document to %q, revision %d; want %q, %d", got.Path, got.Revision, want.Path, want.Revision)
	}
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
