package projectadmin

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/lycaon/lycaon/internal/api/editoradmin"
	"github.com/lycaon/lycaon/internal/api/httpio"
	"github.com/lycaon/lycaon/internal/api/sourceapi"
	"github.com/lycaon/lycaon/internal/bgprocess"
	"github.com/lycaon/lycaon/internal/exec"
	"github.com/lycaon/lycaon/internal/hostcmd"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/project/projecttest"
	"github.com/lycaon/lycaon/internal/session"
	"github.com/lycaon/lycaon/internal/session/projectcontrol"
	"github.com/lycaon/lycaon/internal/testutil"
	wire "github.com/lycaon/lycaon/pkg/api"
)

type stubRootWorkers struct {
	tasks []wire.WorkerTask
}

func (s *stubRootWorkers) List(_ context.Context, _ string, _ ...wire.WorkerStatus) ([]wire.WorkerTask, error) {
	return append([]wire.WorkerTask(nil), s.tasks...), nil
}

func TestQueryDependentsDigestParsing(t *testing.T) {
	projects := &Projects{responses: &httpio.Responder{}}

	reqMissing := httptest.NewRequest(http.MethodDelete, "/v1/projects/p1/roots/r1?force=true", nil)
	wMissing := httptest.NewRecorder()
	if got, has, ok := projects.queryDependentsDigest(wMissing, reqMissing); !ok || has || got != "" {
		t.Fatalf("missing query = (%q, %v, %v), want (\"\", false, true)", got, has, ok)
	}

	reqValid := httptest.NewRequest(http.MethodDelete, "/v1/projects/p1/roots/r1?force=true&dependents_digest=abc123", nil)
	wValid := httptest.NewRecorder()
	if got, has, ok := projects.queryDependentsDigest(wValid, reqValid); !ok || !has || got != "abc123" {
		t.Fatalf("valid query = (%q, %v, %v), want (\"abc123\", true, true)", got, has, ok)
	}

	reqEmpty := httptest.NewRequest(http.MethodDelete, "/v1/projects/p1/roots/r1?force=true&dependents_digest=%20%20", nil)
	wEmpty := httptest.NewRecorder()
	if got, has, ok := projects.queryDependentsDigest(wEmpty, reqEmpty); ok || has || got != "" || wEmpty.Code != http.StatusBadRequest {
		t.Fatalf("empty query = (%q, %v, %v, status=%d), want (\"\", false, false, 400)", got, has, ok, wEmpty.Code)
	}
}

