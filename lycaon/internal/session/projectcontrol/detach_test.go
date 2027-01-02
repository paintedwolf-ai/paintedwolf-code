package projectcontrol

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/google/uuid"

	"github.com/lycaon/lycaon/internal/bgprocess"
	"github.com/lycaon/lycaon/internal/captureprojection"
	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/projectremoval"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/secretmatch"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

type detachSessions struct {
	Sessions
	sessions []*api.Session
	reassign []string
}

func (s *detachSessions) List(context.Context) ([]*api.Session, error) { return s.sessions, nil }
func (s *detachSessions) Get(_ context.Context, id string) (*api.Session, error) {
	for _, sess := range s.sessions {
		if sess != nil && sess.ID == id {
			return sess, nil
		}
	}
	return nil, store.ErrSessionNotFound
}
func (s *detachSessions) ReassignSessionsWorkspaceRoot(_ context.Context, p, r, replacement string) error {
	s.reassign = []string{p, r, replacement}
	return nil
}
func (s *detachSessions) UpdateSession(_ context.Context, id string, fn func(*api.Session)) error {
	for _, sess := range s.sessions {
		if sess != nil && sess.ID == id {
			fn(sess)
		}
	}
	return nil
}

type detachActions struct {
	sessions      *detachSessions
	stopped, idle []string
	jobs          []string
	abortErr      error
	noticeErr     map[string]error
	notices       []savedNotice
}

func (a *detachActions) Abort(ctx context.Context, id, _ string) error {
	a.stopped = append(a.stopped, id)
	if a.abortErr != nil {
		return a.abortErr
	}
	for _, sess := range a.sessions.sessions {
		if sess != nil && sess.ID == id {
			sess.Status, sess.IdleDisposition = api.SessionStatusIdle, api.SessionIdleDispositionUserStopped
		}
	}
	return nil
}
func (a *detachActions) PublishIdle(_ context.Context, id string) {
	a.idle = append(a.idle, id)
}

type savedNotice struct {
	chat, message string
	id            anchor.ID
	// items counts the workers and changes, or the folder changes, that it names.
	items int
}

func (a *detachActions) SaveNotice(_ context.Context, chat, message string, id anchor.ID, vars map[string]any) error {
	items := 0
	for _, list := range []string{"workers", "overlays", "changes"} {
		rows, _ := vars[list].([]map[string]any)
		items += len(rows)
	}
	a.notices = append(a.notices, savedNotice{chat, message, id, items})
	return a.noticeErr[chat]
}
func (a *detachActions) AbortWorkerJobs(_ context.Context, _ string, jobIDs []string, _ string) error {
	a.jobs = append(a.jobs, jobIDs...)
	return nil
}

type detachProjects struct{ p *project.Project }

func (p detachProjects) Get(context.Context, string) (*project.Project, error) { return p.p, nil }

func TestProjectDeleteStopsDependenciesAndRetargetsDetachedSessions(t *testing.T) {
	sessions := &detachSessions{sessions: []*api.Session{{ID: "busy", ProjectID: "project", WorkspaceRootID: "one", WorkspacePath: "cached", Status: api.SessionStatusBusy}, {ID: "idle", ProjectID: "project", Status: api.SessionStatusIdle}, {ID: "foreign", ProjectID: "foreign", WorkspacePath: "untouched", Status: api.SessionStatusBusy}, nil}}
	actions := &detachActions{sessions: sessions}
	s := New(sessions, actions, actions, nil, nil, nil, nil)
	s.SetProjects(detachProjects{&project.Project{ID: "project", Roots: []project.Root{{ID: "one", Path: t.TempDir(), IsPrimary: true}, {ID: "two", Path: t.TempDir()}}}})
	s.SetWorkerAbort(actions)
	deps, err := s.ProjectDependents(t.Context(), "project")
	if err != nil || len(deps.Sessions) != 1 || deps.Sessions[0].SessionID != "busy" {
		t.Fatalf("dependents=%+v err=%v", deps, err)
	}
	if !deps.HasAny() || len(deps.Details()["sessions"].([]map[string]any)) != 1 {
		t.Fatal("dependency details lost busy session")
	}
	if _, err = s.ForceCancelForProjectDelete(t.Context(), "project", deps, ForceCancelHooks{}); err != nil {
		t.Fatalf("s.ForceCancelForProjectDelete failed: %v", err)
	}
	if !reflect.DeepEqual(actions.stopped, []string{"busy"}) || !reflect.DeepEqual(actions.idle, actions.stopped) || len(actions.jobs) != 0 {
		t.Fatalf("actions=%+v", actions)
	}
	if got := sessions.sessions[0].IdleDisposition; got != api.SessionIdleDispositionTurnError {
		t.Fatalf("stopped session states %q", got)
	}
	s.ReassignSessionsAfterRootDetach(t.Context(), "project", "one", []projectroot.RootRef{{ID: "two", Path: t.TempDir(), IsPrimary: true}})
	if !reflect.DeepEqual(sessions.reassign, []string{"project", "one", "two"}) {
		t.Fatalf("retarget=%v", sessions.reassign)
	}
	s.InvalidateSessionWorkspacePaths(t.Context(), "project")
	if sessions.sessions[0].WorkspacePath != "" || sessions.sessions[2].WorkspacePath != "untouched" {
		t.Fatal("workspace invalidation crossed project")
	}
}

