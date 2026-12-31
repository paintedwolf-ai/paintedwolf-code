package sourcecontracts

import (
	"context"
	"database/sql"
	"encoding/json"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"

	"github.com/google/uuid"
	hostapi "github.com/lycaon/lycaon/internal/api"
	"github.com/lycaon/lycaon/internal/api/contractfixture"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/documentcore"
	"github.com/lycaon/lycaon/internal/editordoc"
	"github.com/lycaon/lycaon/internal/editordoc/editordoctest"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/projectsource"
	"github.com/lycaon/lycaon/internal/repochange/repochangetest"
	"github.com/lycaon/lycaon/internal/sandbox"
	sessionstore "github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/sourcebranch"
	"github.com/lycaon/lycaon/internal/sourcefeed"
	"github.com/lycaon/lycaon/internal/sourceledger"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/gittest"
	"github.com/lycaon/lycaon/internal/toolprofiles"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native"
	wire "github.com/lycaon/lycaon/pkg/api"
)

// movedDocuments is a project with two folders, whose files can be moved by a
// person, by the agent and by a program outside the host.
type movedDocuments struct {
	srv       *hostapi.Server
	editors   *editordoc.Service
	mutations *projectsource.SourceMutationService
	ledger    *sourceledger.Store
	database  *db.Store
	project   *project.Project
}

func newMovedDocuments(t *testing.T) *movedDocuments {
	t.Helper()
	repochangetest.Acquire(t)
	f := &movedDocuments{}
	ledger, database, withLedger := contractfixture.TestSourceLedger(t)
	f.ledger, f.database = ledger, database
	f.srv = contractfixture.NewTestServer(t, withLedger, contractfixture.WithSessionStore(sessionstore.NewSQL(database)), contractfixture.WithTestUserNotices(t), func(d *hostapi.Dependencies) {
		f.editors = editordoc.New(editordoctest.NewStore(database), ledger, ledger.History, d.Core.Projects, documentcore.New)
		f.mutations = d.Source.SourceMutations
		f.editors.SetSourceMutations(f.mutations)
		d.Source.EditorDocuments = f.editors
	})
	t.Cleanup(func() { testutil.FailErr(t, "close documents", f.editors.Close(context.Background())) })
	roots := make([]project.AttachRootParams, 2)
	for i, label := range []string{"one", "two"} {
		dir, err := filepath.EvalSymlinks(t.TempDir())
		testutil.FailErr(t, "resolve folder", err)
		roots[i] = project.AttachRootParams{Path: dir, Label: label}
	}
	p, err := f.srv.Sources.Workspace.ProjectRegistry.Create(t.Context(), project.CreateParams{Name: "moves", Roots: roots})
	testutil.FailErr(t, "create project", err)
	f.project = p
	contractfixture.StopBackgroundOnCleanup(t, f.srv)
	return f
}

func (f *movedDocuments) abs(root int, rel string) string {
	return filepath.Join(f.project.Roots[root].Path, filepath.FromSlash(rel))
}

func (f *movedDocuments) seed(t *testing.T, root int, rel, text string) {
	t.Helper()
	testutil.FailErr(t, "create folder", os.MkdirAll(filepath.Dir(f.abs(root, rel)), 0o755))
	testutil.FailErr(t, "write "+rel, os.WriteFile(f.abs(root, rel), []byte(text), 0o644))
}

// typed opens a file and leaves unsaved text in it.
func (f *movedDocuments) typed(t *testing.T, root int, rel, text string) *editordoc.Document {
	t.Helper()
	d, err := f.editors.Open(t.Context(), f.project, rel, f.project.Roots[root].ID, "", "window", nil)
	testutil.FailErr(t, "open "+rel, err)
	d, err = f.editors.ReplaceSnapshot(t.Context(), d.ID, f.project.ID, editordoc.SnapshotReplacement{
		DocumentCommand: editordoc.DocumentCommand{ClientID: "window", OperationID: uuid.NewString(), ExpectedRevision: d.Revision},
		Content:         text, EOL: "lf",
	})
	testutil.FailErr(t, "type in "+rel, err)
	return d
}

