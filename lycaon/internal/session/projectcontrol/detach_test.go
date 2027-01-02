package projectcontrol

import (
	"context"
	"errors"
	"io"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/lycaon/lycaon/internal/bgprocess"
	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/messageview"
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

type detachActions struct {
	stopped, idle, kicks []string
	jobs                 []string
	abortErr             error
	abortWorkersErr      error
	onAbort              func(id string)
}

func (a *detachActions) Abort(_ context.Context, id, _ string) error {
	a.stopped = append(a.stopped, id)
	if a.abortErr != nil {
		return a.abortErr
	}
	if a.onAbort != nil {
		a.onAbort(id)
	}
	return nil
}
func (a *detachActions) PublishIdle(_ context.Context, id string, _ api.SessionIdleDisposition) {
	a.idle = append(a.idle, id)
}
func (a *detachActions) Emit(_ context.Context, id string, _ anchor.ID, _ anchor.Envelope) {
	a.kicks = append(a.kicks, id)
}
func (a *detachActions) AbortWorkerJobs(_ context.Context, _ string, jobIDs []string, _ string) error {
	a.jobs = append(a.jobs, jobIDs...)
	return a.abortWorkersErr
}

type detachProjects struct{ p *project.Project }

func (p detachProjects) Get(context.Context, string) (*project.Project, error) { return p.p, nil }

func TestProjectDeleteStopsDependenciesAndRetargetsDetachedSessions(t *testing.T) {
	sessions := &detachSessions{sessions: []*api.Session{{ID: "busy", ProjectID: "project", WorkspaceRootID: "one", Status: api.SessionStatusBusy}, {ID: "idle", ProjectID: "project", Status: api.SessionStatusIdle}, {ID: "foreign", ProjectID: "foreign", Status: api.SessionStatusBusy}, nil}}
	actions := &detachActions{
		onAbort: func(id string) {
			for _, sess := range sessions.sessions {
				if sess != nil && sess.ID == id {
					sess.Status = api.SessionStatusIdle
				}
			}
		},
	}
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
	if !reflect.DeepEqual(actions.stopped, []string{"busy"}) || !reflect.DeepEqual(actions.idle, actions.stopped) || len(actions.kicks) != 0 {
		t.Fatalf("actions=%+v", actions)
	}
	s.ReassignSessionsAfterRootDetach(t.Context(), "project", "one", []projectroot.RootRef{{ID: "two", Path: t.TempDir(), IsPrimary: true}})
	if !reflect.DeepEqual(sessions.reassign, []string{"project", "one", "two"}) {
		t.Fatalf("retarget=%v", sessions.reassign)
	}
}

func twoFolderService(t *testing.T, sessions Sessions, workers detachWorkers) (*Service, string) {
	t.Helper()
	second := t.TempDir()
	s := New(sessions, nil, nil, nil, nil, nil, nil, nil)
	s.SetProjects(detachProjects{&project.Project{ID: "project", Roots: []project.Root{
		{ID: "one", Path: t.TempDir(), IsPrimary: true},
		{ID: "two", Path: second},
	}}})
	s.SetWorkers(workers)
	return s, second
}

func pendingOverlay(job, overlay, root string) api.WorkerTask {
	return api.WorkerTask{
		ID: job, ParentSessionID: "parent", ProjectID: "project", Status: api.WorkerStatusComplete,
		WorkspaceRootID: root, WorkspaceRoot: "/work/" + job, OverlayID: overlay,
		MergeStatus: api.WorkerMergeStatusPending, Scope: &api.TaskScope{Mode: api.TaskScopeModeWrite},
	}
}

// A command that began before its folder moved still keeps the folder, and every
// way to remove the folder stops it.
func TestACommandOfAMovedFolderIsListedAndStopped(t *testing.T) {
	roots := []project.Root{{ID: "one", Path: t.TempDir(), IsPrimary: true}, {ID: "two", Path: t.TempDir()}}
	rest := (&project.Project{Roots: roots[:1]}).SourceRoots()
	for name, remove := range map[string]func(*Service, RootDependents) error{
		"confirmed": func(s *Service, deps RootDependents) error {
			return s.ForceCancelForRootDetach(t.Context(), "project", "two", deps, roots[1].Path)
		},
		"folders changed": func(s *Service, _ RootDependents) error {
			s.EnqueueRootsChangedKick(t.Context(), "project", (&project.Project{Roots: roots}).SourceRoots(), rest)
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

// Every kind of dependent in the second folder must reach the project-wide
// recheck and, by itself, prevent removal and appear in the refusal.
func TestEveryKindOfDependentCountsEverywhere(t *testing.T) {
	sessions := &detachSessions{Sessions: promotionSessions{}, sessions: []*api.Session{
		{ID: "parent", ProjectID: "project", WorkspaceRootID: "two", Status: api.SessionStatusBusy},
	}}
	s, second := twoFolderService(t, sessions, detachWorkers{tasks: []api.WorkerTask{
		{ID: "running", ProjectID: "project", ParentSessionID: "parent", WorkspaceRootID: "two", Status: api.WorkerStatusRunning},
		pendingOverlay("finished", "overlay", "two"),
	}})
	processes := bgprocess.NewRegistry(bgprocess.DefaultConfig(), bgprocess.Hooks{})
	t.Cleanup(func() {
		if err := processes.Lifecycle.Close(context.Background()); err != nil {
			t.Errorf("close background registry: %v", err)
		}
	})
	s.SetProcesses(processes)
	handle, err := processes.StartProgram(t.Context(), bgprocess.ProgramJobSpec{
		ProjectID: "project", SessionID: "parent", Folder: bgprocess.Folder{Dir: second}, CommandLine: "background job",
		Run: func(ctx context.Context, _, _ io.Writer) (bgprocess.ProgramJobResult, error) {
			<-ctx.Done()
			return bgprocess.ProgramJobResult{}, ctx.Err()
		},
	})
	testutil.FailErr(t, "processes.StartProgram failed", err)
	live, err := s.RecheckProjectDependents(t.Context(), "project", func(context.Context) ([]RootDependentDocument, error) {
		return []RootDependentDocument{{DocumentID: "doc", Path: "two/note.txt"}}, nil
	})
	testutil.FailErr(t, "s.RecheckProjectDependents failed", err)
	if len(live.BackgroundProcesses) != 1 || live.BackgroundProcesses[0].Handle != handle || live.BackgroundProcesses[0].RootID != "two" {
		t.Fatalf("second folder command = %+v", live.BackgroundProcesses)
	}
	kinds := reflect.TypeFor[RootDependents]()
	for i := range kinds.NumField() {
		field := kinds.Field(i)
		t.Run(field.Name, func(t *testing.T) {
			list := reflect.ValueOf(live).Field(i)
			if list.Len() != 1 {
				t.Fatalf("got %d dependents across two folders, want 1", list.Len())
			}
			var deps RootDependents
			reflect.ValueOf(&deps).Elem().Field(i).Set(list)
			if !deps.HasAny() {
				t.Error("it does not count as a dependent")
			}
			if got := reflect.ValueOf(deps.Details()[field.Tag.Get("json")]); !got.IsValid() || got.Len() != 1 {
				t.Error("the refusal does not name it")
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

func TestProjectRecheckKeepsDistinctResourcesAndCountsSharedWorkOnce(t *testing.T) {
	// The worker store has one row per job, even when both folders depend on it.
	s, _ := twoFolderService(t, nil, detachWorkers{tasks: []api.WorkerTask{
		{ID: "shared", ParentSessionID: "parent", ProjectID: "project", WorkspaceRootID: "one", Status: api.WorkerStatusRunning},
		{ID: "second", ParentSessionID: "parent", ProjectID: "project", WorkspaceRootID: "two", Status: api.WorkerStatusRunning},
		pendingOverlay("completed-one", "overlay", "one"),
		pendingOverlay("completed-two", "next-overlay", "two"),
	}})
	for _, root := range []string{"one", "two"} {
		deps, err := s.RootDependents(t.Context(), "project", root)
		if err != nil || len(deps.Workers) != 2 || deps.Workers[0].JobID != "shared" || len(deps.Overlays) != 2 || deps.Overlays[0].OverlayID != "overlay" {
			t.Fatalf("folder %s: expected shared worker and overlay, got %+v, err=%v", root, deps, err)
		}
	}
	docs := []RootDependentDocument{{DocumentID: "doc", Path: "one"}, {DocumentID: "next", Path: "two"}}
	live, err := s.RecheckProjectDependents(t.Context(), "project", func(context.Context) ([]RootDependentDocument, error) {
		return docs, nil
	})
	testutil.FailErr(t, "s.RecheckProjectDependents failed", err)
	details := live.Details()
	if len(live.Workers) != 2 || len(live.Overlays) != 2 || len(live.Documents) != 2 || len(details["workers"].([]map[string]any)) != 2 || len(details["overlays"].([]map[string]any)) != 2 || len(details["documents"].([]map[string]any)) != 2 {
		t.Fatalf("project dependencies=%+v details=%v", live, details)
	}
	if live.Workers[0].JobID != "shared" || live.Workers[1].JobID != "second" ||
		live.Overlays[0].OverlayID != "overlay" || live.Overlays[1].OverlayID != "next-overlay" ||
		live.Documents[0].Path != "one" || live.Documents[1].Path != "two" {
		t.Fatalf("original resource identity replaced=%+v", live)
	}
}

type detachWorkers struct {
	tasks []api.WorkerTask
}

func (w detachWorkers) List(_ context.Context, _ string, statuses ...api.WorkerStatus) ([]api.WorkerTask, error) {
	var out []api.WorkerTask
	for _, task := range w.tasks {
		for _, st := range statuses {
			if task.Status == st {
				out = append(out, task)
				break
			}
		}
	}
	return out, nil
}

func TestProjectDependentsCoversPreparingNoFolderAndFolderlessProject(t *testing.T) {
	t.Run("one-folder project lists empty-root busy chat and preparing chat", func(t *testing.T) {
		sessions := &detachSessions{sessions: []*api.Session{
			{ID: "busy-no-root", ProjectID: "project", WorkspaceRootID: "", Title: "Orphan Chat", Status: api.SessionStatusBusy},
			{ID: "prep-chat", ProjectID: "project", WorkspaceRootID: "one", Title: "Preparing Chat", Status: api.SessionStatusPreparing},
		}}
		s := New(sessions, nil, nil, nil, nil, nil, nil, nil)
		s.SetProjects(detachProjects{&project.Project{ID: "project", Roots: []project.Root{{ID: "one", Path: t.TempDir(), IsPrimary: true}}}})
		deps, err := s.ProjectDependents(t.Context(), "project")
		if err != nil {
			t.Fatalf("ProjectDependents err=%v", err)
		}
		if len(deps.Sessions) != 2 {
			t.Fatalf("sessions=%+v, want 2 (busy without folder id + preparing)", deps.Sessions)
		}
	})

	t.Run("folderless project lists workers overlays and chats", func(t *testing.T) {
		sessions := &detachSessions{sessions: []*api.Session{
			{ID: "busy-folderless", ProjectID: "project", Title: "Folderless Chat", Status: api.SessionStatusBusy},
		}}
		workers := detachWorkers{tasks: []api.WorkerTask{
			{ID: "job-run", ParentSessionID: "busy-folderless", ProjectID: "project", Status: api.WorkerStatusRunning},
			{ID: "job-ov", ParentSessionID: "busy-folderless", ProjectID: "project", Status: api.WorkerStatusComplete, WorkspaceRoot: "/tmp/wt", OverlayID: "ov-1", MergeStatus: api.WorkerMergeStatusPending, Scope: &api.TaskScope{Mode: api.TaskScopeModeWrite}},
		}}
		s := New(sessions, nil, nil, nil, nil, nil, nil, nil)
		s.SetProjects(detachProjects{&project.Project{ID: "project"}})
		s.SetWorkers(workers)
		deps, err := s.ProjectDependents(t.Context(), "project")
		if err != nil {
			t.Fatalf("ProjectDependents err=%v", err)
		}
		if len(deps.Workers) != 1 || len(deps.Overlays) != 1 || len(deps.Sessions) != 1 {
			t.Fatalf("folderless dependents=%+v, want 1 worker, 1 overlay, 1 session", deps)
		}
	})
}

func TestForceCancelForProjectDeleteReturnsStopErrors(t *testing.T) {
	wantErr := errors.New("abort failed")
	sessions := &detachSessions{sessions: []*api.Session{
		{ID: "busy", ProjectID: "project", WorkspaceRootID: "one", Status: api.SessionStatusBusy},
	}}
	actions := &detachActions{abortErr: wantErr}
	s := New(sessions, nil, actions, actions, nil, nil, nil, nil)
	s.SetProjects(detachProjects{&project.Project{ID: "project", Roots: []project.Root{{ID: "one", Path: t.TempDir(), IsPrimary: true}}}})
	s.SetWorkerAbort(actions)
	s.SetAnchors(actions)
	deps := RootDependents{Sessions: []RootDependentSession{{SessionID: "busy", Status: api.SessionStatusBusy}}}
	err := s.ForceCancelForProjectDelete(t.Context(), "project", deps)
	if !errors.Is(err, wantErr) {
		t.Fatalf("ForceCancelForProjectDelete err = %v, want %v", err, wantErr)
	}
}

type fakeOverlayPromoter struct {
	rejected []string
	givenUp  []string
	failID   string
	onReject func(overlayID string)
}

func (f *fakeOverlayPromoter) PromoteOverlay(context.Context, string, string, api.PromoteOverlayInput) (api.WorkerMergeResult, error) {
	return api.WorkerMergeResult{}, nil
}

func (f *fakeOverlayPromoter) GiveUpChanges(_ context.Context, _, jobID string) error {
	f.givenUp = append(f.givenUp, jobID)
	return nil
}

func (f *fakeOverlayPromoter) RejectOverlay(_ context.Context, _, overlayID, _ string) (api.OverlayRejectOutcome, error) {
	f.rejected = append(f.rejected, overlayID)
	if overlayID == f.failID {
		return api.OverlayRejectOutcome{}, errors.New("reject failed for " + overlayID)
	}
	if f.onReject != nil {
		f.onReject(overlayID)
	}
	return api.OverlayRejectOutcome{}, nil
}

func TestForceCancelChatGoneBetweenListAndStopSucceeds(t *testing.T) {
	// Session is already idle/gone in the store, so Abort returns not-found.
	sessions := &detachSessions{sessions: []*api.Session{}}
	actions := &detachActions{abortErr: errors.New("session not found")}
	s := New(sessions, nil, actions, actions, nil, nil, nil, nil)
	s.SetProjects(detachProjects{&project.Project{ID: "project", Roots: []project.Root{{ID: "one", Path: t.TempDir(), IsPrimary: true}}}})
	s.SetWorkerAbort(actions)
	s.SetAnchors(actions)

	deps := RootDependents{Sessions: []RootDependentSession{{SessionID: "gone-chat", Title: "Gone Chat", Status: api.SessionStatusBusy}}}
	if err := s.ForceCancelForProjectDelete(t.Context(), "project", deps); err != nil {
		t.Fatalf("ForceCancelForProjectDelete err = %v, want nil when chat is already gone", err)
	}
}

type noopTranscriptStore struct{}

func (noopTranscriptStore) ReadSourceTurn(context.Context, string, int) (messageview.SourceTurn, error) {
	return messageview.SourceTurn{}, nil
}

type noopBatch struct{}

func (noopBatch) Reconcile(context.Context, string) {}

type noopInstructions struct{}

func (noopInstructions) ActiveWorkflowRunID(context.Context, string) string { return "" }

type noopTranscript struct{}

func (noopTranscript) AppendPlain(context.Context, string, ...api.Message) error { return nil }

func newDetachTestService(sessions Sessions, actions *detachActions, overlays OverlayPromoter) *Service {
	s := New(sessions, noopTranscriptStore{}, actions, actions, quiescentAdmission{true}, noopBatch{}, noopInstructions{}, noopTranscript{})
	s.SetWorkerAbort(actions)
	s.SetOverlayPromoter(overlays)
	s.SetAnchors(actions)
	return s
}

func TestForceCancelAlwaysFailingChatPreservesAllOverlaysAndNamesChat(t *testing.T) {
	sessions := &detachSessions{sessions: []*api.Session{
		{ID: "stuck-chat", ProjectID: "project", WorkspaceRootID: "one", Title: "Stuck Chat", Status: api.SessionStatusBusy},
	}}
	workers := &detachWorkers{tasks: []api.WorkerTask{
		{ID: "job-ov-1", ParentSessionID: "stuck-chat", ProjectID: "project", Status: api.WorkerStatusComplete, WorkspaceRoot: "/tmp/wt1", OverlayID: "ov-1", MergeStatus: api.WorkerMergeStatusPending, Scope: &api.TaskScope{Mode: api.TaskScopeModeWrite}},
		{ID: "job-ov-2", ParentSessionID: "stuck-chat", ProjectID: "project", Status: api.WorkerStatusComplete, WorkspaceRoot: "/tmp/wt2", OverlayID: "ov-2", MergeStatus: api.WorkerMergeStatusPending, Scope: &api.TaskScope{Mode: api.TaskScopeModeWrite}},
	}}
	actions := &detachActions{abortErr: errors.New("stop refused")}
	overlays := &fakeOverlayPromoter{}
	s := newDetachTestService(sessions, actions, overlays)
	s.SetProjects(detachProjects{&project.Project{ID: "project", Roots: []project.Root{{ID: "one", Path: t.TempDir(), IsPrimary: true}}}})
	s.SetWorkers(workers)

	deps, err := s.ProjectDependents(t.Context(), "project")
	if err != nil {
		t.Fatalf("ProjectDependents err=%v", err)
	}
	err = s.ForceCancelForProjectDelete(t.Context(), "project", deps)
	if err == nil {
		t.Fatal("ForceCancelForProjectDelete err = nil, want failure naming stuck chat")
	}
	if !strings.Contains(err.Error(), "Stuck Chat") {
		t.Fatalf("ForceCancelForProjectDelete err = %q, want it to name Stuck Chat", err.Error())
	}
	if len(overlays.rejected) != 0 {
		t.Fatalf("overlays rejected before chat stop settled = %v, want none", overlays.rejected)
	}
}

func TestForceCancelSecondOfThreeOverlaysFails(t *testing.T) {
	sessions := &detachSessions{}
	workers := &detachWorkers{tasks: []api.WorkerTask{
		{ID: "job-ov-1", ParentSessionID: "s1", ProjectID: "project", Status: api.WorkerStatusComplete, WorkspaceRoot: "/tmp/wt1", OverlayID: "ov-1", MergeStatus: api.WorkerMergeStatusPending, Scope: &api.TaskScope{Mode: api.TaskScopeModeWrite}},
		{ID: "job-ov-2", ParentSessionID: "s1", ProjectID: "project", Status: api.WorkerStatusComplete, WorkspaceRoot: "/tmp/wt2", OverlayID: "ov-2", MergeStatus: api.WorkerMergeStatusPending, Scope: &api.TaskScope{Mode: api.TaskScopeModeWrite}},
		{ID: "job-ov-3", ParentSessionID: "s1", ProjectID: "project", Status: api.WorkerStatusComplete, WorkspaceRoot: "/tmp/wt3", OverlayID: "ov-3", MergeStatus: api.WorkerMergeStatusPending, Scope: &api.TaskScope{Mode: api.TaskScopeModeWrite}},
	}}
	actions := &detachActions{}
	overlays := &fakeOverlayPromoter{
		failID: "ov-2",
		onReject: func(overlayID string) {
			for i := range workers.tasks {
				if workers.tasks[i].OverlayID == overlayID {
					workers.tasks[i].MergeStatus = api.WorkerMergeStatusRejected
				}
			}
		},
	}
	s := newDetachTestService(sessions, actions, overlays)
	s.SetProjects(detachProjects{&project.Project{ID: "project", Roots: []project.Root{{ID: "one", Path: t.TempDir(), IsPrimary: true}}}})
	s.SetWorkers(workers)

	deps, err := s.ProjectDependents(t.Context(), "project")
	if err != nil {
		t.Fatalf("ProjectDependents err=%v", err)
	}
	err = s.ForceCancelForProjectDelete(t.Context(), "project", deps)
	if err == nil || !strings.Contains(err.Error(), "ov-2") {
		t.Fatalf("ForceCancelForProjectDelete err = %v, want error naming ov-2", err)
	}
	if !reflect.DeepEqual(overlays.rejected, []string{"ov-1", "ov-2"}) {
		t.Fatalf("overlays rejected = %v, want [ov-1 ov-2] (ov-3 preserved)", overlays.rejected)
	}
}

func TestConfirmedRemovalGivesUpOnlyInterruptedLandings(t *testing.T) {
	for status, want := range map[api.WorkerMergeStatus][]string{
		api.WorkerMergeStatusApplying: {"job"}, api.WorkerMergeStatusPending: nil,
	} {
		t.Run(string(status), func(t *testing.T) {
			task := pendingOverlay("job", "overlay", "one")
			task.MergeStatus = status
			overlays := &fakeOverlayPromoter{failID: "overlay"}
			s := newDetachTestService(&detachSessions{}, &detachActions{}, overlays)
			s.SetProjects(detachProjects{&project.Project{ID: "project", Roots: []project.Root{{ID: "one", Path: t.TempDir(), IsPrimary: true}}}})
			s.SetWorkers(detachWorkers{tasks: []api.WorkerTask{task}})
			listed, err := s.ProjectDependents(t.Context(), "project")
			if err != nil || len(listed.Overlays) != 1 {
				t.Fatalf("listed = %+v, err = %v", listed.Overlays, err)
			}
			err = s.ForceCancelForProjectDelete(t.Context(), "project", listed)
			if (err == nil) != (want != nil) || !reflect.DeepEqual(overlays.givenUp, want) {
				t.Fatalf("given up = %v, err = %v, want %v", overlays.givenUp, err, want)
			}
		})
	}
}

func TestForceCancelNewWorkerStartedAfterListDoesNotSucceed(t *testing.T) {
	sessions := &detachSessions{}
	workers := &detachWorkers{tasks: []api.WorkerTask{
		{ID: "job-new-2", ParentSessionID: "s1", ProjectID: "project", Status: api.WorkerStatusRunning},
	}}
	actions := &detachActions{}
	overlays := &fakeOverlayPromoter{}
	s := New(sessions, nil, actions, actions, nil, nil, nil, nil)
	s.SetProjects(detachProjects{&project.Project{ID: "project", Roots: []project.Root{{ID: "one", Path: t.TempDir(), IsPrimary: true}}}})
	s.SetWorkers(workers)
	s.SetWorkerAbort(actions)
	s.SetOverlayPromoter(overlays)
	s.SetAnchors(actions)

	// Confirmed list only had job-old-1; job-new-2 appeared after the list.
	confirmed := RootDependents{Workers: []RootDependentWorker{{JobID: "job-old-1", SessionID: "s1", Status: api.WorkerStatusRunning}}}
	err := s.ForceCancelForProjectDelete(t.Context(), "project", confirmed)
	var changed *DependentsChangedError
	if !errors.As(err, &changed) {
		t.Fatalf("ForceCancelForProjectDelete err = %v, want *DependentsChangedError", err)
	}
	if len(changed.Dependents.Workers) != 1 || changed.Dependents.Workers[0].JobID != "job-new-2" {
		t.Fatalf("changed workers = %+v, want [job-new-2]", changed.Dependents.Workers)
	}
}

type slowExitingWorkers struct {
	exited atomic.Bool
	task   api.WorkerTask
}

func (w *slowExitingWorkers) List(_ context.Context, _ string, statuses ...api.WorkerStatus) ([]api.WorkerTask, error) {
	if w.exited.Load() {
		return nil, nil
	}
	for _, st := range statuses {
		if w.task.Status == st {
			return []api.WorkerTask{w.task}, nil
		}
	}
	return nil, nil
}

func TestForceCancelWorkerLeavesAfterSixSecondsSucceeds(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		workers := &slowExitingWorkers{
			task: api.WorkerTask{ID: "job-slow-6s", ParentSessionID: "s1", ProjectID: "project", Status: api.WorkerStatusRunning},
		}
		go func() {
			time.Sleep(6 * time.Second)
			workers.exited.Store(true)
		}()
		actions := &detachActions{}
		s := newDetachTestService(&detachSessions{}, actions, &fakeOverlayPromoter{})
		s.SetProjects(detachProjects{&project.Project{ID: "project", Roots: []project.Root{{ID: "one", Path: t.TempDir(), IsPrimary: true}}}})
		s.SetWorkers(workers)

		confirmed := RootDependents{Workers: []RootDependentWorker{{JobID: "job-slow-6s", SessionID: "s1", Status: api.WorkerStatusRunning}}}
		if err := s.ForceCancelForProjectDelete(t.Context(), "project", confirmed); err != nil {
			t.Fatalf("ForceCancelForProjectDelete err = %v, want nil when worker leaves after 6s", err)
		}
	})
}

func TestForceCancelDocumentChangedDuringStopReturnsChanged(t *testing.T) {
	sessions := &detachSessions{}
	workers := &detachWorkers{tasks: []api.WorkerTask{
		{ID: "job-ov-1", ParentSessionID: "s1", ProjectID: "project", Status: api.WorkerStatusComplete, WorkspaceRoot: "/tmp/wt1", OverlayID: "ov-1", MergeStatus: api.WorkerMergeStatusPending, Scope: &api.TaskScope{Mode: api.TaskScopeModeWrite}},
	}}
	actions := &detachActions{}
	overlays := &fakeOverlayPromoter{}
	s := newDetachTestService(sessions, actions, overlays)
	s.SetProjects(detachProjects{&project.Project{ID: "project", Roots: []project.Root{{ID: "one", Path: t.TempDir(), IsPrimary: true}}}})
	s.SetWorkers(workers)

	confirmed := RootDependents{
		Overlays:  []RootDependentOverlay{{OverlayID: "ov-1", JobID: "job-ov-1", SessionID: "s1"}},
		Documents: []RootDependentDocument{{DocumentID: "doc-1", Path: "a.go"}},
	}
	err := s.ForceCancelForProjectDelete(t.Context(), "project", confirmed, ForceCancelHooks{
		ReadDocuments: func(context.Context) ([]RootDependentDocument, error) {
			return []RootDependentDocument{
				{DocumentID: "doc-1", Path: "a.go"},
				{DocumentID: "doc-2", Path: "b.go"},
			}, nil
		},
	})
	var changed *DependentsChangedError
	if !errors.As(err, &changed) {
		t.Fatalf("ForceCancelForProjectDelete err = %v, want *DependentsChangedError", err)
	}
	if len(changed.Dependents.Documents) != 2 {
		t.Fatalf("changed documents = %+v, want 2 documents", changed.Dependents.Documents)
	}
	if len(overlays.rejected) != 0 {
		t.Fatalf("overlays rejected when document changed = %v, want none", overlays.rejected)
	}
}

func TestRootDependentsLastFolderIncludesChatWithoutFolderID(t *testing.T) {
	sessions := &detachSessions{sessions: []*api.Session{
		{ID: "busy-no-root", ProjectID: "project", WorkspaceRootID: "", Title: "Orphan Chat", Status: api.SessionStatusBusy},
	}}
	s := New(sessions, nil, nil, nil, nil, nil, nil, nil)
	s.SetProjects(detachProjects{&project.Project{ID: "project", Roots: []project.Root{{ID: "one", Path: t.TempDir(), IsPrimary: true}}}})
	deps, err := s.RootDependents(t.Context(), "project", "one")
	if err != nil {
		t.Fatalf("RootDependents err=%v", err)
	}
	if len(deps.Sessions) != 1 || deps.Sessions[0].SessionID != "busy-no-root" {
		t.Fatalf("last-folder RootDependents sessions = %+v, want busy-no-root", deps.Sessions)
	}
}
