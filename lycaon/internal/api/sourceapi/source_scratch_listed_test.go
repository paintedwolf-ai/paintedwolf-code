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
	"github.com/lycaon/lycaon/internal/branchgen"
	"github.com/lycaon/lycaon/internal/configdir"
	"github.com/lycaon/lycaon/internal/db"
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
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/internal/worker/workertest"
	"github.com/lycaon/lycaon/internal/workeridentity"
	"github.com/lycaon/lycaon/internal/workerworkspace"
	"github.com/lycaon/lycaon/internal/workspace"
	wire "github.com/lycaon/lycaon/pkg/api"
)

type scratchTree struct {
	server   *Handler
	sessions *store.Repositories
	ctx      context.Context
	project  *project.Project
	state    string
	person   string
	database db.Handle
	queue    *worker.SQLQueue
}

func newScratchTree(t *testing.T) *scratchTree {
	t.Helper()
	state := fspath.CanonicalPath(t.TempDir())
	t.Setenv(configdir.EnvConfigDir, state)
	database := testdbfixture.Open(t, "store.db")
	sessions := store.NewSQL(database)
	services := worker.NewSQLServices(database, 1)
	folders := scratchfs.New(state)
	folders.BindNames(sessions.Sessions)
	server := newSourceHandlerFixture(t, func(deps *Deps) {
		deps.SessionStore, deps.ProjectRegistry = sessions, project.NewSQLRegistry(database)
		deps.Tasks, deps.Branches = services.Tasks, services.Queue.Branches
		deps.ScratchFolders = folders
		deps.SourceLedger = sourceledger.New(database, t.TempDir(), sourceledger.Timing{})
	})
	server.Workspace.WorkerWorkspaces = workerworkspace.New(workerworkspace.Dependencies{
		DataDir: db.DataDir(database), Database: database, Sessions: sessions.Sessions, Tasks: services.Tasks, Branches: services.Queue.Branches,
		Projects: server.Workspace.ProjectRegistry, Incarnations: branchgen.New(),
	})
	return &scratchTree{server: server, sessions: sessions, state: state, database: database, queue: services.Queue,
		project: sourceViewFixtureProject(t, server), ctx: testdbseed.OwnerCaller(t, t.Context(), database)}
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

// Cleanup removes an idle chat's scratch, and the next use makes it again.
func TestScratchMadeAgainOpens(t *testing.T) {
	f := newScratchTree(t)
	chat := f.chat(t)
	file := f.write(t, chat.ID, "notes.md", "old\n")
	view := f.open(t, chat.ID)
	if len(view.OutsideLocations) != 1 {
		t.Fatalf("locations = %+v", view.OutsideLocations)
	}
	kept := filepath.Dir(file) + "-kept" // Keeps its identity from being used again.
	testutil.FailErr(t, "replace scratch folder", os.Rename(filepath.Dir(file), kept))
	f.write(t, chat.ID, "notes.md", "new\n")
	view = f.refresh(t, view, chat.ID)
	if len(view.OutsideLocations) != 1 || !view.OutsideLocations[0].Available {
		t.Fatalf("locations after the folder was made again = %+v", view.OutsideLocations)
	}
	readOpenedFile(t, callChatLocation(t, f.ctx, http.MethodPost, f.server.Workspace.HandleOpenChatLocationFile, f.project.ID, view.OutsideLocations[0].ID, wire.OpenChatLocationFileRequest{Path: "notes.md"}))
}

// worker starts a worker below parent and returns its job and session.
func (f *scratchTree) worker(t *testing.T, parent *wire.Session, mode wire.TaskScopeMode) (string, *wire.Session) {
	t.Helper()
	jobID, err := f.queue.EnqueueWithProjectID(f.ctx, f.project.ID, wire.WorkerTask{
		AgentType: "implementer", Prompt: "work", Brief: "work", ProjectID: f.project.ID, ParentSessionID: parent.ID,
		WorkspacePath: f.project.Roots[0].Path, Scope: &wire.TaskScope{Mode: mode, Paths: []string{"."}},
	})
	testutil.FailErr(t, "start worker", err)
	session, err := f.sessions.Sessions.CreateChild(f.ctx, parent, wire.SpawnChildRequest{AgentType: "implementer", WorkerJobID: jobID})
	testutil.FailErr(t, "create worker session", err)
	testutil.FailErr(t, "bind worker session", f.queue.SetChildSessionID(f.ctx, jobID, session.ID))
	return jobID, session
}

// projectCopy gives a worker its own copy of the project with one file in it.
func (f *scratchTree) projectCopy(t *testing.T, jobID string) string {
	t.Helper()
	root, branch := f.project.Roots[0], workertest.NewBranch(t, f.database)
	testutil.FailErr(t, "describe project copy", workspace.WriteJobMeta(enginepaths.MetaDirForBranchRoot(branch), workspace.JobMeta{
		Roots:            []workspace.JobMetaRoot{{ID: root.ID, Label: root.Label, Path: root.Path, IsPrimary: true}},
		SnapshotComplete: true,
	}))
	testutil.FailErr(t, "write project file", os.WriteFile(filepath.Join(branch, "main.go"), []byte("package main\n"), 0o600))
	workertest.BindBranch(t, f.database, jobID, branch)
	return branch
}

// A worker's scratch is in that worker's row, never in the outside section,
// whatever the worker may write and whether or not it still runs.
func TestWorkerScratchIsInTheWorkersRow(t *testing.T) {
	cases := []struct {
		name    string
		prepare func(t *testing.T, f *scratchTree, chat *wire.Session) (string, *wire.Session)
		state   wire.WorkerWorkspaceState
		scratch bool
	}{
		{"writes the project", func(t *testing.T, f *scratchTree, chat *wire.Session) (string, *wire.Session) {
			job, session := f.worker(t, chat, wire.TaskScopeModeWrite)
			f.projectCopy(t, job)
			f.write(t, session.ID, "notes.md", "notes\n")
			return job, session
		}, wire.WorkerWorkspaceStateReady, true},
		{"writes the project, no scratch", func(t *testing.T, f *scratchTree, chat *wire.Session) (string, *wire.Session) {
			job, session := f.worker(t, chat, wire.TaskScopeModeWrite)
			f.projectCopy(t, job)
			return job, session
		}, wire.WorkerWorkspaceStateReady, false},
		{"project copy is gone", func(t *testing.T, f *scratchTree, chat *wire.Session) (string, *wire.Session) {
			job, session := f.worker(t, chat, wire.TaskScopeModeWrite)
			branch := f.projectCopy(t, job)
			testutil.FailErr(t, "finish worker", f.queue.Cancel(f.ctx, job, nil))
			testutil.FailErr(t, "remove project copy", os.RemoveAll(branch))
			f.write(t, session.ID, "notes.md", "notes\n")
			return job, session
		}, wire.WorkerWorkspaceStateNone, true},
		{"reads the project", func(t *testing.T, f *scratchTree, chat *wire.Session) (string, *wire.Session) {
			job, session := f.worker(t, chat, wire.TaskScopeModeRead)
			f.write(t, session.ID, "notes.md", "notes\n")
			return job, session
		}, wire.WorkerWorkspaceStateNone, true},
		{"finished", func(t *testing.T, f *scratchTree, chat *wire.Session) (string, *wire.Session) {
			job, session := f.worker(t, chat, wire.TaskScopeModeRead)
			f.write(t, session.ID, "notes.md", "notes\n")
			testutil.FailErr(t, "finish worker", f.queue.Cancel(f.ctx, job, nil))
			return job, session
		}, wire.WorkerWorkspaceStateNone, true},
		{"started by a worker", func(t *testing.T, f *scratchTree, chat *wire.Session) (string, *wire.Session) {
			_, parent := f.worker(t, chat, wire.TaskScopeModeRead)
			job, session := f.worker(t, parent, wire.TaskScopeModeRead)
			f.write(t, session.ID, "notes.md", "notes\n")
			return job, session
		}, wire.WorkerWorkspaceStateNone, true},
		{"only program temp", func(t *testing.T, f *scratchTree, chat *wire.Session) (string, *wire.Session) {
			job, session := f.worker(t, chat, wire.TaskScopeModeRead)
			f.write(t, session.ID, enginepaths.ProgramTempDirName+"/a.o", "object\n")
			return job, session
		}, "", false},
		{"another chat's", func(t *testing.T, f *scratchTree, _ *wire.Session) (string, *wire.Session) {
			job, session := f.worker(t, f.chat(t), wire.TaskScopeModeRead)
			f.write(t, session.ID, "notes.md", "notes\n")
			return job, session
		}, "", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newScratchTree(t)
			chat := f.chat(t)
			f.write(t, chat.ID, "lead.md", "lead\n")
			job, _ := tc.prepare(t, f, chat)
			view := f.open(t, chat.ID)
			var row wire.WorkerWorkspaceDescriptor
			for _, worker := range view.WorkerWorkspaces {
				if worker.WorkspaceKey == workeridentity.WorkspaceKey(f.project.ID, "", job) {
					row = worker
				}
			}
			if row.State != tc.state || (len(view.WorkerWorkspaces) == 1) != (tc.state != "") {
				t.Fatalf("worker rows = %+v, want state %q", view.WorkerWorkspaces, tc.state)
			}
			scratch := ""
			for _, location := range view.OutsideLocations {
				switch {
				case location.WorkspaceKey == "" && location.Label == "@scratch":
				case location.WorkspaceKey == row.WorkspaceKey && scratch == "":
					scratch = location.ID
				default:
					t.Fatalf("unexpected location %+v", location)
				}
			}
			if (scratch != "") != tc.scratch {
				t.Fatalf("scratch listed = %t, want %t: %+v", scratch != "", tc.scratch, view.OutsideLocations)
			}
			if !tc.scratch {
				return
			}
			rows := f.rows(t, view.ID, []sourcetree.Address{{WorkspaceKey: row.WorkspaceKey, Root: row.WorkspaceKey, Path: "."}, {Root: scratch, Path: "."}}, "notes.md")
			at := slices.IndexFunc(rows, func(r sourcetree.Row) bool { return r.Address.Root == row.WorkspaceKey })
			if at < 0 || rows[at+1].Address != (sourcetree.Address{Root: scratch, Path: "."}) || rows[at+1].Name != "@scratch" || rows[at+1].Depth != rows[at].Depth+1 {
				t.Fatalf("scratch is not the worker's first folder: %+v", rows)
			}
			readOpenedFile(t, callChatLocation(t, f.ctx, http.MethodPost, f.server.Workspace.HandleOpenChatLocationFile, f.project.ID, scratch, wire.OpenChatLocationFileRequest{Path: "notes.md"}))
		})
	}
}

func TestWorkersKeepTheirOwnFilesOfTheSameName(t *testing.T) {
	f := newScratchTree(t)
	chat := f.chat(t)
	view := f.open(t, chat.ID)
	want := map[string]string{}
	for range 2 {
		job, session := f.worker(t, chat, wire.TaskScopeModeRead)
		want[workeridentity.WorkspaceKey(f.project.ID, "", job)] = f.write(t, session.ID, "report.md", session.ID+"\n")
	}
	view = f.refresh(t, view, chat.ID)
	if len(view.WorkerWorkspaces) != 2 || len(view.OutsideLocations) != 2 {
		t.Fatalf("workers = %+v, locations = %+v", view.WorkerWorkspaces, view.OutsideLocations)
	}
	for _, worker := range view.WorkerWorkspaces {
		at := slices.IndexFunc(view.OutsideLocations, func(l wire.SourceChatLocation) bool { return l.WorkspaceKey == worker.WorkspaceKey })
		if at < 0 || filepath.Join(view.OutsideLocations[at].Path, "report.md") != want[worker.WorkspaceKey] {
			t.Fatalf("worker %+v has another worker's scratch: %+v", worker, view.OutsideLocations)
		}
	}
}