func (f *movedDocuments) current(t *testing.T, id string) *editordoc.Document {
	t.Helper()
	d, err := f.editors.CurrentSnapshot(t.Context(), f.project.ID, id)
	testutil.FailErr(t, "read document", err)
	return d
}

func (f *movedDocuments) tryPersonRename(t *testing.T, from, to string) *httptest.ResponseRecorder {
	t.Helper()
	return contractfixture.SourceJSONRequest(t, f.srv, http.MethodPost, "/v1/projects/"+f.project.ID+"/source/rename?checkout_target=project", wire.RenameProjectSourceRequest{
		OperationID: uuid.NewString(), RootID: f.project.Roots[0].ID, From: from, To: to,
	})
}

func (f *movedDocuments) personRenames(t *testing.T, from, to string) {
	t.Helper()
	if w := f.tryPersonRename(t, from, to); w.Code != http.StatusOK {
		t.Fatalf("rename status=%d body=%s", w.Code, w.Body.String())
	}
}

func (f *movedDocuments) personTravels(t *testing.T, direction string) {
	t.Helper()
	if w := f.tryPersonTravel(t, direction); w.Code != http.StatusOK {
		t.Fatalf("%s status=%d body=%s", direction, w.Code, w.Body.String())
	}
}

func (f *movedDocuments) tryPersonTravel(t *testing.T, direction string) *httptest.ResponseRecorder {
	t.Helper()
	w := httptest.NewRecorder()
	f.srv.ServeHTTP(w, contractfixture.NewAuthedRequest(http.MethodGet, "/v1/projects/"+f.project.ID+"/source/history", nil))
	var history wire.SourceHistoryState
	testutil.FailErr(t, "decode history", json.Unmarshal(w.Body.Bytes(), &history))
	entry := history.Undo
	if direction == "redo" {
		entry = history.Redo
	}
	if entry == nil {
		t.Fatalf("nothing to %s: %s", direction, w.Body.String())
	}
	return contractfixture.SourceJSONRequest(t, f.srv, http.MethodPost, "/v1/projects/"+f.project.ID+"/source/history/"+direction+"?checkout_target=project",
		wire.SourceHistoryMutationRequest{OperationID: uuid.NewString(), ExpectedEntryID: entry.ID})
}

func (f *movedDocuments) agentMoves(t *testing.T, fromRoot int, from string, toRoot int, to string) error {
	t.Helper()
	boundary := sandbox.NewBoundary(sandbox.Config{ProjectRootRequired: true, RejectSymlinkEscape: true}, []sandbox.ToolProfile{{
		ID: toolprofiles.DefaultToolProfileID, Tools: map[string]bool{"read": true, "write": true, "move": true, "copy": true, "delete": true, "mkdir": true},
	}})
	roots := make([]projectroot.RootRef, len(f.project.Roots))
	for i, root := range f.project.Roots {
		roots[i] = projectroot.RootRef{ID: root.ID, Label: root.Label, Path: root.Path, IsPrimary: root.IsPrimary}
	}
	tc := tools.ToolContext{
		Identity: tools.InvocationIdentity{ProjectID: f.project.ID, Agent: toolprofiles.DefaultToolProfileID, ToolCallID: uuid.NewString()},
		Source: tools.InvocationSource{Roots: roots, ActiveRootID: roots[0].ID, SourceWorkspaceKind: wire.SourceWorkspaceKindProject,
			SourceLedger: f.ledger, SourceMutations: f.mutations},
	}
	_, err := (&native.MoveTool{Boundary: boundary}).Move(t.Context(), native.MoveInput{
		Pairs: []native.FilePair{{From: f.abs(fromRoot, from), To: f.abs(toRoot, to)}}, Directories: true,
	}, tc)
	return err
}