func TestHandleDetachProjectRootDigestGuardPaths(t *testing.T) {
	registry := projecttest.NewRegistry(t)
	rootDir := t.TempDir()
	created, err := registry.Create(t.Context(), project.CreateParams{
		Roots: []project.AttachRootParams{{Path: rootDir, Label: "Work"}},
	})
	testutil.FailErr(t, "create project", err)
	rootID := created.Roots[0].ID

	workers := &stubRootWorkers{
		tasks: []wire.WorkerTask{{
			ID:              "job-1",
			ParentSessionID: "sess-1",
			ProjectID:       created.ID,
			WorkspaceRootID: rootID,
			WorkspacePath:   rootDir,
			Status:          wire.WorkerStatusRunning,
		}},
	}
	pc := projectcontrol.New(nil, nil, nil, nil, nil, nil, nil, nil)
	pc.SetProjects(registry)
	pc.SetWorkers(workers)

	resp := &httpio.Responder{}
	projects := &Projects{
		Registry:     registry,
		MutationGate: project.NewMutationGate(),
		responses:    resp,
	}
	roots := &Roots{
		Projects:     projects,
		Registry:     registry,
		MutationGate: projects.MutationGate,
		Sessions:     &session.Host{ProjectControl: pc},
		responses:    resp,
		sourceEditor: &editoradmin.Handler{},
		sourceWatch:  &sourceapi.Watch{},
	}

	router := chi.NewRouter()
	router.Delete("/v1/projects/{id}/roots/{root_id}", roots.HandleDetachProjectRoot)

	// 1. Empty dependents_digest returns 400 before touching mutation gate or dependents.
	reqEmpty := httptest.NewRequestWithContext(t.Context(), http.MethodDelete, "/v1/projects/"+created.ID+"/roots/"+rootID+"?force=true&dependents_digest=", nil)
	wEmpty := httptest.NewRecorder()
	router.ServeHTTP(wEmpty, reqEmpty)
	if wEmpty.Code != http.StatusBadRequest {
		t.Fatalf("empty digest status = %d, want 400; body=%s", wEmpty.Code, wEmpty.Body.String())
	}

	// 2. Non-forced detach returns 409 root_busy with dependents_digest.
	reqGuarded := httptest.NewRequestWithContext(t.Context(), http.MethodDelete, "/v1/projects/"+created.ID+"/roots/"+rootID, nil)
	wGuarded := httptest.NewRecorder()
	router.ServeHTTP(wGuarded, reqGuarded)
	if wGuarded.Code != http.StatusConflict {
		t.Fatalf("guarded detach status = %d, want 409; body=%s", wGuarded.Code, wGuarded.Body.String())
	}
	var busy wire.ErrorResponse
	testutil.FailErr(t, "decode root_busy", json.Unmarshal(wGuarded.Body.Bytes(), &busy))
	digest1, _ := busy.Details["dependents_digest"].(string)
	if busy.Code != wire.ApiErrorCodeRootBusy || digest1 == "" {
		t.Fatalf("guarded response = %+v, want root_busy with non-empty digest", busy)
	}

	// 3. Stale digest returns 409 root_busy with refreshed digest when a second worker arrives.
	workers.tasks = append(workers.tasks, wire.WorkerTask{
		ID:              "job-2",
		ParentSessionID: "sess-1",
		ProjectID:       created.ID,
		WorkspaceRootID: rootID,
		WorkspacePath:   rootDir,
		Status:          wire.WorkerStatusRunning,
	})
	reqStale := httptest.NewRequestWithContext(t.Context(), http.MethodDelete, "/v1/projects/"+created.ID+"/roots/"+rootID+"?force=true&dependents_digest="+digest1, nil)
	wStale := httptest.NewRecorder()
	router.ServeHTTP(wStale, reqStale)
	if wStale.Code != http.StatusConflict {
		t.Fatalf("stale digest status = %d, want 409; body=%s", wStale.Code, wStale.Body.String())
	}
	var busy2 wire.ErrorResponse
	testutil.FailErr(t, "decode refreshed root_busy", json.Unmarshal(wStale.Body.Bytes(), &busy2))
	digest2, _ := busy2.Details["dependents_digest"].(string)
	if busy2.Code != wire.ApiErrorCodeRootBusy || digest2 == "" || digest2 == digest1 {
		t.Fatalf("stale response = %+v, want refreshed digest != %q", busy2, digest1)
	}

	// 4. Forced detach without dependents_digest while dependents exist returns 409 root_busy.
	reqMissingDigest := httptest.NewRequestWithContext(t.Context(), http.MethodDelete, "/v1/projects/"+created.ID+"/roots/"+rootID+"?force=true", nil)
	wMissingDigest := httptest.NewRecorder()
	router.ServeHTTP(wMissingDigest, reqMissingDigest)
	if wMissingDigest.Code != http.StatusConflict {
		t.Fatalf("missing digest force status = %d, want 409; body=%s", wMissingDigest.Code, wMissingDigest.Body.String())
	}
	var busy3 wire.ErrorResponse
	testutil.FailErr(t, "decode missing-digest root_busy", json.Unmarshal(wMissingDigest.Body.Bytes(), &busy3))
	if busy3.Code != wire.ApiErrorCodeRootBusy || busy3.Details["dependents_digest"] != digest2 {
		t.Fatalf("missing digest response = %+v, want root_busy with digest %q", busy3, digest2)
	}
}

type probeWorkersOnList struct {
	onList func()
	tasks  []wire.WorkerTask
}

func (p *probeWorkersOnList) List(_ context.Context, _ string, _ ...wire.WorkerStatus) ([]wire.WorkerTask, error) {
	if p.onList != nil {
		p.onList()
	}
	return append([]wire.WorkerTask(nil), p.tasks...), nil
}

