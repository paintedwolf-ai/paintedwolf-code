package sessionadmin

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/api/httpio"
	"github.com/lycaon/lycaon/internal/api/requestscope"
	"github.com/lycaon/lycaon/internal/api/workersource"
	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/people"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/internal/workerworkspace"
	"github.com/lycaon/lycaon/internal/workspace"
	wire "github.com/lycaon/lycaon/pkg/api"
)

type stubRestoreSessions struct {
	requestscope.Sessions
	sess *wire.Session
	err  error
}

func (s stubRestoreSessions) Get(context.Context, string) (*wire.Session, error) {
	return s.sess, s.err
}

type stubNavWorkers struct {
	worker.WorkerQueue
	tasks  map[string]*wire.WorkerTask
	unread map[string]error
}

func (s stubNavWorkers) ReadTask(_ context.Context, id string) (*wire.WorkerTask, bool, error) {
	t, ok := s.tasks[id]
	return t, ok, s.unread[id]
}

func TestWorkerWorkspaceRestoreErrorPathsAndDTO(t *testing.T) {
	responses := &httpio.Responder{Logger: slog.New(slog.DiscardHandler)}
	validKey := uuid.NewString()

	makeReq := func(sessionID, key string) *http.Request {
		req := httptest.NewRequest(http.MethodPost, "/v1/sessions/"+sessionID+"/worker-workspaces/"+key+"/restore", nil)
		route := chi.NewRouteContext()
		route.URLParams.Add("id", sessionID)
		route.URLParams.Add("workspace_key", key)
		return req.WithContext(context.WithValue(req.Context(), chi.RouteCtxKey, route))
	}

	t.Run("malformed workspace_key returns 400", func(t *testing.T) {
		h := &WorkerWorkspaces{responses: responses}
		rec := httptest.NewRecorder()
		h.HandleRestoreWorkerWorkspace(rec, makeReq("s1", "not-a-uuid"))
		assertSessionRefusal(t, rec, wire.ApiErrorCodeInvalidRequest)
	})

	t.Run("missing session returns 404 session_not_found", func(t *testing.T) {
		h := &WorkerWorkspaces{
			SessionStore: stubRestoreSessions{err: store.ErrSessionNotFound},
			responses:    responses,
		}
		rec := httptest.NewRecorder()
		h.HandleRestoreWorkerWorkspace(rec, makeReq("missing", validKey))
		assertSessionRefusal(t, rec, wire.ApiErrorCodeSessionNotFound)
	})

	t.Run("session store error returns 500 internal_error", func(t *testing.T) {
		h := &WorkerWorkspaces{
			SessionStore: stubRestoreSessions{err: errors.New("db offline")},
			responses:    responses,
		}
		rec := httptest.NewRecorder()
		h.HandleRestoreWorkerWorkspace(rec, makeReq("s1", validKey))
		assertSessionRefusal(t, rec, wire.ApiErrorCodeInternalError)
	})

	t.Run("nil Workspaces service returns 404 worker_workspace_not_found", func(t *testing.T) {
		h := &WorkerWorkspaces{
			SessionStore: stubRestoreSessions{sess: &wire.Session{ID: "s1", ProjectID: "p1"}},
			responses:    responses,
		}
		rec := httptest.NewRecorder()
		h.HandleRestoreWorkerWorkspace(rec, makeReq("s1", validKey))
		assertSessionRefusal(t, rec, wire.ApiErrorCodeWorkerWorkspaceNotFound)
	})

	t.Run("job workspace lookup refuses before the service is asked", func(t *testing.T) {
		jobReq := func(jobID string) *http.Request {
			req := httptest.NewRequest(http.MethodGet, "/v1/sessions/s1/workers/"+jobID+"/workspace", nil)
			route := chi.NewRouteContext()
			route.URLParams.Add("id", "s1")
			route.URLParams.Add("worker_id", jobID)
			return req.WithContext(context.WithValue(req.Context(), chi.RouteCtxKey, route))
		}
		cases := []struct {
			name     string
			sessions stubRestoreSessions
			jobID    string
			want     wire.ApiErrorCode
		}{
			{"malformed job", stubRestoreSessions{}, "not-a-uuid", wire.ApiErrorCodeInvalidRequest},
			{"missing session", stubRestoreSessions{err: store.ErrSessionNotFound}, validKey, wire.ApiErrorCodeSessionNotFound},
			{"session store error", stubRestoreSessions{err: errors.New("db offline")}, validKey, wire.ApiErrorCodeInternalError},
			{"no workspace service", stubRestoreSessions{sess: &wire.Session{ID: "s1", ProjectID: "p1"}}, validKey, wire.ApiErrorCodeWorkerWorkspaceNotFound},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				h := &WorkerWorkspaces{SessionStore: tc.sessions, responses: responses}
				rec := httptest.NewRecorder()
				h.HandleGetWorkerJobWorkspace(rec, jobReq(tc.jobID))
				assertSessionRefusal(t, rec, tc.want)
			})
		}
	})

	t.Run("writeJobWorkspaceError maps every fault and cancellation kind", func(t *testing.T) {
		h := &WorkerWorkspaces{responses: responses}
		cases := []struct {
			name string
			err  error
			want wire.ApiErrorCode
		}{
			{"not_found", &workerworkspace.Fault{Kind: workerworkspace.FaultNotFound}, wire.ApiErrorCodeWorkerWorkspaceNotFound},
			{"unavailable", &workerworkspace.Fault{Kind: workerworkspace.FaultUnavailable}, wire.ApiErrorCodeSourceUnavailable},
			{"canceled", context.Canceled, wire.ApiErrorCodeSourceUnavailable},
			{"deadline", context.DeadlineExceeded, wire.ApiErrorCodeSourceUnavailable},
			{"unexpected", errors.New("boom"), wire.ApiErrorCodeInternalError},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				rec := httptest.NewRecorder()
				h.writeJobWorkspaceError(rec, makeReq("s1", validKey), tc.err)
				assertSessionRefusal(t, rec, tc.want)
			})
		}
	})
	t.Run("writeRestoreError maps every fault and cancellation kind", func(t *testing.T) {
		h := &WorkerWorkspaces{responses: responses}
		cases := []struct {
			name string
			err  error
			want wire.ApiErrorCode
		}{
			{"not_found", &workerworkspace.Fault{Kind: workerworkspace.FaultNotFound}, wire.ApiErrorCodeWorkerWorkspaceNotFound},
			{"replaced", &workerworkspace.Fault{Kind: workerworkspace.FaultReplaced}, wire.ApiErrorCodeWorkerWorkspaceReplaced},
			{"gone", &workerworkspace.Fault{Kind: workerworkspace.FaultGone}, wire.ApiErrorCodeWorkerWorkspaceGone},
			{"volume_unavailable", &workerworkspace.Fault{Kind: workerworkspace.FaultVolumeUnavailable}, wire.ApiErrorCodeWorkerWorkspaceVolumeUnavailable},
			{"unavailable", &workerworkspace.Fault{Kind: workerworkspace.FaultUnavailable}, wire.ApiErrorCodeSourceUnavailable},
			{"canceled", context.Canceled, wire.ApiErrorCodeSourceUnavailable},
			{"deadline", context.DeadlineExceeded, wire.ApiErrorCodeSourceUnavailable},
			{"unexpected", errors.New("boom"), wire.ApiErrorCodeInternalError},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				rec := httptest.NewRecorder()
				h.writeRestoreError(rec, makeReq("s1", validKey), tc.err)
				assertSessionRefusal(t, rec, tc.want)
			})
		}
	})

	t.Run("restored descriptor includes its label and roots", func(t *testing.T) {
		dto := workersource.Descriptor(workerworkspace.Descriptor{
			WorkspaceKey:   validKey,
			WorkerRecordID: "rec-1",
			BindingJobID:   "job-1",
			WorkerName:     "w1",
			AgentType:      "implementer",
			Brief:          "fix bug",
			State:          workerworkspace.StateReady,
			Incarnation:    "inc-1",
			Roots: []workerworkspace.Root{
				{CapturedRootID: "r1", Label: "primary", IsPrimary: true},
				{CapturedRootID: "r2", Label: "extra", IsPrimary: false},
			},
		}, nil)
		if dto.Label != "w1" || dto.WorkspaceKey != validKey || dto.State != wire.WorkerWorkspaceStateReady || len(dto.Roots) != 2 || !dto.Roots[0].IsPrimary || dto.Roots[1].CapturedRootID != "r2" {
			t.Fatalf("dto = %+v", dto)
		}
	})
}