// Every kind of dependent keeps the folder and is named in the refusal.
func TestEveryKindOfDependentCountsEverywhere(t *testing.T) {
	kinds := reflect.TypeFor[RootDependents]()
	for i := range kinds.NumField() {
		field := kinds.Field(i)
		t.Run(field.Name, func(t *testing.T) {
			var deps RootDependents
			list := reflect.ValueOf(&deps).Elem().Field(i)
			list.Set(reflect.MakeSlice(field.Type, 1, 1))
			if !deps.HasAny() {
				t.Error("it does not count as a dependent")
			}
			if got := reflect.ValueOf(deps.Details()[field.Tag.Get("json")]); !got.IsValid() || got.Len() != 1 {
				t.Error("the refusal does not name it")
			}
		})
	}
}

// Every chat of the project hears once of the work that ended with a folder: the
// one it belongs to by name, the others that some did. Each hears of the folder
// too, also when no work ended.
func TestChatsHearWhatTheRemovalOfAFolderDid(t *testing.T) {
	sessions := &detachSessions{sessions: []*api.Session{
		{ID: "had work", ProjectID: "project", WorkspaceRootID: "two"}, {ID: "its worker", ProjectID: "project", ParentSessionID: "had work", RootSessionID: "had work"},
		{ID: "had none", ProjectID: "project", WorkspaceRootID: "two"}, {ID: "foreign", ProjectID: "foreign"},
	}}
	actions := &detachActions{sessions: sessions}
	s := New(sessions, actions, actions, nil, nil, nil, nil)
	s.SetNotices(actions)
	s.SetProjects(detachProjects{&project.Project{ID: "project", Roots: []project.Root{{ID: "two", Label: "web", Path: t.TempDir(), IsPrimary: true}}}})
	chats, err := s.ChatsToTell(t.Context(), "project", RootDependents{
		Workers:  []RootDependentWorker{{JobID: "a", SessionID: "had work"}, {JobID: "b", SessionID: "its worker"}},
		Overlays: []RootDependentOverlay{{JobID: "c", SessionID: "had work"}, {JobID: "d"}},
	})
	testutil.FailErr(t, "sort the ended work", err)
	owed := projectremoval.FollowUp{Label: "One", WorkEnded: true, Folders: []projectremoval.Folder{{ID: "one", Label: "One", Variable: "One", Primary: true}, {ID: "two", Label: "web", Variable: "web"}}}
	tell := func(operation string) []savedNotice {
		actions.notices = nil
		for _, chat := range chats {
			testutil.FailErr(t, "tell "+chat.ChatID, s.TellChatOfRemovedFolder(t.Context(), "project", operation, owed, chat))
		}
		return actions.notices
	}
	operation := uuid.NewString()
	first := tell(operation)
	if len(first) != 4 || first[0].chat != "had work" || first[0].items != 3 ||
		first[1].chat != "had work" || first[1].items == 0 || first[1].id != anchor.ProjectRootsChanged ||
		first[2].chat != "had none" || first[2].items != 0 || first[2].id != anchor.ProjectRootDetachCanceled ||
		first[3].chat != "had none" || first[3].items == 0 || first[3].id != anchor.ProjectRootsChanged {
		t.Fatalf("told = %+v", first)
	}
	ids := map[string]bool{}
	for _, notice := range first {
		ids[notice.message] = true
	}
	if len(ids) != len(first) {
		t.Fatalf("messages share an id: %+v", first)
	}
	if again := tell(operation); !reflect.DeepEqual(first, again) {
		t.Fatalf("a repetition says %+v; want the same messages as %+v", again, first)
	}
	owed.WorkEnded = false
	if quiet := tell(uuid.NewString()); len(quiet) != 2 || quiet[0].id != anchor.ProjectRootsChanged || quiet[1].id != anchor.ProjectRootsChanged {
		t.Fatalf("told without ended work = %+v; want only the folders, in each chat", quiet)
	}

	refused := errors.New("refused")
	actions.noticeErr = map[string]error{"had none": refused}
	if err := s.TellChatOfRemovedFolder(t.Context(), "project", operation, owed, projectremoval.ChatNotice{ChatID: "had none"}); !errors.Is(err, refused) {
		t.Fatalf("a chat that cannot be told = %v; want its error", err)
	}
	testutil.FailErr(t, "tell a deleted chat", s.TellChatOfRemovedFolder(t.Context(), "project", operation, owed, projectremoval.ChatNotice{ChatID: "gone"}))
}