func TestHandleDetachProjectRootFencesBackgroundCommandsUnderFolder(t *testing.T) {
	registry := projecttest.NewRegistry(t)
	rootDir := t.TempDir()
	otherDir := t.TempDir()
	created, err := registry.Create(t.Context(), project.CreateParams{
		Roots: []project.AttachRootParams{
			{Path: rootDir, Label: "Work"},
			{Path: otherDir, Label: "Other"},
		},
	})
	testutil.FailErr(t, "create project", err)
	rootID := created.Roots[0].ID

	bg := bgprocess.NewRegistry(bgprocess.DefaultConfig(), bgprocess.Hooks{})
	runner := hostcmd.NewRunner()

	var underRootErr, otherRootErr error
	var underHandle, otherHandle string
	probed := false
	workers := &probeWorkersOnList{
		tasks: []wire.WorkerTask{{
			ID:              "job-hold-detach",
			ParentSessionID: "sess-1",
			ProjectID:       created.ID,
			WorkspaceRootID: rootID,
			WorkspacePath:   rootDir,
			Status:          wire.WorkerStatusRunning,
		}},
		onList: func() {
			if probed {
				return
			}
			probed = true
			underHandle, underRootErr = bg.StartPipeline(t.Context(), bgprocess.PipelineSpec{
				SessionID: "sess-1", ProjectID: created.ID, Runner: runner, Mode: bgprocess.JobModeBackground,
				Request: hostcmd.Request{
					Launch:     exec.HostLaunch("blocked under detached root"),
					ProjectDir: rootDir,
					Stages:     []exec.Stage{{Name: "sleep", Args: []string{"10"}}},
				},
			})
			otherHandle, otherRootErr = bg.StartPipeline(t.Context(), bgprocess.PipelineSpec{
				SessionID: "sess-2", ProjectID: created.ID, Runner: runner, Mode: bgprocess.JobModeBackground,
				Request: hostcmd.Request{
					Launch:     exec.HostLaunch("allowed under other root"),
					ProjectDir: otherDir,
					Stages:     []exec.Stage{{Name: "sleep", Args: []string{"10"}}},
				},
			})
		},
	}

	pc := projectcontrol.New(nil, nil, nil, nil, nil, nil, nil, nil)
	pc.SetProjects(registry)
	pc.SetWorkers(workers)
	pc.SetProcesses(bg)

	resp := &httpio.Responder{}
	projects := &Projects{
		Registry:     registry,
		MutationGate: project.NewMutationGate(),
		responses:    resp,
	}
	roots := &Roots{
		Projects:     projects,
		Registry:     registry,
		MutationGate: projects.MutationGate,
		Sessions:     &session.Host{ProjectControl: pc},
		responses:    resp,
		sourceEditor: &editoradmin.Handler{},
		sourceWatch:  &sourceapi.Watch{},
	}
	var afterHandle string
	t.Cleanup(func() {
		for _, h := range []string{underHandle, otherHandle, afterHandle} {
			if h != "" {
				_, _ = bg.Lifecycle.StopProjectProcess(created.ID, h, bgprocess.TerminationStoppedByUser)
			}
		}
	})

	router := chi.NewRouter()
	router.Delete("/v1/projects/{id}/roots/{root_id}", roots.HandleDetachProjectRoot)
	req := httptest.NewRequestWithContext(t.Context(), http.MethodDelete, "/v1/projects/"+created.ID+"/roots/"+rootID, nil)
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	if w.Code != http.StatusConflict {
		t.Fatalf("guarded detach status = %d, want 409; body=%s", w.Code, w.Body.String())
	}
	if !probed {
		t.Fatal("worker list probe did not run during detach")
	}
	if !errors.Is(underRootErr, bgprocess.ErrTeardownInProgress) {
		t.Fatalf("command start under detaching root err = %v, want ErrTeardownInProgress", underRootErr)
	}
	if otherRootErr != nil {
		t.Fatalf("command start under sibling root err = %v, want nil", otherRootErr)
	}
	// After the refused detach returns, the folder fence is released.
	afterHandle, err = bg.StartPipeline(t.Context(), bgprocess.PipelineSpec{
		SessionID: "sess-3", ProjectID: created.ID, Runner: runner, Mode: bgprocess.JobModeBackground,
		Request: hostcmd.Request{
			Launch:     exec.HostLaunch("allowed after refused detach"),
			ProjectDir: rootDir,
			Stages:     []exec.Stage{{Name: "sleep", Args: []string{"10"}}},
		},
	})
	testutil.FailErr(t, "StartPipeline after refused detach", err)
}