// programMoves renames underneath the host and returns once the watcher has
// named both paths, or once an inventory of a window it could not name has moved
// the documents. An unnamed window may still be about the files before the move.
func (f *movedDocuments) programMoves(t *testing.T, fromRoot int, from string, toRoot int, to string, move func(from, to string) error) {
	t.Helper()
	f.srv.Sources.Watch.EnsureSourceWatch(t.Context(), f.project.ID)
	t.Cleanup(func() {
		testutil.FailErr(t, "stop watch", sourcefeed.StopProjectWatch(context.Background(), f.project.ID))
	})
	contractfixture.DrainBackground(t, f.srv)
	waiting := map[sourcefeed.Address]bool{
		{RootID: f.project.Roots[fromRoot].ID, Path: from}: true,
		{RootID: f.project.Roots[toRoot].ID, Path: to}:     true,
	}
	testutil.FailErr(t, "create destination folder", os.MkdirAll(filepath.Dir(f.abs(toRoot, to)), 0o755))
	contractfixture.DrainBackground(t, f.srv)
	notices := make(chan sourcefeed.Notice, 1024)
	defer sourcefeed.SubscribeAll(func(projectID, _ string, notice sourcefeed.Notice) {
		if projectID == f.project.ID {
			notices <- notice
		}
	})()
	testutil.FailErr(t, "rename underneath", move(f.abs(fromRoot, from), f.abs(toRoot, to)))
	for len(waiting) > 0 {
		notice := testutil.Receive(t, "the watcher to publish the move", notices)
		if len(notice.Changed) == 0 {
			contractfixture.DrainBackground(t, f.srv)
			if !f.documentAtOrBelow(t, fromRoot, from) {
				return
			}
		}
		for _, address := range notice.Changed {
			delete(waiting, address)
		}
	}
	contractfixture.DrainBackground(t, f.srv)
}

// workerLands moves the entry and records it as the landing of a worker's result
// does: each file as a deletion and a creation that keeps the file's identity.
func (f *movedDocuments) workerLands(t *testing.T, from, to string, creationFirst bool) {
	t.Helper()
	files := map[string]string{}
	testutil.FailErr(t, "list the moved files", filepath.WalkDir(f.abs(0, from), func(path string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		below, err := filepath.Rel(f.abs(0, from), path)
		files[filepath.ToSlash(filepath.Join(from, below))] = filepath.ToSlash(filepath.Join(to, below))
		return err
	}))
	testutil.FailErr(t, "create destination folder", os.MkdirAll(filepath.Dir(f.abs(0, to)), 0o755))
	testutil.FailErr(t, "land the files", os.Rename(f.abs(0, from), f.abs(0, to)))
	var records []sourceledger.RecordInput
	for old, landed := range files {
		head, err := db.New(f.database).GetTrunkSourceHeadByPath(t.Context(), db.GetTrunkSourceHeadByPathParams{ProjectID: f.project.ID, RootID: f.project.Roots[0].ID, Path: old})
		testutil.FailErr(t, "read the file's identity", err)
		content, err := os.ReadFile(f.abs(0, landed))
		testutil.FailErr(t, "read the landed file", err)
		record := func(path string, op wire.SourceChangeOp) sourceledger.RecordInput {
			return sourceledger.RecordInput{
				RecordLocation: sourceledger.RecordLocation{RootID: f.project.Roots[0].ID, Path: path, EntryKind: sourceledger.EntryKindFile},
				ProjectID:      f.project.ID, FileID: head.FileID, Op: op, Origin: wire.SourceChangeOriginAgent, Cause: sourceledger.CauseOverlayPromote,
			}
		}
		deletion, creation := record(old, wire.SourceChangeOpDelete), record(landed, wire.SourceChangeOpCreate)
		deletion.Before, deletion.BeforeSHA256, deletion.BeforeSize = content, head.ContentSha256, int64(len(content))
		creation.After, creation.AfterSHA256, creation.AfterSize = content, head.ContentSha256, int64(len(content))
		if creationFirst {
			records = append(records, creation, deletion)
		} else {
			records = append(records, deletion, creation)
		}
	}
	testutil.FailErr(t, "record the landing", f.ledger.RecordBatch(t.Context(), records))
}