// A chat reaches every folder of its project, also one that prepares its turn or
// records no folder, and a project without folders still has work.
func TestDependentsIncludeEveryWorkingChat(t *testing.T) {
	sessions := &detachSessions{sessions: []*api.Session{
		{ID: "no-folder", ProjectID: "project", Title: "First", Status: api.SessionStatusBusy},
		{ID: "preparing", ProjectID: "project", WorkspaceRootID: "one", Status: api.SessionStatusPreparing},
		{ID: "idle", ProjectID: "project", WorkspaceRootID: "one", Status: api.SessionStatusIdle},
	}}
	for name, roots := range map[string][]project.Root{
		"one folder":  {{ID: "one", Path: t.TempDir(), IsPrimary: true}},
		"two folders": {{ID: "one", Path: t.TempDir(), IsPrimary: true}, {ID: "two", Path: t.TempDir()}},
		"no folder":   nil,
	} {
		t.Run(name, func(t *testing.T) {
			s := New(sessions, nil, nil, nil, nil, nil, nil)
			s.SetProjects(detachProjects{&project.Project{ID: "project", Roots: roots}})
			s.SetWorkers(&removalWorld{tasks: []api.WorkerTask{
				{ID: "running", ParentSessionID: "no-folder", Status: api.WorkerStatusRunning},
				{ID: "change", ParentSessionID: "no-folder", Status: api.WorkerStatusComplete, MergeStatus: api.WorkerMergeStatusPending},
			}})
			deps, err := s.ProjectDependents(t.Context(), "project")
			testutil.FailErr(t, "list the work", err)
			if !reflect.DeepEqual(deps.SessionTitles(), []string{"First", "preparing"}) || len(deps.Workers) != 1 || len(deps.Overlays) != 1 {
				t.Errorf("dependents = %+v; want both working chats, the worker and the change", deps)
			}
			for _, root := range roots {
				bound, err := s.RootDependents(t.Context(), "project", root.ID)
				testutil.FailErr(t, "list the work of a folder", err)
				if len(bound.Sessions) != 2 {
					t.Errorf("chats of folder %s = %+v; want both", root.ID, bound.Sessions)
				}
			}
		})
	}
}

type quiescentAdmission struct{ complete bool }

func (a quiescentAdmission) RoundComplete(context.Context, string) bool { return a.complete }
func (a quiescentAdmission) MaybePromote(context.Context, string)       {}
func TestProjectPromotionWaitsForIdleCompletedRounds(t *testing.T) {
	for _, tc := range []struct {
		name     string
		status   api.SessionStatus
		complete bool
		want     project.PromotionWait
	}{
		{"busy", api.SessionStatusBusy, true, project.PromotionWaitChat},
		{"unfinished round", api.SessionStatusIdle, false, project.PromotionWaitChat},
		{"settled", api.SessionStatusIdle, true, project.PromotionWaitNone},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sessions := &detachSessions{sessions: []*api.Session{nil, {ID: "foreign", ProjectID: "foreign", Status: api.SessionStatusBusy}, {ID: "local", ProjectID: "project", Status: tc.status}}}
			s := New(sessions, nil, nil, quiescentAdmission{tc.complete}, nil, nil, nil)
			s.SetProjects(detachProjects{&project.Project{ID: "project", Roots: []project.Root{{ID: "root", Path: t.TempDir(), IsPrimary: true}}}})
			got, err := s.PromotionWaitsFor(t.Context(), "project")
			if err != nil || got != tc.want {
				t.Fatalf("promotion waits for %q err=%v", got, err)
			}
		})
	}
}

