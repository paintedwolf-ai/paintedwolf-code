package editordoc

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/documentcore"
	"github.com/lycaon/lycaon/internal/projectsource"
	"github.com/lycaon/lycaon/internal/testutil"
)

// documentOperations are the ways a document changes. Each arranges a document
// with unsaved text and returns a request that can be sent more than once.
var documentOperations = map[string]func(*testing.T, *stepFixture) func(context.Context) error{
	"typing": func(t *testing.T, f *stepFixture) func(context.Context) error {
		peer, joined := replicaForTest(t, f.externalFixture, f.document(t), "peer")
		submission := peerEdit(t, peer, joined, "peer", documentcore.Edit{Insert: "typed "})
		return func(ctx context.Context) error {
			_, err := f.service.SubmitReplica(ctx, f.project.ID, f.id, submission)
			return err
		}
	},
	"replacing the draft": func(t *testing.T, f *stepFixture) func(context.Context) error {
		in := SnapshotReplacement{DocumentCommand: f.command(t), Content: "replaced\n", EOL: "lf"}
		return func(ctx context.Context) error {
			_, err := f.service.ReplaceSnapshot(ctx, f.id, f.project.ID, in)
			return err
		}
	},
	"discarding the draft": func(t *testing.T, f *stepFixture) func(context.Context) error {
		in := f.command(t)
		return func(ctx context.Context) error {
			_, err := f.service.Discard(ctx, f.id, f.project.ID, in)
			return err
		}
	},
	"reloading the file": func(t *testing.T, f *stepFixture) func(context.Context) error {
		f.write(t, "a.txt", "theirs\n")
		in := f.command(t)
		return func(ctx context.Context) error {
			_, err := f.service.Reload(ctx, f.project, f.id, in)
			return err
		}
	},
	"opening": func(t *testing.T, f *stepFixture) func(context.Context) error {
		f.write(t, "a.txt", "theirs\nbase\n")
		return func(ctx context.Context) error {
			_, err := f.service.Open(ctx, f.project, "a.txt", f.rootID, "", "window", nil)
			return err
		}
	},
	"taking in the file": func(t *testing.T, f *stepFixture) func(context.Context) error {
		f.write(t, "a.txt", "theirs\nbase\n")
		return f.observe
	},
	"taking in its removal": func(t *testing.T, f *stepFixture) func(context.Context) error {
		testutil.FailErr(t, "remove the file", os.Remove(filepath.Join(f.root, "a.txt")))
		return f.observe
	},
	"saving": func(t *testing.T, f *stepFixture) func(context.Context) error {
		return f.save(t)
	},
	"saving a removed file": func(t *testing.T, f *stepFixture) func(context.Context) error {
		testutil.FailErr(t, "remove the file", os.Remove(filepath.Join(f.root, "a.txt")))
		testutil.FailErr(t, "observe the removal", f.observe(t.Context()))
		return f.save(t)
	},
	"solving a conflict": func(t *testing.T, f *stepFixture) func(context.Context) error {
		f.write(t, "a.txt", "theirs\nbase\n")
		if err := f.save(t)(t.Context()); !errors.Is(err, projectsource.ErrSourceWriteConflict) {
			t.Fatalf("saving over another program's text: %v", err)
		}
		in := f.command(t)
		read, err := readDocumentSource(f.project, f.document(t))
		testutil.FailErr(t, "read the other program's text", err)
		resolution := ConflictResolution{ClientID: in.ClientID, OperationID: in.OperationID, ExpectedRevision: in.ExpectedRevision,
			DiskSHA256: read.SHA256, Content: "solved\n", EOL: "lf"}
		return func(ctx context.Context) error {
			_, err := f.service.Resolve(ctx, f.project, f.id, resolution)
			return err
		}
	},
	"an agent's edit": func(t *testing.T, f *stepFixture) func(context.Context) error {
		return f.edit(t)
	},
	"an agent's edit, sent again": func(t *testing.T, f *stepFixture) func(context.Context) error {
		edit := f.edit(t)
		ctx, cancel := context.WithCancel(t.Context())
		f.service.SetBeforePublish(func(context.Context, *Document, *Mutation) { cancel() })
		if err := edit(ctx); err == nil {
			t.Fatal("the edit was not stopped before its file was written")
		}
		f.service.SetBeforePublish(nil)
		return edit
	},
	"undoing an agent's edit": func(t *testing.T, f *stepFixture) func(context.Context) error {
		testutil.FailErr(t, "edit", f.edit(t)(t.Context()))
		changes, err := f.service.Changes(t.Context(), f.project.ID, f.id, 0, 1)
		testutil.FailErr(t, "read the changes", err)
		in := RevertChange{ClientID: "window", OperationID: uuid.NewString(), ChangeOperationID: changes[0].OperationID, Epoch: changes[0].Epoch}
		return func(ctx context.Context) error {
			_, err := f.service.Revert(ctx, f.project.ID, f.id, in)
			return err
		}
	},
	"renaming": func(t *testing.T, f *stepFixture) func(context.Context) error {
		f.rename(t)
		return f.service.ReconcilePendingRetargets
	},
}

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
	_, err = f.service.ReplaceSnapshot(t.Context(), f.id, f.project.ID, SnapshotReplacement{DocumentCommand: f.command(t), Content: "base\nmine\n", EOL: "lf"})
	testutil.FailErr(t, "type", err)
	return f
}