func (f *movedDocuments) documentAtOrBelow(t *testing.T, root int, path string) bool {
	t.Helper()
	var found bool
	testutil.FailErr(t, "look for documents at "+path, f.database.QueryRowContext(t.Context(),
		`SELECT EXISTS(SELECT 1 FROM editor_documents WHERE root_id=?1 AND (path=?2 OR substr(path,1,length(?2)+1)=?2||'/'))`,
		f.project.Roots[root].ID, path).Scan(&found))
	return found
}

func TestOpenDocumentFollowsItsFileWhoeverMovesIt(t *testing.T) {
	movers := map[string]struct {
		otherRoot bool
		move      func(*testing.T, *movedDocuments, string, string)
		// back is set when the mover ends where it began.
		back bool
	}{
		"person": {move: func(t *testing.T, f *movedDocuments, from, to string) { f.personRenames(t, from, to) }},
		"undo": {back: true, move: func(t *testing.T, f *movedDocuments, from, to string) {
			f.personRenames(t, from, to)
			f.personTravels(t, "undo")
		}},
		"redo": {move: func(t *testing.T, f *movedDocuments, from, to string) {
			f.personRenames(t, from, to)
			f.personTravels(t, "undo")
			f.personTravels(t, "redo")
		}},
		"agent": {move: func(t *testing.T, f *movedDocuments, from, to string) {
			testutil.FailErr(t, "agent move", f.agentMoves(t, 0, from, 0, to))
		}},
		"agent to the other folder": {otherRoot: true, move: func(t *testing.T, f *movedDocuments, from, to string) {
			testutil.FailErr(t, "agent move", f.agentMoves(t, 0, from, 1, to))
		}},
		"worker landing": {move: func(t *testing.T, f *movedDocuments, from, to string) { f.workerLands(t, from, to, false) }},
		"worker landing, creation first": {move: func(t *testing.T, f *movedDocuments, from, to string) {
			f.workerLands(t, from, to, true)
		}},
		"program": {move: func(t *testing.T, f *movedDocuments, from, to string) { f.programMoves(t, 0, from, 0, to, os.Rename) }},
		"git mv": {move: func(t *testing.T, f *movedDocuments, from, to string) {
			repo := f.project.Roots[0].Path
			gittest.Run(t, repo, "init")
			gittest.CommitAll(t, repo, "files")
			f.programMoves(t, 0, from, 0, to, func(from, to string) error {
				gittest.Run(t, repo, "mv", from, to)
				return nil
			})
		}},
		"program to the other folder": {otherRoot: true, move: func(t *testing.T, f *movedDocuments, from, to string) {
			f.programMoves(t, 0, from, 1, to, os.Rename)
		}},
	}
	entries := map[string]struct{ file, from, to, moved string }{
		"file":             {"a.txt", "a.txt", "b.txt", "b.txt"},
		"file into folder": {"a.txt", "a.txt", "new/deep/a.txt", "new/deep/a.txt"},
		"folder":           {"src/in/a.txt", "src", "lib", "lib/in/a.txt"},
	}
	for mover, move := range movers {
		for entry, e := range entries {
			t.Run(mover+"/"+entry, func(t *testing.T) {
				f := newMovedDocuments(t)
				f.seed(t, 0, e.file, "saved\n")
				f.seed(t, 0, "stays.txt", "saved\n")
				document := f.typed(t, 0, e.file, "unsaved\n")
				other := f.typed(t, 0, "stays.txt", "unsaved too\n")
				move.move(t, f, e.from, e.to)

				root, path := 0, e.moved
				if move.otherRoot {
					root = 1
				}
				if move.back {
					path = e.file
				}
				got := f.current(t, document.ID)
				if got.RootID != f.project.Roots[root].ID || got.Path != path || got.Draft != "unsaved\n" || !got.Dirty || got.Absent {
					t.Fatalf("document is at %s:%s absent=%v dirty=%v draft=%q, its file is at %s:%s", got.RootID, got.Path, got.Absent, got.Dirty, got.Draft, f.project.Roots[root].ID, path)
				}
				if stays := f.current(t, other.ID); stays.Path != "stays.txt" || stays.Draft != "unsaved too\n" {
					t.Fatalf("another document changed: %+v", stays)
				}
				_, err := f.editors.Save(t.Context(), f.project, got.ID, "window", uuid.NewString(), "", 0, got.Revision)
				testutil.FailErr(t, "save after the move", err)
				saved, err := os.ReadFile(f.abs(root, path))
				testutil.FailErr(t, "read moved file", err)
				if string(saved) != "unsaved\n" {
					t.Fatalf("saved file holds %q", saved)
				}
				if root != 0 || path != e.file {
					if _, err := os.Lstat(f.abs(0, e.file)); !os.IsNotExist(err) {
						t.Fatalf("the save wrote the old path: %v", err)
					}
				}
			})
		}
	}
}

