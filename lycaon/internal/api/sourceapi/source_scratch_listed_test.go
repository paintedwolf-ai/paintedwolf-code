//go:build darwin || linux

package sourceapi

import (
	"context"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/configdir"
	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/pagedview"
	"github.com/lycaon/lycaon/internal/project"
	scratchfs "github.com/lycaon/lycaon/internal/scratch"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/sourceledger"
	"github.com/lycaon/lycaon/internal/sourcetree"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	wire "github.com/lycaon/lycaon/pkg/api"
)

type scratchTree struct {
	server   *Handler
	sessions *store.Repositories
	ctx      context.Context
	project  *project.Project
	state    string
	person   string
}

func newScratchTree(t *testing.T) *scratchTree {
	t.Helper()
	state := fspath.CanonicalPath(t.TempDir())
	t.Setenv(configdir.EnvConfigDir, state)
	db := testdbfixture.Open(t, "store.db")
	sessions := store.NewSQL(db)
	folders := scratchfs.New(state)
	folders.BindNames(sessions.Sessions)
	server := newSourceHandlerFixture(t, func(deps *Deps) {
		deps.SessionStore, deps.ProjectRegistry = sessions, project.NewSQLRegistry(db)
		deps.ScratchFolders = folders
		deps.SourceLedger = sourceledger.New(db, t.TempDir(), sourceledger.Timing{})
	})
	return &scratchTree{server: server, sessions: sessions, state: state,
		project: sourceViewFixtureProject(t, server), ctx: testdbseed.OwnerCaller(t, t.Context(), db)}
}

func (f *scratchTree) chat(t *testing.T) *wire.Session {
	t.Helper()
	chat, err := f.sessions.Sessions.Create(f.ctx, wire.CreateSessionRequest{Posture: wire.SessionPostureBuild}, f.project.ID)
	testutil.FailErr(t, "create chat", err)
	f.person = chat.OwnerPersonID
	return chat
}

// write puts a file in the session's scratch without recording it.
func (f *scratchTree) write(t *testing.T, sessionID, rel, text string) string {
	t.Helper()
	name, found, err := f.sessions.Sessions.NameFor(f.ctx, sessionID)
	testutil.FailErr(t, "find scratch name", err)
	if !found {
		t.Fatal("session has no scratch name")
	}
	file := filepath.Join(enginepaths.SessionScratchUnder(f.state, name), rel)
	testutil.FailErr(t, "make scratch folder", os.MkdirAll(filepath.Dir(file), 0o700))
	testutil.FailErr(t, "write scratch file", os.WriteFile(file, []byte(text), 0o600))
	return file
}

func (f *scratchTree) open(t *testing.T, chatID string) *wire.SourceTreeView {
	t.Helper()
	view := readSourceViewResponse(t, callSourceViewHandlerAs(t, f.ctx, f.server.Views.HandleCreateSourceView, f.project.ID, "", wire.SourceTreeViewCreate{
		Kind: "tree", ClientID: "window:main", OperationID: uuid.NewString(), WorkspaceID: f.project.WorkspaceID(),
		Intent: wire.SourceTreeIntent{ChatID: chatID, IncludeWorkers: true},
	}), http.StatusCreated).Tree
	testutil.WaitFor(t, "source view ready", func() bool {
		view = readSourceViewResponse(t, callSourceViewHandlerAs(t, f.ctx, f.server.Views.HandleGetSourceView, f.project.ID, view.ID, nil), http.StatusOK).Tree
		return view.State == wire.SourceViewStateReady
	})
	return view
}

// refresh re-reads the selected chat the way Den does after a source event.
func (f *scratchTree) refresh(t *testing.T, view *wire.SourceTreeView, chatID string) *wire.SourceTreeView {
	t.Helper()
	return readSourceViewResponse(t, callSourceViewHandlerAs(t, f.ctx, f.server.Trees.HandleApplySourceViewIntent, f.project.ID, view.ID, wire.SourceTreeViewUpdate{
		Kind: "tree", OperationID: uuid.NewString(), ExpectedIntentRevision: view.IntentRevision,
		Command: wire.SourceTreeCommand{SelectChat: &wire.SourceTreeSelectChat{Kind: "select_chat", ChatID: chatID}},
	}), http.StatusOK).Tree
}