func TestResolveNavigationJobBranchesAndHelpers(t *testing.T) {
	proj := &project.Project{
		ID: "proj-1",
		Roots: []project.Root{
			{ID: "root-primary", Path: t.TempDir(), Label: "main", IsPrimary: true},
		},
	}

	// Branch root with a published checkpoint for reviewer subject resolution.
	subjectBranch := filepath.Join(t.TempDir(), "branch-subject")
	testutil.FailErr(t, "mkdir subject branch", os.MkdirAll(subjectBranch, 0o700))
	testutil.FailErr(t, "write subject meta", workspace.WriteJobMeta(enginepaths.MetaDirForBranchRoot(subjectBranch), workspace.JobMeta{
		Roots:                     []workspace.JobMetaRoot{{ID: proj.Roots[0].ID, Label: proj.Roots[0].Label, Path: proj.Roots[0].Path, IsPrimary: true}},
		LastPublishedCheckpointID: "cp-subject-42",
		CheckpointStoreDir:        t.TempDir(),
	}))
	noCPBranch := filepath.Join(t.TempDir(), "branch-nocp")
	testutil.FailErr(t, "mkdir nocp branch", os.MkdirAll(noCPBranch, 0o700))

	workers := stubNavWorkers{
		tasks: map[string]*wire.WorkerTask{
			"other-proj-job": {
				ID: "other-proj-job", ProjectID: "proj-other",
				Scope: &wire.TaskScope{Mode: wire.TaskScopeModeWrite, Paths: []string{"."}},
			},
			"write-job": {
				ID: "write-job", ProjectID: proj.ID,
				Scope: &wire.TaskScope{Mode: wire.TaskScopeModeWrite, Paths: []string{"."}},
			},
			"subject-with-cp": {
				ID: "subject-with-cp", ProjectID: proj.ID, WorkspaceRoot: subjectBranch,
				Scope: &wire.TaskScope{Mode: wire.TaskScopeModeWrite, Paths: []string{"."}},
			},
			"subject-no-cp": {
				ID: "subject-no-cp", ProjectID: proj.ID, WorkspaceRoot: noCPBranch,
				Scope: &wire.TaskScope{Mode: wire.TaskScopeModeWrite, Paths: []string{"."}},
			},
			"reviewer-ok": {
				ID: "reviewer-ok", ProjectID: proj.ID, ReviewOf: "subject-with-cp",
				Scope: &wire.TaskScope{Mode: wire.TaskScopeModeRead, Paths: []string{"."}},
			},
			"reviewer-missing-subject": {
				ID: "reviewer-missing-subject", ProjectID: proj.ID, ReviewOf: "does-not-exist",
				Scope: &wire.TaskScope{Mode: wire.TaskScopeModeRead, Paths: []string{"."}},
			},
			"reviewer-no-cp": {
				ID: "reviewer-no-cp", ProjectID: proj.ID, ReviewOf: "subject-no-cp",
				Scope: &wire.TaskScope{Mode: wire.TaskScopeModeRead, Paths: []string{"."}},
			},
		},
	}

	nav := &Navigation{Workers: workers}
	baseRef := []wire.NavigationReference{{ID: "ref-0", ProjectID: proj.ID, Path: "a.go", Status: wire.NavigationPending}}

	t.Run("missing job or wrong project returns unavailable", func(t *testing.T) {
		for _, jobID := range []string{"unknown-job", "other-proj-job"} {
			out, err := nav.ResolveNavigationJob(t.Context(), people.Person{}, "s1", proj, jobID, baseRef)
			testutil.FailErr(t, "resolve worker link", err)
			if len(out) != 1 || out[0].Status != wire.NavigationUnavailable || out[0].WorkspaceKey != "" {
				t.Fatalf("jobID=%s out=%+v, want unavailable", jobID, out)
			}
		}
	})

	t.Run("an unread record keeps the link and reports the read", func(t *testing.T) {
		unread := errors.New("record unread")
		badMeta := filepath.Join(t.TempDir(), "branch-bad-meta")
		testutil.FailErr(t, "make metadata folder", os.MkdirAll(enginepaths.MetaDirForBranchRoot(badMeta), 0o700))
		testutil.FailErr(t, "write damaged metadata", workspace.WriteJobMeta(enginepaths.MetaDirForBranchRoot(badMeta), workspace.JobMeta{
			Roots: []workspace.JobMetaRoot{{ID: proj.Roots[0].ID, Label: proj.Roots[0].Label, Path: proj.Roots[0].Path, IsPrimary: true}},
		}))
		entries, err := os.ReadDir(enginepaths.MetaDirForBranchRoot(badMeta))
		testutil.FailErr(t, "list metadata", err)
		for _, entry := range entries {
			testutil.FailErr(t, "damage metadata", os.WriteFile(filepath.Join(enginepaths.MetaDirForBranchRoot(badMeta), entry.Name()), []byte("{"), 0o600))
		}
		tasks := maps.Clone(workers.tasks)
		tasks["subject-bad-meta"] = &wire.WorkerTask{ID: "subject-bad-meta", ProjectID: proj.ID, WorkspaceRoot: badMeta}
		tasks["reviewer-bad-meta"] = &wire.WorkerTask{ID: "reviewer-bad-meta", ProjectID: proj.ID, ReviewOf: "subject-bad-meta"}
		broken := &Navigation{Workers: stubNavWorkers{tasks: tasks, unread: map[string]error{"write-job": unread, "subject-with-cp": unread}}}
		for jobID, want := range map[string]error{"write-job": unread, "reviewer-ok": unread, "reviewer-bad-meta": io.ErrUnexpectedEOF} {
			out, err := broken.ResolveNavigationJob(t.Context(), people.Person{}, "s1", proj, jobID, baseRef)
			if !errors.Is(err, want) || !reflect.DeepEqual(out, baseRef) {
				t.Errorf("%s: link became %+v with error %v, want it unchanged and %v", jobID, out, err, want)
			}
		}
	})

	t.Run("nil WorkerWorkspaces for write worker returns unavailable", func(t *testing.T) {
		out, err := nav.ResolveNavigationJob(t.Context(), people.Person{}, "s1", proj, "write-job", baseRef)
		testutil.FailErr(t, "resolve worker link", err)
		if len(out) != 1 || out[0].Status != wire.NavigationUnavailable || out[0].WorkspaceKey != "" {
			t.Fatalf("nil WorkerWorkspaces out=%+v, want unavailable", out)
		}
	})

	t.Run("reviewer resolves to subject checkpoint and fails closed when missing", func(t *testing.T) {
		okOut, err := nav.ResolveNavigationJob(t.Context(), people.Person{}, "s1", proj, "reviewer-ok", baseRef)
		testutil.FailErr(t, "resolve worker link", err)
		if len(okOut) != 1 ||
			okOut[0].Status != wire.NavigationResolved ||
			okOut[0].WorkerID != "subject-with-cp" ||
			okOut[0].CheckpointID != "cp-subject-42" ||
			okOut[0].WorkspaceKey != "" ||
			okOut[0].RootID != "root-primary" ||
			okOut[0].EntryKind != wire.NavigationEntryKindFile {
			t.Fatalf("reviewer-ok out=%+v", okOut)
		}
		for _, badRev := range []string{"reviewer-missing-subject", "reviewer-no-cp"} {
			badOut, err := nav.ResolveNavigationJob(t.Context(), people.Person{}, "s1", proj, badRev, baseRef)
			testutil.FailErr(t, "resolve worker link", err)
			if len(badOut) != 1 || badOut[0].Status != wire.NavigationUnavailable || badOut[0].CheckpointID != "" {
				t.Fatalf("%s out=%+v, want unavailable", badRev, badOut)
			}
		}
	})

	t.Run("navigationProjectFromRootMap filters attached roots and rejects empty", func(t *testing.T) {
		if _, err := navigationProjectFromRootMap(nil, nil); err == nil {
			t.Fatal("expected error for nil project")
		}
		if _, err := navigationProjectFromRootMap(proj, nil); err == nil {
			t.Fatal("expected error for empty rootMap")
		}
		if _, err := navigationProjectFromRootMap(proj, []projectroot.RootRef{{ID: "unattached", Path: "/tmp/x"}}); err == nil {
			t.Fatal("expected error when no roots are attached")
		}
		scoped, err := navigationProjectFromRootMap(proj, []projectroot.RootRef{
			{ID: "unattached", Path: "/tmp/x"},
			{ID: "root-primary", Path: "/tmp/worker-root", Label: "main", IsPrimary: true},
		})
		testutil.FailErr(t, "scoped project", err)
		if len(scoped.Roots) != 1 || scoped.Roots[0].ID != "root-primary" || scoped.Roots[0].Path != "/tmp/worker-root" {
			t.Fatalf("scoped roots = %+v", scoped.Roots)
		}
	})
}