func (f *stepFixture) document(t *testing.T) *Document {
	t.Helper()
	d, err := f.store.Get(t.Context(), f.id)
	testutil.FailErr(t, "read the document", err)
	return d
}

func (f *stepFixture) command(t *testing.T) DocumentCommand {
	t.Helper()
	return DocumentCommand{ClientID: "window", OperationID: uuid.NewString(), ExpectedRevision: f.document(t).Revision}
}

func (f *stepFixture) observe(ctx context.Context) error {
	_, err := f.service.ObserveDisk(ctx, f.project, f.id, "window")
	return err
}

func (f *stepFixture) save(t *testing.T) func(context.Context) error {
	t.Helper()
	in := f.command(t)
	return func(ctx context.Context) error {
		_, err := f.service.Save(ctx, f.project, f.id, in.ClientID, in.OperationID, "", 0, in.ExpectedRevision)
		return err
	}
}

// errEditNotOnDisk marks an agent's edit that the document holds and the file
// does not. The agent is told so, and sending the edit again saves it.
var errEditNotOnDisk = errors.New("the edit is not on disk")

func (f *stepFixture) edit(t *testing.T) func(context.Context) error {
	t.Helper()
	d := f.document(t)
	in := agentEdit(d, d.Draft+"agent\n")
	return func(ctx context.Context) error {
		result, err := f.service.ApplyAgentEdit(ctx, in)
		if err != nil {
			return err
		}
		if !result.Saved {
			return errors.Join(errEditNotOnDisk, result.PublicationError)
		}
		return nil
	}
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

// accepted is the state between the two halves of an operation that also
// writes the file: its text is the draft, and the file is still the old one.
func accepted(before, after view) []documentView {
	out := slices.Clone(before.documents)
	for i := range out {
		if len(after.documents) <= i {
			break
		}
		out[i].Draft, out[i].EOL, out[i].Diverged = after.documents[i].Draft, after.documents[i].EOL, false
		if text, exists := before.files[out[i].Path]; exists {
			out[i].Base = text
		}
		out[i].Dirty = out[i].Draft != out[i].Base
	}
	return out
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

// uninterrupted runs an operation once and says which rows it wrote, whether
// it wrote the file, and what it left.
func uninterrupted(t *testing.T, arrange func(*testing.T, *stepFixture) func(context.Context) error) (targets []string, publishes bool, after view) {
	t.Helper()
	f := newStepFixture(t)
	request := arrange(t, f)
	tables := stepGate{f: f}.names(t, `SELECT name FROM pragma_table_list WHERE schema='main' AND type='table' AND name NOT LIKE 'sqlite_%'`)
	gate := newStepGate(t, f, tables)
	f.service.SetBeforePublish(func(context.Context, *Document, *Mutation) { publishes = true })
	gate.exec(t, `UPDATE step_gate SET armed=1`)
	testutil.FailErr(t, "run without a failure", request(t.Context()))
	gate.exec(t, `UPDATE step_gate SET armed=0`)
	targets = gate.targets(t)
	if len(targets) == 0 {
		t.Fatal("the operation wrote nothing")
	}
	return targets, publishes, f.view(t)
}

// eachFailedStep runs check once for every step of every operation, after that
// step has failed.
func eachFailedStep(t *testing.T, check func(t *testing.T, f *stepFixture, request func(context.Context) error, before, after view)) {
	for name, arrange := range documentOperations {
		t.Run(name, func(t *testing.T) {
			targets, publishes, after := uninterrupted(t, arrange)
			tables := slices.Compact(slices.Sorted(slices.Values(targets)))
			fail := func(step string, refuse func(*testing.T, *stepFixture) (context.Context, func())) {
				t.Run(step, func(t *testing.T) {
					f := newStepFixture(t)
					request := arrange(t, f)
					before := f.view(t)
					ctx, restore := refuse(t, f)
					err := request(ctx)
					restore()
					if err == nil {
						t.Fatal("the operation hid a failed step")
					}
					check(t, f, request, before, after)
				})
			}
			for i, target := range targets {
				for at, moment := range []string{"writing", "committing"} {
					fail(fmt.Sprintf("%s step %d %s", moment, i+1, target), func(t *testing.T, f *stepFixture) (context.Context, func()) {
						gate := newStepGate(t, f, tables)
						gate.exec(t, `UPDATE step_gate SET armed=1,refused=?,at_commit=?`, i+1, at)
						return t.Context(), func() { gate.exec(t, `UPDATE step_gate SET armed=0`) }
					})
				}
			}
			if publishes {
				fail("writing the file", func(t *testing.T, f *stepFixture) (context.Context, func()) {
					ctx, cancel := context.WithCancel(t.Context())
					f.service.SetBeforePublish(func(context.Context, *Document, *Mutation) { cancel() })
					return ctx, func() { f.service.SetBeforePublish(nil) }
				})
			}
		})
	}
}

// Whatever step of a change fails, the document is as it was or has the whole
// change, nobody was told more, and the same request again completes it.
func TestAFailedStepLeavesTheDocumentBeforeOrAfterItsChange(t *testing.T) {
	eachFailedStep(t, func(t *testing.T, f *stepFixture, request func(context.Context) error, before, after view) {
		left := f.view(t)
		if !slices.Equal(left.documents, before.documents) && !slices.Equal(left.documents, after.documents) && !slices.Equal(left.documents, accepted(before, after)) {
			t.Fatalf("a failed step left a state between\n  before %v\n  left   %v\n  after  %v", before, left, after)
		}
		d := f.document(t)
		for _, change := range *f.changes {
			if change.Document.ID == d.ID && change.Document.Revision > d.Revision {
				t.Fatalf("revision %d was announced, revision %d is stored", change.Document.Revision, d.Revision)
			}
		}
		testutil.FailErr(t, "send the request again", request(t.Context()))
		if repeated := f.view(t); !repeated.equal(after) {
			t.Fatalf("the repeated request ends elsewhere\n  got  %v\n  want %v", repeated, after)
		}
	})
}

// A window that joins after a failed step receives the stored text and nothing
// of the change that was refused.
func TestARefusedChangeReachesNoWindow(t *testing.T) {
	eachFailedStep(t, func(t *testing.T, f *stepFixture, _ func(context.Context) error, _, _ view) {
		d := f.document(t)
		if err := os.Remove(filepath.Join(f.root, d.Path)); err != nil && !errors.Is(err, os.ErrNotExist) {
			testutil.FailErr(t, "remove the file", err)
		}
		peer, joined := replicaForTest(t, f.externalFixture, d, "peer")
		snapshot, err := peer.Call(t.Context(), documentcore.Request{Action: "inspect", Handle: 1})
		testutil.FailErr(t, "read the window's text", err)
		if snapshot.Text != joined.Draft {
			t.Fatalf("the window shows %q, the document holds %q", snapshot.Text, joined.Draft)
		}
	})
}

// While a rename has moved the file and the document has not followed yet,
// another file can stand at the old path. No operation takes it for the
// document's file, and the document arrives with its own text.
func TestNoOperationTouchesTheFileOfADocumentThatIsMoving(t *testing.T) {
	const stranger = "stranger\n"
	for name, arrange := range documentOperations {
		if name == "renaming" {
			continue
		}
		t.Run(name, func(t *testing.T) {
			f := newStepFixture(t)
			request := arrange(t, f)
			if _, err := os.Stat(filepath.Join(f.root, "a.txt")); err != nil {
				f.write(t, "a.txt", "base\n")
			}
			f.rename(t)
			f.write(t, "a.txt", stranger)
			before := f.document(t)
			err := request(t.Context())
			if err != nil && !errors.Is(err, projectsource.ErrSourceBusy) && !errors.Is(err, errEditNotOnDisk) {
				t.Errorf("the operation failed for another reason than the rename: %v", err)
			}
			d := f.document(t)
			if f.disk(t, "a.txt") != stranger || strings.Contains(d.Draft, "stranger") {
				t.Fatalf("file %q, draft %q", f.disk(t, "a.txt"), d.Draft)
			}
			if d.BaseContent != before.BaseContent && d.BaseContent != d.Draft || strings.Contains(d.BaseContent, "stranger") || d.Absent != before.Absent || d.Diverged != before.Diverged {
				t.Fatalf("the document took in another file\n  before %+v\n  after  %+v", before.DocumentBase, d.DocumentBase)
			}
			testutil.FailErr(t, "let the document follow", f.service.ReconcilePendingRetargets(t.Context()))
			if moved := f.document(t); moved.Path != "b.txt" || moved.Draft != d.Draft {
				t.Fatalf("the document arrived at %q with %q, want %q", moved.Path, moved.Draft, d.Draft)
			}
		})
	}
}