// moveEvents keeps the renames that the host announces.
type moveEvents struct {
	mu      sync.Mutex
	renames []wire.SourceChange
}

func (e *moveEvents) SourceChanged(_ context.Context, event wire.SourceChangesEvent) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	for _, change := range event.Changes {
		if change.Op == wire.SourceChangeOpRename {
			e.renames = append(e.renames, change)
		}
	}
	return nil
}

func (e *moveEvents) SourceChangedTx(ctx context.Context, _ *sql.Tx, event wire.SourceChangesEvent) error {
	return e.SourceChanged(ctx, event)
}

func (e *moveEvents) Deliver() {}

// requireStaying checks which documents the last announced rename left behind.
func (e *moveEvents) requireStaying(t *testing.T, want ...string) {
	t.Helper()
	e.mu.Lock()
	defer e.mu.Unlock()
	if len(e.renames) == 0 {
		t.Fatal("no rename was announced")
	}
	if got := e.renames[len(e.renames)-1]; !slices.Equal(got.StayingDocuments, want) {
		t.Fatalf("the move from %s to %s announced %q as staying, want %q", got.FromPath, got.Path, got.StayingDocuments, want)
	}
}

// A path whose file is gone can still hold unsaved text. No move may take that
// text away, nor the text that moves. The host refuses its own moves until the
// person discards the waiting text; a program outside the host moves the file.
func TestMoveOntoUnsavedTextLosesNeitherText(t *testing.T) {
	refusal := func(t *testing.T, w *httptest.ResponseRecorder, waiting string) bool {
		t.Helper()
		if w.Code == http.StatusOK {
			return true
		}
		var refused wire.ErrorResponse
		testutil.FailErr(t, "decode the refusal", json.Unmarshal(w.Body.Bytes(), &refused))
		if w.Code != http.StatusConflict || refused.Code != wire.ApiErrorCodeSourceHasUnsavedText || refused.Details["path"] != waiting {
			t.Fatalf("refusal is %d %+v, want one that names %s", w.Code, refused, waiting)
		}
		return false
	}
	// Each mover brings the text typed in a.txt to another path and back or on.
	movers := map[string]struct {
		prepare func(*testing.T, *movedDocuments)
		move    func(t *testing.T, f *movedDocuments, waiting string) (moved bool)
		// at is where the moving document is before, to where the move takes it.
		at, to  string
		root    int
		outside bool
	}{
		"person": {at: "a.txt", to: "b.txt", move: func(t *testing.T, f *movedDocuments, waiting string) bool {
			return refusal(t, f.tryPersonRename(t, "a.txt", "b.txt"), waiting)
		}},
		"undo": {at: "b.txt", to: "a.txt", prepare: func(t *testing.T, f *movedDocuments) { f.personRenames(t, "a.txt", "b.txt") },
			move: func(t *testing.T, f *movedDocuments, waiting string) bool {
				return refusal(t, f.tryPersonTravel(t, "undo"), waiting)
			}},
		"redo": {at: "a.txt", to: "b.txt", prepare: func(t *testing.T, f *movedDocuments) {
			f.personRenames(t, "a.txt", "b.txt")
			f.personTravels(t, "undo")
		}, move: func(t *testing.T, f *movedDocuments, waiting string) bool {
			return refusal(t, f.tryPersonTravel(t, "redo"), waiting)
		}},
		"agent": {at: "a.txt", to: "b.txt", move: func(t *testing.T, f *movedDocuments, _ string) bool {
			return f.agentMoves(t, 0, "a.txt", 0, "b.txt") == nil
		}},
		"agent to the other folder": {at: "a.txt", to: "b.txt", root: 1, move: func(t *testing.T, f *movedDocuments, _ string) bool {
			moved := f.agentMoves(t, 0, "a.txt", 1, "b.txt") == nil
			if _, err := os.Lstat(f.abs(1, "b.txt")); !moved && !os.IsNotExist(err) {
				t.Fatalf("the refused move left a copy: %v", err)
			}
			return moved
		}},
		"program": {at: "a.txt", to: "b.txt", outside: true, move: func(t *testing.T, f *movedDocuments, _ string) bool {
			f.programMoves(t, 0, "a.txt", 0, "b.txt", os.Rename)
			return true
		}},
	}
	for mover, m := range movers {
		t.Run(mover, func(t *testing.T) {
			f := newMovedDocuments(t)
			f.seed(t, 0, "a.txt", "saved a\n")
			moving := f.typed(t, 0, "a.txt", "unsaved a\n")
			if m.prepare != nil {
				m.prepare(t, f)
			}
			f.seed(t, m.root, m.to, "saved b\n")
			waiting := f.typed(t, m.root, m.to, "unsaved b\n")
			testutil.FailErr(t, "remove the target file", os.Remove(f.abs(m.root, m.to)))

			events := &moveEvents{}
			t.Cleanup(sourcefeed.Bind(events))
			if m.move(t, f, m.to) != m.outside {
				t.Fatal("only a program outside the host may move a file onto unsaved text")
			}
			if got := f.current(t, moving.ID); got.Draft != "unsaved a\n" || got.Path != m.at || got.Absent != m.outside {
				t.Fatalf("the moving document is at %s with %q, absent %v", got.Path, got.Draft, got.Absent)
			}
			got := f.current(t, waiting.ID)
			if got.Draft != "unsaved b\n" || got.Path != m.to {
				t.Fatalf("the waiting document is at %s with %q", got.Path, got.Draft)
			}
			if m.outside {
				events.requireStaying(t, m.at)
				return
			}
			_, err := f.editors.Discard(t.Context(), waiting.ID, f.project.ID, editordoc.DocumentCommand{ClientID: "window", OperationID: uuid.NewString(), ExpectedRevision: got.Revision})
			testutil.FailErr(t, "discard the waiting text", err)
			if !m.move(t, f, m.to) {
				t.Fatal("the move is still refused after the text was discarded")
			}
			events.requireStaying(t)
			if got := f.current(t, moving.ID); got.RootID != f.project.Roots[m.root].ID || got.Path != m.to || got.Draft != "unsaved a\n" || got.Absent {
				t.Fatalf("after discarding, the document is at %s:%s with %q, absent %v", got.RootID, got.Path, got.Draft, got.Absent)
			}
		})
	}
}

