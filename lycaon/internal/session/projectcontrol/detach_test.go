package projectcontrol

import (
	"context"
	"io"
	"reflect"
	"testing"

	"github.com/lycaon/lycaon/internal/bgprocess"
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
	stopped, idle, kicks []string
	roots                []string
}

func (a *detachActions) Abort(_ context.Context, id, _ string) error {
	a.stopped = append(a.stopped, id)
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

type detachProjects struct{ p *project.Project }

func (p detachProjects) Get(context.Context, string) (*project.Project, error) { return p.p, nil }

func TestProjectDeleteStopsDependenciesAndRetargetsDetachedSessions(t *testing.T) {
	sessions := &detachSessions{sessions: []*api.Session{{ID: "busy", ProjectID: "project", WorkspaceRootID: "one", WorkspacePath: "cached", Status: api.SessionStatusBusy}, {ID: "idle", ProjectID: "project", Status: api.SessionStatusIdle}, {ID: "foreign", ProjectID: "foreign", WorkspacePath: "untouched", Status: api.SessionStatusBusy}, nil}}
	actions := &detachActions{}
	s := New(sessions, nil, actions, actions, nil, nil, nil, nil)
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
	if err = s.ForceCancelForProjectDelete(t.Context(), "project", deps); err != nil {
		t.Fatalf("s.ForceCancelForProjectDelete failed: %v", err)
	}
	if !reflect.DeepEqual(actions.stopped, []string{"busy"}) || !reflect.DeepEqual(actions.idle, actions.stopped) || !reflect.DeepEqual(actions.roots, []string{"one", "two"}) || !reflect.DeepEqual(actions.kicks, []string{"busy", "idle"}) {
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

// A command that began before its folder moved still keeps the folder, and every
// way to remove the folder stops it.
func TestACommandOfAMovedFolderIsListedAndStopped(t *testing.T) {
	roots := []project.Root{{ID: "one", Path: t.TempDir(), IsPrimary: true}, {ID: "two", Path: t.TempDir()}}
	rest := (&project.Project{Roots: roots[:1]}).SourceRoots()
	for name, remove := range map[string]func(*Service, RootDependents) error{
		"confirmed": func(s *Service, deps RootDependents) error {
			deps.BackgroundProcesses = nil
			return s.ForceCancelForRootDetach(t.Context(), "project", "two", deps, roots[1].Path)
		},
		"folders changed": func(s *Service, _ RootDependents) error {
			s.EnqueueRootsChangedKick(t.Context(), "project", (&project.Project{Roots: roots}).SourceRoots(), rest)
			return nil
		},
		"chats moved": func(s *Service, _ RootDependents) error {
			s.ReassignSessionsAfterRootDetach(t.Context(), "project", "two", rest)
			return nil
		},
	} {
		t.Run(name, func(t *testing.T) {
			processes := bgprocess.NewRegistry(bgprocess.DefaultConfig(), bgprocess.Hooks{})
			t.Cleanup(func() { _ = processes.Lifecycle.Close(context.Background()) })
			actions := &detachActions{}
			s := New(&detachSessions{Sessions: promotionSessions{}}, nil, actions, actions, nil, nil, nil, nil)
			s.SetProjects(detachProjects{&project.Project{ID: "project", Roots: roots}})
			s.SetProcesses(processes)
			handle, err := processes.StartProgram(t.Context(), bgprocess.ProgramJobSpec{
				SessionID: "chat", ProjectID: "project", Folder: bgprocess.Folder{RootID: "two", Dir: t.TempDir()},
				Run: func(ctx context.Context, _, _ io.Writer) (bgprocess.ProgramJobResult, error) {
					<-ctx.Done()
					return bgprocess.ProgramJobResult{}, ctx.Err()
				},
			})
			testutil.FailErr(t, "start command", err)
			deps, err := s.RootDependents(t.Context(), "project", "two")
			testutil.FailErr(t, "read dependents", err)
			if len(deps.BackgroundProcesses) != 1 || deps.BackgroundProcesses[0].Handle != handle || deps.BackgroundProcesses[0].RootID != "two" {
				t.Fatalf("commands of the folder = %+v", deps.BackgroundProcesses)
			}
			testutil.FailErr(t, "remove folder", remove(s, deps))
			if live := processes.AllRunningBackgroundProcesses(t.Context()); len(live) != 0 {
				t.Fatalf("still running: %+v", live)
			}
		})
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
			s := New(sessions, nil, nil, nil, quiescentAdmission{tc.complete}, nil, nil, nil)
			s.SetProjects(detachProjects{&project.Project{ID: "project", Roots: []project.Root{{ID: "root", Path: t.TempDir(), IsPrimary: true}}}})
			got, err := s.PromotionWaitsFor(t.Context(), "project")
			if err != nil || got != tc.want {
				t.Fatalf("promotion waits for %q err=%v", got, err)
			}
		})
	}
}

func TestRootDependencyMergeKeepsDistinctResourcesAndDeduplicatesSharedWork(t *testing.T) {
	shared := RootDependents{Workers: []RootDependentWorker{{JobID: "shared", SessionID: "parent"}, {JobID: "shared", SessionID: "parent"}}, Overlays: []RootDependentOverlay{{OverlayID: "overlay", JobID: "shared", SessionID: "parent"}}, Documents: []RootDependentDocument{{DocumentID: "doc", Path: "one"}}}
	merged := shared.merge(RootDependents{Workers: []RootDependentWorker{{JobID: "shared"}, {JobID: "second"}}, Overlays: []RootDependentOverlay{{OverlayID: "duplicate", JobID: "shared"}, {OverlayID: "second", JobID: "second"}}, Documents: []RootDependentDocument{{DocumentID: "doc", Path: "duplicate"}, {DocumentID: "next", Path: "two"}}})
	details := merged.Details()
	if len(merged.Workers) != 2 || len(merged.Overlays) != 2 || len(merged.Documents) != 2 || len(details["workers"].([]map[string]any)) != 2 || len(details["overlays"].([]map[string]any)) != 2 || len(details["documents"].([]map[string]any)) != 2 {
		t.Fatalf("merged dependencies=%+v details=%v", merged, details)
	}
	if merged.Overlays[0].OverlayID != "overlay" || merged.Documents[0].Path != "one" {
		t.Fatalf("original resource identity replaced=%+v", merged)
	}
}