func TestRemovalNamesTheCommandsItStopsEvenWithoutAttachedFolders(t *testing.T) {
	ctx := t.Context()
	reg := bgprocess.NewRegistry(bgprocess.Config{}, bgprocess.Hooks{})
	reg.Output.SetCaptureProjector(captureprojection.New(&secretmatch.Matcher{}, nil))
	t.Cleanup(func() {
		testutil.FailErr(t, "close process registry", reg.Lifecycle.Close(context.Background()))
	})
	start := func(projectID, dir string) string {
		handle, err := reg.StartProgram(ctx, bgprocess.ProgramJobSpec{
			SessionID: projectID + "-chat", ProjectID: projectID, Cwd: dir, Folder: bgprocess.Folder{Dir: dir}, CommandLine: "watch",
			Run: func(ctx context.Context, _, _ io.Writer) (bgprocess.ProgramJobResult, error) {
				<-ctx.Done()
				return bgprocess.ProgramJobResult{ExitCode: 130}, ctx.Err()
			},
		})
		testutil.FailErr(t, "start background job", err)
		return handle
	}
	outer := t.TempDir()
	inner := filepath.Join(outer, "inside")
	testutil.FailErr(t, "create inner folder", os.Mkdir(inner, 0755))
	outside := t.TempDir()
	p := &project.Project{ID: "project", Roots: []project.Root{
		{ID: "outer", Path: outer, IsPrimary: true},
		{ID: "inner", Path: inner},
	}}
	s := New(&detachSessions{}, nil, nil, nil, nil, nil, nil)
	s.SetProjects(detachProjects{p})
	s.SetProcesses(reg)
	insideJob := start(p.ID, inner)
	outsideJob := start(p.ID, outside)
	foreign := start("another", outside)
	all, err := s.ProjectDependents(ctx, p.ID)
	testutil.FailErr(t, "inventory project", err)
	if len(all.BackgroundProcesses) != 2 || all.waitsFor() != project.PromotionWaitCommand {
		t.Errorf("project inventory = %+v, want its two commands and a wait for the attached one", all)
	}
	bound, err := s.RootDependents(ctx, p.ID, "outer")
	testutil.FailErr(t, "inventory folder", err)
	if len(bound.BackgroundProcesses) != 1 || bound.BackgroundProcesses[0].ProjectBackgroundProcess.ProcessID != insideJob || bound.BackgroundProcesses[0].ProjectBackgroundProcess.RootID != "inner" {
		t.Fatalf("outer folder inventory = %+v, want the job inside its nested root", bound)
	}
	_, err = s.ForceCancelForRootDetach(ctx, p.ID, "outer", bound, ForceCancelHooks{})
	testutil.FailErr(t, "end folder work", err)
	for len(p.Roots) > 0 {
		before := p.SourceRoots()
		removed := p.Roots[0]
		p.Roots = p.Roots[1:]
		if len(p.Roots) > 0 {
			p.Roots[0].IsPrimary = true
		}
		after := p.SourceRoots()
		s.ReassignSessionsAfterRootDetach(ctx, p.ID, removed.ID, after)
		s.QueueFolderRemoval(ctx, p.ID, before, after)
	}
	left, err := s.ProjectDependents(ctx, p.ID)
	testutil.FailErr(t, "inventory without folders", err)
	if len(left.BackgroundProcesses) != 1 || left.BackgroundProcesses[0].ProjectBackgroundProcess.ProcessID != outsideJob || left.waitsFor() != project.PromotionWaitNone {
		t.Errorf("without folders = %+v, want the outside job, which cannot hold a folder move", left)
	}
	_, err = s.ForceCancelForProjectDelete(ctx, p.ID, left, ForceCancelHooks{})
	testutil.FailErr(t, "end project work", err)
	running := reg.AllRunningBackgroundProcesses(ctx)
	if len(running) != 1 || running[0].Handle != foreign {
		t.Fatalf("still running = %+v, want only the other project's command", running)
	}
}