// When the record of a move fails after the file moved, the document waits
// with it: no save writes the old path, and recovery moves both.
func TestInterruptedMoveKeepsDocumentAndFileTogether(t *testing.T) {
	movers := map[string]func(*testing.T, *movedDocuments){
		"person": func(t *testing.T, f *movedDocuments) { f.tryPersonRename(t, "a.txt", "b.txt") },
		"agent":  func(t *testing.T, f *movedDocuments) { _ = f.agentMoves(t, 0, "a.txt", 0, "b.txt") },
	}
	for mover, move := range movers {
		t.Run(mover, func(t *testing.T) {
			f := newMovedDocuments(t)
			f.seed(t, 0, "a.txt", "saved\n")
			document := f.typed(t, 0, "a.txt", "unsaved\n")
			_, err := f.database.ExecContext(t.Context(), `CREATE TRIGGER interrupt_move BEFORE UPDATE OF path ON editor_documents BEGIN SELECT RAISE(ABORT,'interrupted'); END`)
			testutil.FailErr(t, "interrupt the record", err)
			move(t, f)
			if _, err := os.Lstat(f.abs(0, "b.txt")); err != nil {
				t.Fatalf("the interruption came before the file moved: %v", err)
			}
			got := f.current(t, document.ID)
			if _, err := f.editors.Save(t.Context(), f.project, got.ID, "window", uuid.NewString(), "", 0, got.Revision); err == nil {
				t.Fatal("a save landed during an unsettled move")
			}
			if _, err := os.Lstat(f.abs(0, "a.txt")); !os.IsNotExist(err) {
				t.Fatalf("the old path was written: %v", err)
			}

			_, err = f.database.ExecContext(t.Context(), `DROP TRIGGER interrupt_move`)
			testutil.FailErr(t, "end the interruption", err)
			testutil.FailErr(t, "recover", f.mutations.Recover(t.Context()))
			got = f.current(t, document.ID)
			if got.Path != "b.txt" || got.Draft != "unsaved\n" {
				t.Fatalf("after recovery the document is at %s with %q", got.Path, got.Draft)
			}
			_, err = f.editors.Save(t.Context(), f.project, got.ID, "window", uuid.NewString(), "", 0, got.Revision)
			testutil.FailErr(t, "save after recovery", err)
		})
	}
}