type failingRootStopSessions struct {
	projectcontrol.Sessions
	sessions []*wire.Session
}

func (s *failingRootStopSessions) List(context.Context) ([]*wire.Session, error) {
	return s.sessions, nil
}

type failingRootStops struct{ err error }

func (f failingRootStops) Abort(context.Context, string, string) error { return f.err }

type noopRootStatus struct{}

func (noopRootStatus) PublishIdle(context.Context, string, wire.SessionIdleDisposition) {}

func TestHandleDetachProjectRootFailedStopReturnsStructuredErrorNot500(t *testing.T) {
	registry := projecttest.NewRegistry(t)
	rootDir := t.TempDir()
	created, err := registry.Create(t.Context(), project.CreateParams{
		Roots: []project.AttachRootParams{{Path: rootDir, Label: "Work"}},
	})
	testutil.FailErr(t, "create project", err)
	rootID := created.Roots[0].ID

	sessions := &failingRootStopSessions{
		sessions: []*wire.Session{{
			ID:              "sess-stuck",
			ProjectID:       created.ID,
			WorkspaceRootID: rootID,
			Title:           "Stuck Chat",
			Status:          wire.SessionStatusBusy,
		}},
	}
	pc := projectcontrol.New(sessions, nil, failingRootStops{err: errors.New("stop refused")}, noopRootStatus{}, nil, nil, nil, nil)
	pc.SetProjects(registry)

	resp := &httpio.Responder{}
	projects := &Projects{
		Registry:     registry,
		MutationGate: project.NewMutationGate(),
		responses:    resp,
	}
	roots := &Roots{
		Projects:     projects,
		Registry:     registry,
		MutationGate: projects.MutationGate,
		Sessions:     &session.Host{ProjectControl: pc},
		responses:    resp,
		sourceEditor: &editoradmin.Handler{},
		sourceWatch:  &sourceapi.Watch{},
	}

	router := chi.NewRouter()
	router.Delete("/v1/projects/{id}/roots/{root_id}", roots.HandleDetachProjectRoot)

	// Guarded detach returns digest.
	w1 := httptest.NewRecorder()
	router.ServeHTTP(w1, httptest.NewRequestWithContext(t.Context(), http.MethodDelete, "/v1/projects/"+created.ID+"/roots/"+rootID, nil))
	if w1.Code != http.StatusConflict {
		t.Fatalf("guarded detach status = %d, want 409; body=%s", w1.Code, w1.Body.String())
	}
	var busy wire.ErrorResponse
	testutil.FailErr(t, "decode root_busy", json.Unmarshal(w1.Body.Bytes(), &busy))
	digest, _ := busy.Details["dependents_digest"].(string)

	// Forced detach with valid digest when chat stop fails returns structured 409 (not 500) with code and chat name.
	w2 := httptest.NewRecorder()
	router.ServeHTTP(w2, httptest.NewRequestWithContext(t.Context(), http.MethodDelete, "/v1/projects/"+created.ID+"/roots/"+rootID+"?force=true&dependents_digest="+digest, nil))
	if w2.Code != http.StatusConflict {
		t.Fatalf("failed forced detach status = %d, want 409 structured error; body=%s", w2.Code, w2.Body.String())
	}
	var stopErrResp wire.ErrorResponse
	testutil.FailErr(t, "decode stop failure", json.Unmarshal(w2.Body.Bytes(), &stopErrResp))
	if stopErrResp.Code != wire.ApiErrorCodeProjectBusy || !strings.Contains(stopErrResp.Message, "Stuck Chat") {
		t.Fatalf("failed forced detach response = %+v, want project_busy naming Stuck Chat", stopErrResp)
	}
}