// rows opens the addresses and returns the tree once it shows every wanted name.
func (f *scratchTree) rows(t *testing.T, viewID string, open []sourcetree.Address, want ...string) []sourcetree.Row {
	t.Helper()
	scope := pagedview.Scope{Person: f.person, Project: f.project.ID}
	view, release, err := f.server.Views.sourceViewRegistry().registry.Acquire(scope, viewID)
	testutil.FailErr(t, "hold source view", err)
	defer release()
	changes := make([]sourcetree.IntentEntry, 0, len(open))
	for _, address := range open {
		changes = append(changes, sourcetree.IntentEntry{Address: address, Disclosure: sourcetree.Disclosure{Open: true}})
	}
	testutil.FailErr(t, "open folders", view.navigation.tree.Disclose(f.ctx, nil, changes...))
	var rows []sourcetree.Row
	testutil.WaitFor(t, "folders listed", func() bool {
		shown, err := view.navigation.tree.Capture(f.ctx)
		if err != nil {
			return false
		}
		defer shown.Close()
		frame, err := shown.Frame(f.ctx, sourcetree.FrameRequest{Limit: pagedview.MaxRows})
		testutil.FailErr(t, "read tree frame", err)
		rows = frame.Rows
		return !slices.ContainsFunc(want, func(name string) bool {
			return !slices.ContainsFunc(rows, func(row sourcetree.Row) bool { return row.Name == name })
		})
	})
	return rows
}

// A chat's scratch is listed because it exists, not because a change in it was recorded.
func TestScratchIsListedWhateverWasRecorded(t *testing.T) {
	cases := []struct {
		name    string
		prepare func(t *testing.T, f *scratchTree, chat *wire.Session)
		want    []string
	}{
		{"recorded", func(t *testing.T, f *scratchTree, chat *wire.Session) {
			file := f.write(t, chat.ID, "notes.md", "notes\n")
			readOpenedFile(t, callSourceViewHandlerAs(t, f.ctx, f.server.Workspace.HandleOpenOutsideFile, f.project.ID, "", wire.OpenOutsideFileRequest{SessionID: chat.ID, Path: file}))
		}, []string{"@scratch"}},
		{"not recorded", func(t *testing.T, f *scratchTree, chat *wire.Session) {
			f.write(t, chat.ID, "site/readme.md", "site\n")
		}, []string{"@scratch"}},
		{"only program temp", func(t *testing.T, f *scratchTree, chat *wire.Session) {
			f.write(t, chat.ID, enginepaths.ProgramTempDirName+"/a.o", "object\n")
		}, nil},
		{"another chat's", func(t *testing.T, f *scratchTree, _ *wire.Session) {
			f.write(t, f.chat(t).ID, "secret.txt", "secret\n")
		}, nil},
		{"hidden", func(t *testing.T, f *scratchTree, chat *wire.Session) {
			f.write(t, chat.ID, "notes.md", "notes\n")
			hidden := true
			location := f.open(t, chat.ID).OutsideLocations[0]
			if got := callChatLocation(t, f.ctx, http.MethodPatch, f.server.Workspace.HandleUpdateSourceChatLocation, f.project.ID, location.ID, wire.UpdateSourceChatLocationRequest{Hidden: &hidden}); got.Code != http.StatusOK {
				t.Fatalf("hide scratch: %d %s", got.Code, got.Body.String())
			}
		}, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newScratchTree(t)
			chat := f.chat(t)
			tc.prepare(t, f, chat)
			var labels []string
			for _, location := range f.open(t, chat.ID).OutsideLocations {
				labels = append(labels, location.Label)
			}
			if !slices.Equal(labels, tc.want) {
				t.Fatalf("outside locations = %v, want %v", labels, tc.want)
			}
		})
	}
}

func TestUnrecordedScratchAppearsInAnOpenTreeAndOpens(t *testing.T) {
	f := newScratchTree(t)
	chat := f.chat(t)
	view := f.open(t, chat.ID)
	if len(view.OutsideLocations) != 0 {
		t.Fatalf("locations before any file = %+v", view.OutsideLocations)
	}
	f.write(t, chat.ID, "site/readme.md", "site\n")
	f.write(t, chat.ID, enginepaths.ProgramTempDirName+"/a.o", "object\n")
	view = f.refresh(t, view, chat.ID)
	if len(view.OutsideLocations) != 1 || !view.OutsideLocations[0].Available {
		t.Fatalf("locations after a file = %+v", view.OutsideLocations)
	}
	id := view.OutsideLocations[0].ID
	rows := f.rows(t, view.ID, []sourcetree.Address{{Root: id, Path: "."}}, "site")
	for _, row := range rows {
		if row.Name == "readme.md" || row.Name == enginepaths.ProgramTempDirName {
			t.Fatalf("tree listed %q without it being opened: %+v", row.Name, rows)
		}
	}
	f.rows(t, view.ID, []sourcetree.Address{{Root: id, Path: "site"}}, "readme.md")
	readOpenedFile(t, callChatLocation(t, f.ctx, http.MethodPost, f.server.Workspace.HandleOpenChatLocationFile, f.project.ID, id, wire.OpenChatLocationFileRequest{Path: "site/readme.md"}))
	if again := f.refresh(t, view, chat.ID); len(again.OutsideLocations) != 1 || again.OutsideLocations[0].ID != id {
		t.Fatalf("reading again changed the location: %+v", again.OutsideLocations)
	}
}