// A file moves away while its document is being saved, and the move is seen
// before the save writes. The save's answer and the files agree, and the
// document stays at the file that holds its text.
func TestSaveAndTheMoveOfItsFileAgree(t *testing.T) {
	f := newMovedDocuments(t)
	f.seed(t, 0, "a.txt", "saved\n")
	document := f.typed(t, 0, "a.txt", "unsaved\n")
	root := f.project.Roots[0]
	testutil.FailErr(t, "move the file", os.Rename(f.abs(0, "a.txt"), f.abs(0, "b.txt")))
	testutil.FailErr(t, "see that the file has gone", f.editors.ObserveExternal(t.Context(), f.project, []editordoc.PathRef{{RootID: root.ID, Path: "a.txt"}}))
	observeMove := func() {
		_, err := f.srv.Sources.Watch.SourceInventory.ObservePaths(t.Context(), f.project.ID,
			[]sourceledger.RootSpec{{ID: root.ID, BranchID: sourcebranch.Trunk, Path: root.Path}},
			[]sourceledger.PathRef{{RootID: root.ID, Path: "a.txt"}, {RootID: root.ID, Path: "b.txt"}})
		testutil.FailErr(t, "see where the file went", err)
	}
	seen := false
	f.editors.SetBeforePublish(func(context.Context, *editordoc.Document, *editordoc.Mutation) {
		seen = true
		observeMove()
	})
	document = f.current(t, document.ID)
	_, err := f.editors.Save(t.Context(), f.project, document.ID, "window", uuid.NewString(), "", 0, document.Revision)
	testutil.FailErr(t, "save", err)
	if !seen {
		t.Fatal("the save never reached its file")
	}
	observeMove()
	for path, want := range map[string]string{"a.txt": "unsaved\n", "b.txt": "saved\n"} {
		if got, err := os.ReadFile(f.abs(0, path)); err != nil || string(got) != want {
			t.Errorf("%s holds %q (%v), want %q", path, got, err, want)
		}
	}
	if got := f.current(t, document.ID); got.Path != "a.txt" || got.Draft != "unsaved\n" || got.Dirty || got.Absent {
		t.Errorf("the document is at %s with %q, unsaved=%t, absent=%t", got.Path, got.Draft, got.Dirty, got.Absent)
	}
}
