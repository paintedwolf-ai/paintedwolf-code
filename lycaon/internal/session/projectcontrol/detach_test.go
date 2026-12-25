package projectcontrol

import (
	"context"
	"reflect"
	"testing"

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
	sessions             *detachSessions
	stopped, idle, kicks []string
	roots, projects      []string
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
func (a *detachActions) Emit(_ context.Context, id string, _ anchor.ID, _ anchor.Envelope) {
	a.kicks = append(a.kicks, id)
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
	s.SetAnchors(actions)
	deps, err := s.ProjectDependents(t.Context(), "project")
	if err != nil || len(deps.Sessions) != 1 || deps.Sessions[0].SessionID != "busy" {
		t.Fatalf("dependents=%+v err=%v", deps, err)
	}
	if !deps.HasAny() || len(deps.Details()["sessions"].([]map[string]any)) != 1 {
		t.Fatal("dependency details lost busy session")
	}
	if _, err = s.ForceCancelForProjectDelete(t.Context(), "project", deps); err != nil {
		t.Fatalf("s.ForceCancelForProjectDelete failed: %v", err)
	}
	if !reflect.DeepEqual(actions.stopped, []string{"busy"}) || !reflect.DeepEqual(actions.idle, actions.stopped) || !reflect.DeepEqual(actions.projects, []string{"project"}) {
		t.Fatalf("actions=%+v", actions)
	}
	testutil.FailErr(t, "report only a stopped turn", s.EnqueueRootDetachCanceledKick(t.Context(), "project", "one", "One", deps))
	if len(actions.kicks) != 0 {
		t.Fatalf("a stopped turn alone told %v", actions.kicks)
	}
	deps.Workers = []RootDependentWorker{{JobID: "worker", SessionID: "busy"}}
	testutil.FailErr(t, "report the ended work", s.EnqueueRootDetachCanceledKick(t.Context(), "project", "one", "One", deps))
	if !reflect.DeepEqual(actions.kicks, []string{"busy", "idle"}) {
		t.Fatalf("kicks=%v", actions.kicks)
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

// Every kind of dependent keeps the folder, is named in the refusal and survives the
// merge over the roots.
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
			if got := reflect.ValueOf(RootDependents{}.merge(deps)).Field(i).Len(); got != 1 {
				t.Error("it is lost between two roots")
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
