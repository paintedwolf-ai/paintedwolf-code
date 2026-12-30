package projectcontrol

import (
	"context"
	"errors"
	"reflect"
	"testing"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/projectremoval"
	"github.com/lycaon/lycaon/internal/projectroot"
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
	sessions        *detachSessions
	stopped, idle   []string
	roots, projects []string
	noticeErr       map[string]error
	notices         []savedNotice
}

func (a *detachActions) Abort(_ context.Context, id, _ string) error {
	a.stopped = append(a.stopped, id)
	for _, sess := range a.sessions.sessions {
		if sess != nil && sess.ID == id {
			sess.Status = api.SessionStatusIdle
		}
	}
	return nil
}
func (a *detachActions) PublishIdle(_ context.Context, id string, _ api.SessionIdleDisposition) {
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
func (a *detachActions) AbortWorkersForRoot(_ context.Context, _, root string, _ []projectroot.RootRef, _ string) error {
	a.roots = append(a.roots, root)
	return nil
}

func (a *detachActions) AbortWorkersForProject(_ context.Context, project, _ string) error {
	a.projects = append(a.projects, project)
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
	if _, err = s.ForceCancelForProjectDelete(t.Context(), "project", deps, func([]string) error { return nil }); err != nil {
		t.Fatalf("s.ForceCancelForProjectDelete failed: %v", err)
	}
	if !reflect.DeepEqual(actions.stopped, []string{"busy"}) || !reflect.DeepEqual(actions.idle, actions.stopped) || !reflect.DeepEqual(actions.projects, []string{"project"}) {
		t.Fatalf("actions=%+v", actions)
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
// one it belongs to by name, the others that some did. One whose prompt does not
// show the folders hears of the folder too, also when no work ended.
func TestChatsHearWhatTheRemovalOfAFolderDid(t *testing.T) {
	sessions := &detachSessions{sessions: []*api.Session{
		{ID: "had work", ProjectID: "project", WorkspaceRootID: "two"}, {ID: "its worker", ProjectID: "project", ParentSessionID: "had work"},
		{ID: "had none", ProjectID: "project", WorkspaceRootID: "two"}, {ID: "foreign", ProjectID: "foreign"},
	}}
	actions := &detachActions{sessions: sessions}
	s := New(sessions, actions, actions, nil, nil, nil, nil)
	s.SetNotices(actions)
	s.SetProjects(detachProjects{&project.Project{ID: "project", Roots: []project.Root{{ID: "two", Label: "web", Path: t.TempDir(), IsPrimary: true}}}})
	s.SetFolderLists(func(_ context.Context, sess *api.Session) (bool, error) { return sess.ID == "had work", nil })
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
	if len(first) != 3 || first[0].chat != "had work" || first[0].items != 3 ||
		first[1].chat != "had none" || first[1].items != 0 || first[1].id != anchor.ProjectRootDetachCanceled ||
		first[2].chat != "had none" || first[2].items == 0 || first[2].id != anchor.ProjectRootsChanged {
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
	if quiet := tell(uuid.NewString()); len(quiet) != 1 || quiet[0].chat != "had none" || quiet[0].id != anchor.ProjectRootsChanged {
		t.Fatalf("told without ended work = %+v; want only the folders, where the prompt lacks them", quiet)
	}

	refused := errors.New("refused")
	actions.noticeErr = map[string]error{"had none": refused}
	if err := s.TellChatOfRemovedFolder(t.Context(), "project", operation, owed, projectremoval.ChatNotice{ChatID: "had none"}); !errors.Is(err, refused) {
		t.Fatalf("a chat that cannot be told = %v; want its error", err)
	}
	testutil.FailErr(t, "tell a deleted chat", s.TellChatOfRemovedFolder(t.Context(), "project", operation, owed, projectremoval.ChatNotice{ChatID: "gone"}))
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
