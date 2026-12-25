package projectcontrol

import (
	"context"
	"errors"
	"reflect"
	"testing"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

type detachSessions struct {
	Sessions
	sessions []*api.Session
	reassign []string
}

func (s *detachSessions) List(context.Context) ([]*api.Session, error) { return s.sessions, nil }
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
	chat, message    string
	workers, changes int
}

func (a *detachActions) SaveNotice(_ context.Context, chat, message string, _ anchor.ID, vars map[string]any) error {
	a.notices = append(a.notices, savedNotice{chat, message, len(vars["workers"].([]map[string]any)), len(vars["overlays"].([]map[string]any))})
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

// Every chat of the project hears once of the work that ended with a folder:
// the one it belongs to by name, the others that some did. A chat that cannot
// be told keeps none of the others from it.
func TestChatsHearOfTheWorkThatEndedWithAFolder(t *testing.T) {
	sessions := &detachSessions{sessions: []*api.Session{
		{ID: "had work", ProjectID: "project"}, {ID: "its worker", ProjectID: "project", ParentSessionID: "had work"},
		{ID: "had none", ProjectID: "project"}, {ID: "foreign", ProjectID: "foreign"},
	}}
	actions := &detachActions{sessions: sessions}
	s := New(sessions, actions, actions, nil, nil, nil, nil)
	s.SetNotices(actions)
	none, err := s.NoticesOfEndedWork(t.Context(), "project", RootDependents{Sessions: []RootDependentSession{{SessionID: "had work"}}})
	if err != nil || len(none) != 0 {
		t.Fatalf("a stopped turn alone tells %+v, %v", none, err)
	}
	chats, err := s.NoticesOfEndedWork(t.Context(), "project", RootDependents{
		Workers:  []RootDependentWorker{{JobID: "a", SessionID: "had work"}, {JobID: "b", SessionID: "its worker"}},
		Overlays: []RootDependentOverlay{{JobID: "c", SessionID: "had work"}, {JobID: "d"}},
	})
	testutil.FailErr(t, "sort the ended work", err)
	operation := uuid.NewString()
	refused := errors.New("refused")
	actions.noticeErr = map[string]error{"had work": refused}
	if err := s.TellChatsOfRemovedFolder(t.Context(), operation, "One", chats); !errors.Is(err, refused) {
		t.Fatalf("a chat that cannot be told = %v; want its error", err)
	}
	first := actions.notices
	actions.notices, actions.noticeErr = nil, nil
	testutil.FailErr(t, "tell the chats again", s.TellChatsOfRemovedFolder(t.Context(), operation, "One", chats))
	if len(first) != 2 || first[0].chat != "had work" || first[0].workers != 2 || first[0].changes != 1 ||
		first[1].chat != "had none" || first[1].workers+first[1].changes != 0 || first[0].message == first[1].message {
		t.Fatalf("told = %+v", first)
	}
	if !reflect.DeepEqual(first, actions.notices) {
		t.Fatalf("a repetition says %+v; want the same messages as %+v", actions.notices, first)
	}
}

type quiescentAdmission struct{ complete bool }

func (a quiescentAdmission) RoundComplete(context.Context, string) bool { return a.complete }
func (a quiescentAdmission) MaybePromote(context.Context, string)       {}
func TestProjectPromotionWaitsForIdleCompletedRounds(t *testing.T) {
	for _, tc := range []struct {
		name           string
		status         api.SessionStatus
		complete, want bool
	}{
		{"busy", api.SessionStatusBusy, true, false}, {"unfinished round", api.SessionStatusIdle, false, false}, {"settled", api.SessionStatusIdle, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sessions := &detachSessions{sessions: []*api.Session{nil, {ID: "foreign", ProjectID: "foreign", Status: api.SessionStatusBusy}, {ID: "local", ProjectID: "project", Status: tc.status}}}
			s := New(sessions, nil, nil, quiescentAdmission{tc.complete}, nil, nil, nil)
			s.SetProjects(detachProjects{&project.Project{ID: "project", Roots: []project.Root{{ID: "root", Path: t.TempDir(), IsPrimary: true}}}})
			got, err := s.ProjectPromoteQuiescent(t.Context(), "project")
			if err != nil || got != tc.want {
				t.Fatalf("promotion readiness=%v err=%v", got, err)
			}
		})
	}
}
