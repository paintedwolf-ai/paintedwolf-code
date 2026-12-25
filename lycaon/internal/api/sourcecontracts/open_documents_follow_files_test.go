package sourcecontracts

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"
	hostapi "github.com/lycaon/lycaon/internal/api"
	"github.com/lycaon/lycaon/internal/api/contractfixture"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/documentcore"
	"github.com/lycaon/lycaon/internal/editordoc"
	"github.com/lycaon/lycaon/internal/editordoc/editordoctest"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/projectsource"
	"github.com/lycaon/lycaon/internal/repochange/repochangetest"
	"github.com/lycaon/lycaon/internal/sandbox"
	sessionstore "github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/sourcefeed"
	"github.com/lycaon/lycaon/internal/sourceledger"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/gittest"
	"github.com/lycaon/lycaon/internal/toolprofiles"
	"github.com/lycaon/lycaon/internal/toolrejection"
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

func newMovedDocuments(t *testing.T, opts ...contractfixture.TestDeps) *movedDocuments {
	t.Helper()
	repochangetest.Acquire(t)
	f := &movedDocuments{}
	ledger, database, withLedger := contractfixture.TestSourceLedger(t)
	f.ledger, f.database = ledger, database
	f.srv = contractfixture.NewTestServer(t, withLedger, contractfixture.WithSessionStore(sessionstore.NewSQL(database)), contractfixture.WithTestUserNotices(t), func(d *hostapi.Dependencies) {
		for _, opt := range opts {
			opt(d)
		}
		f.editors = editordoc.New(editordoctest.NewStore(database), ledger, ledger.History, d.Core.Projects, documentcore.New)
		f.mutations = d.Source.SourceMutations
		f.editors.SetSourceMutations(f.mutations)
		d.Source.EditorDocuments = f.editors
	})
	t.Cleanup(func() { testutil.FailErr(t, "close the documents", f.editors.Close(context.Background())) })
	contractfixture.StopBackgroundOnCleanup(t, f.srv)
	return f.withFreshProject(t)
}

func (f *movedDocuments) withFreshProject(t *testing.T) *movedDocuments {
	t.Helper()
	roots := make([]project.AttachRootParams, 2)
	for i, label := range []string{"one", "two"} {
		dir, err := filepath.EvalSymlinks(t.TempDir())
		testutil.FailErr(t, "resolve folder", err)
		roots[i] = project.AttachRootParams{Path: dir, Label: label}
	}
	p, err := f.srv.Sources.Workspace.ProjectRegistry.Create(t.Context(), project.CreateParams{Name: "moves", Roots: roots})
	testutil.FailErr(t, "create project", err)
	clone := *f
	clone.project = p
	return &clone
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
	return contractfixture.SourceJSONRequest(t, f.srv, http.MethodPost, "/v1/projects/"+f.project.ID+"/source/rename", wire.RenameProjectSourceRequest{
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
	return contractfixture.SourceJSONRequest(t, f.srv, http.MethodPost, "/v1/projects/"+f.project.ID+"/source/history/"+direction,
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
			if !f.fileHeadAtOrBelow(t, fromRoot, from) {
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

// observe looks at the named files, or at the whole project, and returns how
// many changes that recorded.
func (f *movedDocuments) observe(t *testing.T, inventory bool, paths ...string) (int, error) {
	t.Helper()
	contractfixture.DrainBackground(t, f.srv)
	effects := func() (count int) {
		testutil.FailErr(t, "count the recorded changes", f.database.QueryRowContext(t.Context(), `SELECT count(*) FROM source_effects WHERE project_id=?`, f.project.ID).Scan(&count))
		return count
	}
	roots := make([]sourceledger.RootSpec, len(f.project.Roots))
	for i, root := range f.project.Roots {
		roots[i] = sourceledger.RootSpec{ID: root.ID, Path: root.Path}
	}
	before := effects()
	if inventory {
		err := f.ledger.Inventory.EnsureInventory(t.Context(), sourceledger.InventoryRequest{
			ProjectID: f.project.ID, RootsGeneration: f.project.RootsGeneration, Roots: roots, Force: true, Wait: true,
		})
		return effects() - before, err
	}
	refs := make([]sourceledger.PathRef, len(paths))
	for i, path := range paths {
		refs[i] = sourceledger.PathRef{RootID: roots[0].ID, Path: path}
	}
	_, err := f.ledger.Inventory.ObservePaths(t.Context(), f.project.ID, roots, refs)
	return effects() - before, err
}

func (f *movedDocuments) fileHeadAtOrBelow(t *testing.T, root int, path string) bool {
	t.Helper()
	var found bool
	testutil.FailErr(t, "look for source heads at "+path, f.database.QueryRowContext(t.Context(),
		`SELECT EXISTS(SELECT 1 FROM source_branch_heads WHERE project_id=?1 AND branch_id='' AND root_id=?2 AND state!='absent' AND (path=?3 OR substr(path,1,length(?3)+1)=?3||'/'))`,
		f.project.ID, f.project.Roots[root].ID, path).Scan(&found))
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
	base := newMovedDocuments(t)
	for mover, move := range movers {
		for entry, e := range entries {
			t.Run(mover+"/"+entry, func(t *testing.T) {
				f := base.withFreshProject(t)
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
	agentRefusal := func(t *testing.T, err error, waiting string) bool {
		t.Helper()
		if err == nil {
			return true
		}
		if reject := toolrejection.AsToolReject(err); reject == nil || reject.Code != policycode.MoveUnsavedText || reject.Data["path"] != waiting {
			t.Fatalf("the agent is refused with %v, want a code that names %s", err, waiting)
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
		// recorded is set when the mover only writes the record, without an event.
		recorded bool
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
		"agent": {at: "a.txt", to: "b.txt", move: func(t *testing.T, f *movedDocuments, waiting string) bool {
			return agentRefusal(t, f.agentMoves(t, 0, "a.txt", 0, "b.txt"), waiting)
		}},
		"agent to the other folder": {at: "a.txt", to: "b.txt", root: 1, move: func(t *testing.T, f *movedDocuments, waiting string) bool {
			moved := agentRefusal(t, f.agentMoves(t, 0, "a.txt", 1, "b.txt"), waiting)
			if _, err := os.Lstat(f.abs(1, "b.txt")); !moved && !os.IsNotExist(err) {
				t.Fatalf("the refused move left a copy: %v", err)
			}
			return moved
		}},
		"program": {at: "a.txt", to: "b.txt", outside: true, move: func(t *testing.T, f *movedDocuments, _ string) bool {
			f.programMoves(t, 0, "a.txt", 0, "b.txt", os.Rename)
			return true
		}},
		"worker landing": {at: "a.txt", to: "b.txt", outside: true, recorded: true, move: func(t *testing.T, f *movedDocuments, _ string) bool {
			f.workerLands(t, "a.txt", "b.txt", false)
			return true
		}},
		"worker landing, creation first": {at: "a.txt", to: "b.txt", outside: true, recorded: true, move: func(t *testing.T, f *movedDocuments, _ string) bool {
			f.workerLands(t, "a.txt", "b.txt", true)
			return true
		}},
	}
	base := newMovedDocuments(t)
	for mover, m := range movers {
		t.Run(mover, func(t *testing.T) {
			f := base.withFreshProject(t)
			f.seed(t, 0, "a.txt", "saved a\n")
			moving := f.typed(t, 0, "a.txt", "saved a\n\ntyped a\n")
			if m.prepare != nil {
				m.prepare(t, f)
			}
			f.seed(t, m.root, m.to, "saved b\n")
			waiting := f.typed(t, m.root, m.to, "saved b\n\ntyped b\n")
			testutil.FailErr(t, "remove the target file", os.Remove(f.abs(m.root, m.to)))

			events := &moveEvents{}
			t.Cleanup(sourcefeed.Bind(events))
			if m.move(t, f, m.to) != m.outside {
				t.Fatal("only a program or a worker may move a file onto unsaved text")
			}
			if got := f.current(t, moving.ID); got.Draft != "saved a\n\ntyped a\n" || got.Path != m.at || got.Absent != m.outside {
				t.Fatalf("the moving document is at %s with %q, absent %v", got.Path, got.Draft, got.Absent)
			}
			got := f.current(t, waiting.ID)
			// The waiting document takes in the file that a program or a worker brings.
			if !strings.HasSuffix(got.Draft, "\n\ntyped b\n") || got.Path != m.to {
				t.Fatalf("the waiting document is at %s with %q", got.Path, got.Draft)
			}
			if m.outside {
				if !m.recorded {
					events.requireStaying(t, m.at)
				}
				return
			}
			_, err := f.editors.Discard(t.Context(), waiting.ID, f.project.ID, editordoc.DocumentCommand{ClientID: "window", OperationID: uuid.NewString(), ExpectedRevision: got.Revision})
			testutil.FailErr(t, "discard the waiting text", err)
			if !m.move(t, f, m.to) {
				t.Fatal("the move is still refused after the text was discarded")
			}
			events.requireStaying(t)
			if got := f.current(t, moving.ID); got.RootID != f.project.Roots[m.root].ID || got.Path != m.to || got.Draft != "saved a\n\ntyped a\n" || got.Absent {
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
			// Another file at the old path must not become the waiting document.
			f.seed(t, 0, "a.txt", "another file\n")
			for _, path := range []string{"a.txt", "b.txt"} {
				_, err := f.editors.Open(t.Context(), f.project, path, f.project.Roots[0].ID, "", "window", nil)
				var unfinished *projectsource.UnfinishedOperationError
				if !errors.As(err, &unfinished) || unfinished.Path != path {
					t.Fatalf("%s opened during an unsettled move: %v", path, err)
				}
			}

			_, err = f.database.ExecContext(t.Context(), `DROP TRIGGER interrupt_move`)
			testutil.FailErr(t, "end the interruption", err)
			// Opening either path finishes the move first, as the next start would.
			another, err := f.editors.Open(t.Context(), f.project, "a.txt", f.project.Roots[0].ID, "", "window", nil)
			testutil.FailErr(t, "open the old path", err)
			if another.ID == document.ID || another.Draft != "another file\n" {
				t.Fatalf("the old path opened document %s with %q", another.ID, another.Draft)
			}
			got = f.current(t, document.ID)
			if got.Path != "b.txt" || got.Draft != "unsaved\n" {
				t.Fatalf("after recovery the document is at %s with %q", got.Path, got.Draft)
			}
			_, err = f.editors.Save(t.Context(), f.project, got.ID, "window", uuid.NewString(), "", 0, got.Revision)
			testutil.FailErr(t, "save after recovery", err)
		})
	}
}

// While a move of one file is unsettled, a folder above it does not move
// either, and the refusal names the file.
func TestAnUnsettledMoveKeepsTheFoldersAboveItInPlace(t *testing.T) {
	f := newMovedDocuments(t)
	f.seed(t, 0, "src/a.txt", "saved\n")
	document := f.typed(t, 0, "src/a.txt", "unsaved\n")
	_, err := f.database.ExecContext(t.Context(), `CREATE TRIGGER interrupt_move BEFORE UPDATE OF path ON editor_documents BEGIN SELECT RAISE(ABORT,'interrupted'); END`)
	testutil.FailErr(t, "interrupt the record", err)
	f.tryPersonRename(t, "src/a.txt", "src/b.txt")

	w := f.tryPersonRename(t, "src", "lib")
	var refused wire.ErrorResponse
	testutil.FailErr(t, "decode the refusal", json.Unmarshal(w.Body.Bytes(), &refused))
	if held, _ := refused.Details["path"].(string); refused.Code != wire.ApiErrorCodeSourcePathBusy || filepath.Dir(held) != "src" {
		t.Fatalf("the folder's rename answers %d %+v", w.Code, refused)
	}
	if reject := toolrejection.AsToolReject(f.agentMoves(t, 0, "src", 0, "lib")); reject == nil || reject.Code != policycode.SourceOperationUnfinished {
		t.Fatalf("the agent is refused with %v", reject)
	}

	_, err = f.database.ExecContext(t.Context(), `DROP TRIGGER interrupt_move`)
	testutil.FailErr(t, "end the interruption", err)
	f.personRenames(t, "src", "lib")
	if got := f.current(t, document.ID); got.Path != "lib/b.txt" || got.Draft != "unsaved\n" || got.Absent {
		t.Fatalf("the document is at %s with %q, absent %v", got.Path, got.Draft, got.Absent)
	}
}

// A program can do several things to files in one observed step.
func TestDocumentsFollowWhatAProgramDoesInOneStep(t *testing.T) {
	const aside = "aside.tmp"
	rename := func(from, to string) func(*movedDocuments) error {
		return func(f *movedDocuments) error { return os.Rename(f.abs(0, from), f.abs(0, to)) }
	}
	write := func(path, text string) func(*movedDocuments) error {
		return func(f *movedDocuments) error { return os.WriteFile(f.abs(0, path), []byte(text), 0o644) }
	}
	remove := func(path string) func(*movedDocuments) error {
		return func(f *movedDocuments) error { return os.Remove(f.abs(0, path)) }
	}
	away := filepath.Join(t.TempDir(), "away")
	leave := func(f *movedDocuments) error { return os.Rename(f.abs(0, "a.txt"), away) }
	comeBack := func(f *movedDocuments) error { return os.Rename(away, f.abs(0, "c.txt")) }
	programs := map[string]struct {
		steps []func(*movedDocuments) error
		// a and b are where the documents of a.txt and b.txt belong afterwards.
		a, b string
	}{
		"trade places":              {[]func(*movedDocuments) error{rename("a.txt", aside), rename("b.txt", "a.txt"), rename(aside, "b.txt")}, "b.txt", "a.txt"},
		"move up a chain":           {[]func(*movedDocuments) error{rename("b.txt", "c.txt"), rename("a.txt", "b.txt")}, "b.txt", "c.txt"},
		"save through another file": {[]func(*movedDocuments) error{write(aside, "saved elsewhere\n"), rename(aside, "a.txt")}, "a.txt", "b.txt"},
		"save and keep a backup": {[]func(*movedDocuments) error{
			rename("a.txt", "a.txt~"), write(aside, "saved elsewhere\n"), rename(aside, "a.txt"),
		}, "a.txt", "b.txt"},
		"save and drop the backup": {[]func(*movedDocuments) error{
			rename("a.txt", "a.txt~"), write(aside, "saved elsewhere\n"), rename(aside, "a.txt"), remove("a.txt~"),
		}, "a.txt", "b.txt"},
		"bring a file back while another takes its place": {[]func(*movedDocuments) error{comeBack, rename("b.txt", "a.txt")}, "c.txt", "a.txt"},
	}
	// before runs in a look of its own.
	before := map[string]func(*movedDocuments) error{"bring a file back while another takes its place": leave}
	base := newMovedDocuments(t)
	for name, program := range programs {
		for _, inventory := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, whole inventory %v", name, inventory), func(t *testing.T) {
				f := base.withFreshProject(t)
				f.seed(t, 0, "a.txt", "saved a\n")
				f.seed(t, 0, "b.txt", "saved b, longer\n")
				a, b := f.typed(t, 0, "a.txt", "unsaved a\n"), f.typed(t, 0, "b.txt", "unsaved b\n")
				// The first look only marks where observation starts.
				_, err := f.observe(t, true)
				testutil.FailErr(t, "start observing", err)
				if leaves := before[name]; leaves != nil {
					testutil.FailErr(t, "leave the folder", leaves(f))
					_, err := f.observe(t, inventory, "a.txt")
					testutil.FailErr(t, "see the file gone", err)
				}
				for i, step := range program.steps {
					testutil.FailErr(t, fmt.Sprintf("step %d", i), step(f))
				}
				observe := func() int {
					recorded, err := f.observe(t, inventory, "a.txt", "b.txt", "c.txt", "a.txt~", aside)
					testutil.FailErr(t, "observe the folder", err)
					return recorded
				}
				observe()
				for id, want := range map[string]string{a.ID: program.a, b.ID: program.b} {
					if got := f.current(t, id); got.Path != want || got.Absent || !strings.HasPrefix(got.Draft, "unsaved ") {
						t.Errorf("a document is at %s with %q, absent %v; want %s", got.Path, got.Draft, got.Absent, want)
					}
				}
				if again := observe(); again != 0 {
					t.Errorf("observing the same files again recorded %d changes", again)
				}
			})
		}
	}
}

// A document that unsaved text kept behind has lost its file. Looking at the
// folder again finds nothing new.
func TestADocumentLeftBehindIsNotMovedAgain(t *testing.T) {
	f := newMovedDocuments(t)
	f.seed(t, 0, "a.txt", "saved a\n")
	f.seed(t, 0, "b.txt", "saved b\n")
	left, waiting := f.typed(t, 0, "a.txt", "unsaved a\n"), f.typed(t, 0, "b.txt", "unsaved b\n")
	_, err := f.observe(t, true)
	testutil.FailErr(t, "start observing", err)
	testutil.FailErr(t, "remove the target file", os.Remove(f.abs(0, "b.txt")))
	testutil.FailErr(t, "move onto it", os.Rename(f.abs(0, "a.txt"), f.abs(0, "b.txt")))
	for round := range 3 {
		recorded, err := f.observe(t, true, "a.txt", "b.txt")
		testutil.FailErr(t, "observe the folder", err)
		if (recorded != 0) != (round == 0) {
			t.Fatalf("round %d recorded %d changes", round, recorded)
		}
		for id, want := range map[string]string{left.ID: "a.txt", waiting.ID: "b.txt"} {
			if got := f.current(t, id); got.Path != want || !strings.HasPrefix(got.Draft, "unsaved ") {
				t.Fatalf("round %d: a document is at %s with %q, want %s", round, got.Path, got.Draft, want)
			}
		}
	}
}

// A look at the folder can fall between the two renames of a program's save. The
// text then goes with the file it was typed in, which is now the backup, and
// the program's new file gets a document of its own.
func TestASaveSeenHalfwayKeepsTheTextWithItsFile(t *testing.T) {
	for _, inventory := range []bool{false, true} {
		t.Run(fmt.Sprintf("whole inventory %v", inventory), func(t *testing.T) { saveSeenHalfway(t, inventory) })
	}
}

func saveSeenHalfway(t *testing.T, inventory bool) {
	f := newMovedDocuments(t)
	f.seed(t, 0, "a.txt", "saved a\n")
	typed := f.typed(t, 0, "a.txt", "unsaved a\n")
	look := func() int {
		t.Helper()
		recorded, err := f.observe(t, inventory, "a.txt", "a.txt~")
		testutil.FailErr(t, "observe the folder", err)
		return recorded
	}
	look()
	testutil.FailErr(t, "set the file aside", os.Rename(f.abs(0, "a.txt"), f.abs(0, "a.txt~")))
	look()
	f.seed(t, 0, "a.txt", "saved elsewhere\n")
	look()
	if got := f.current(t, typed.ID); got.Path != "a.txt~" || got.Draft != "unsaved a\n" || got.Absent {
		t.Fatalf("the text is at %s with %q, absent %v", got.Path, got.Draft, got.Absent)
	}
	saved, err := f.editors.Open(t.Context(), f.project, "a.txt", f.project.Roots[0].ID, "", "window", nil)
	testutil.FailErr(t, "open the saved file", err)
	if saved.ID == typed.ID || saved.Draft != "saved elsewhere\n" {
		t.Fatalf("the new file opened document %s with %q", saved.ID, saved.Draft)
	}
	testutil.FailErr(t, "drop the backup", os.Remove(f.abs(0, "a.txt~")))
	look()
	if got := f.current(t, typed.ID); got.Path != "a.txt" || got.Draft != "unsaved a\n" || got.Absent {
		t.Fatalf("after the backup was dropped the text is at %s with %q, absent %v", got.Path, got.Draft, got.Absent)
	}
	if again := look(); again != 0 {
		t.Fatalf("observing the same files again recorded %d changes", again)
	}
}
