package hostcontracts

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	hostapi "github.com/lycaon/lycaon/internal/api"
	contractfixture "github.com/lycaon/lycaon/internal/api/contractfixture"
	"github.com/lycaon/lycaon/internal/board"
	"github.com/lycaon/lycaon/internal/cost"
	"github.com/lycaon/lycaon/internal/cost/costtest"
	"github.com/lycaon/lycaon/internal/llm"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/project/projecttest"
	"github.com/lycaon/lycaon/internal/session"
	"github.com/lycaon/lycaon/internal/session/store/storetest"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/testdbseed"
	repotest "github.com/lycaon/lycaon/internal/testsetup/repoinfo"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools/toolstest"
	"github.com/lycaon/lycaon/internal/worker/workertest"
	wire "github.com/lycaon/lycaon/pkg/api"
)

type stubBoardWorkflowRuns struct {
	bySession map[string]*wire.WorkflowRun
}

func (s stubBoardWorkflowRuns) ActiveBySession(_ context.Context, sessionID string) (*wire.WorkflowRun, error) {
	return s.bySession[sessionID], nil
}

func (stubBoardWorkflowRuns) AttachRunUI(context.Context, *wire.WorkflowRun) error { return nil }

func TestBoardRequiresProjectID(t *testing.T) {
	sessionFixture := storetest.New(t)

	dir := t.TempDir()
	reg := project.NewSQLRegistry(sessionFixture.DB())
	p, err := projecttest.CreateWithRoot(t.Context(), reg, dir)
	testutil.FailErr(t, "reg.Open failed", err)

	sessionStore := sessionFixture
	coord, err := sessionStore.Sessions.Create(t.Context(), wire.CreateSessionRequest{ProjectID: p.ID, Posture: wire.SessionPostureBuild}, p.ID)
	testutil.FailErr(t, "create coordinator session", err)
	other, err := sessionStore.Sessions.Create(t.Context(), wire.CreateSessionRequest{ProjectID: p.ID, Posture: wire.SessionPostureBuild}, p.ID)
	testutil.FailErr(t, "create foreign coordinator session", err)
	queue, tasks := workertest.OnDatabase(t, sessionFixture.DB(), 2)
	snap := &board.SnapshotBuilder{
		Tasks: tasks,
		Repo:  repotest.NewProvider(t),
		NamedWorkers: func(_ context.Context, sessionID string) ([]wire.BoardWorker, error) {
			if sessionID != coord.ID {
				return nil, nil
			}
			return []wire.BoardWorker{{
				Name:      "scout-1",
				AgentType: "implementer",
			}}, nil
		},
		Workflow: &board.WorkflowRunSource{
			Runs: stubBoardWorkflowRuns{bySession: map[string]*wire.WorkflowRun{
				coord.ID: {ID: "wf-board-1", SessionID: coord.ID, Status: wire.WorkflowRunStatusRunning},
			}},
			Presentation: stubBoardWorkflowRuns{},
		},
	}
	_, err = queue.Enqueue(t.Context(), wire.WorkerTask{
		ID:              "w-board-1",
		ParentSessionID: coord.ID,
		ProjectID:       p.ID,
		WorkspacePath:   project.PrimaryRootPath(p),
		AgentType:       "implementer",
		Prompt:          "implement feature",
		Brief:           "implement feature",
		Status:          wire.WorkerStatusRunning,
	})
	testutil.FailErr(t, "enqueue worker", err)
	_, err = queue.Enqueue(t.Context(), wire.WorkerTask{
		ID:              "w-board-foreign",
		ParentSessionID: other.ID,
		ProjectID:       p.ID,
		WorkspacePath:   project.PrimaryRootPath(p),
		AgentType:       "implementer",
		Prompt:          "foreign feature",
		Brief:           "foreign feature",
		Status:          wire.WorkerStatusRunning,
	})
	testutil.FailErr(t, "enqueue foreign worker", err)

	srv := hostapi.NewServer(contractfixture.RequiredTestDeps(t, hostapi.Dependencies{Core: hostapi.CoreDependencies{
		Store: sessionStore, Projects: reg}, Workflow: hostapi.WorkflowDependencies{
		Workers: queue, Tasks: tasks, Board: snap}}), nil, hostapi.TestAPIToken)
	contractfixture.StopBackgroundOnCleanup(t, srv)

	req := contractfixture.NewAuthedRequest(http.MethodGet, "/v1/projects/"+p.ID+"/board?session_id="+coord.ID+"&detail_level=forensic", nil)
	w := httptest.NewRecorder()
	srv.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d body = %s", w.Code, w.Body.String())
	}
	var view wire.BoardView
	testutil.FailErr(t, "decode board", json.Unmarshal(w.Body.Bytes(), &view))
	if view.SessionID != coord.ID {
		t.Fatalf("board is for session %q, want %q", view.SessionID, coord.ID)
	}
	if view.ForensicWorkers == nil || len(view.ForensicWorkers.Tasks) != 1 || view.ForensicWorkers.Tasks[0].ID != "w-board-1" {
		t.Fatalf("forensic workers = %+v, want only w-board-1 (excluding foreign session worker)", view.ForensicWorkers)
	}

	for _, level := range wire.AllBoardDetailLevelValues() {
		t.Run("detail_level="+string(level), func(t *testing.T) {
			lReq := contractfixture.NewAuthedRequest(http.MethodGet, "/v1/projects/"+p.ID+"/board?session_id="+coord.ID+"&detail_level="+string(level), nil)
			lRec := httptest.NewRecorder()
			srv.ServeHTTP(lRec, lReq)
			if lRec.Code != http.StatusOK {
				t.Fatalf("detail_level=%s status = %d body = %s", level, lRec.Code, lRec.Body.String())
			}
			var lv wire.BoardView
			testutil.FailErr(t, "decode board", json.Unmarshal(lRec.Body.Bytes(), &lv))
			if lv.DetailLevel != level {
				t.Fatalf("detail_level = %q, want %q", lv.DetailLevel, level)
			}
			if level == wire.BoardDetailLevelStatus {
				if len(lv.Workers) != 0 || lv.ActiveWorkflowRun != nil {
					t.Fatalf("status level should omit workers and active workflow, got workers=%+v wf=%+v", lv.Workers, lv.ActiveWorkflowRun)
				}
			} else {
				if len(lv.Workers) != 1 || lv.Workers[0].Name != "scout-1" {
					t.Fatalf("%s level workers = %+v, want scout-1", level, lv.Workers)
				}
				if lv.ActiveWorkflowRun == nil || lv.ActiveWorkflowRun.ID != "wf-board-1" {
					t.Fatalf("%s level active workflow = %+v, want wf-board-1", level, lv.ActiveWorkflowRun)
				}
			}
			if level == wire.BoardDetailLevelForensic {
				if lv.ForensicWorkers == nil || len(lv.ForensicWorkers.Tasks) != 1 {
					t.Fatalf("forensic level missing forensic workers: %+v", lv.ForensicWorkers)
				}
			} else if lv.ForensicWorkers != nil {
				t.Fatalf("%s level unexpectedly included forensic workers: %+v", level, lv.ForensicWorkers)
			}
		})
	}

	badReq := contractfixture.NewAuthedRequest(http.MethodGet, "/v1/projects/"+p.ID+"/board?session_id="+coord.ID+"&detail_level=bogus", nil)
	badRec := httptest.NewRecorder()
	srv.ServeHTTP(badRec, badReq)
	if badRec.Code != http.StatusBadRequest {
		t.Fatalf("invalid detail_level status = %d, want 400: %s", badRec.Code, badRec.Body.String())
	}
}

func TestBoardRequiresSessionIDMissing(t *testing.T) {
	sessionFixture := storetest.New(t)

	dir := t.TempDir()
	reg := project.NewSQLRegistry(sessionFixture.DB())
	p, err := projecttest.CreateWithRoot(t.Context(), reg, dir)
	testutil.FailErr(t, "reg.Open failed", err)

	queue, tasks := workertest.OnDatabase(t, sessionFixture.DB(), 2)
	srv := hostapi.NewServer(contractfixture.RequiredTestDeps(t, hostapi.Dependencies{Core: hostapi.CoreDependencies{
		Store: sessionFixture, Projects: reg}, Workflow: hostapi.WorkflowDependencies{
		Workers: queue, Tasks: tasks, Board: &board.SnapshotBuilder{Repo: repotest.NewProvider(t)}}}), nil, hostapi.TestAPIToken)
	contractfixture.StopBackgroundOnCleanup(t, srv)

	req := contractfixture.NewAuthedRequest(http.MethodGet, "/v1/projects/"+p.ID+"/board", nil)
	w := httptest.NewRecorder()
	srv.ServeHTTP(w, req)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("status = %d body = %s", w.Code, w.Body.String())
	}
}

func TestWorkersRequiresSessionID(t *testing.T) {
	sessionFixture := storetest.New(t)

	dir := t.TempDir()
	reg := project.NewSQLRegistry(sessionFixture.DB())
	p, err := projecttest.CreateWithRoot(t.Context(), reg, dir)
	testutil.FailErr(t, "reg.Open failed", err)

	queue, tasks := workertest.OnDatabase(t, sessionFixture.DB(), 2)
	srv := hostapi.NewServer(contractfixture.RequiredTestDeps(t, hostapi.Dependencies{Core: hostapi.CoreDependencies{
		Store: sessionFixture, Projects: reg}, Workflow: hostapi.WorkflowDependencies{
		Workers: queue, Tasks: tasks}}), nil, hostapi.TestAPIToken)
	contractfixture.StopBackgroundOnCleanup(t, srv)

	req := contractfixture.NewAuthedRequest(http.MethodGet, "/v1/workers?project_id="+p.ID, nil)
	w := httptest.NewRecorder()
	srv.ServeHTTP(w, req)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("status = %d body = %s", w.Code, w.Body.String())
	}
}

func TestCostSummaryRequiresSessionID(t *testing.T) {
	sessionFixture := storetest.New(t, testdbseed.DefaultProjectID)

	store := sessionFixture
	mock := llm.NewMockProvider(nil)
	tracker := costtest.NewTracker(t, cost.NoopPricer{})
	mgr := session.NewHost(store, session.Models{Client: mock, Provider: nil, Limits: settings.DefaultSessionLimits(), Cost: tracker}, toolstest.NewRegistry())
	sess, err := store.Sessions.Create(t.Context(), wire.CreateSessionRequest{Posture: wire.SessionPostureBuild}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session in store", err)
	if err := tracker.RecordUsage(t.Context(), cost.UsageEvent{
		SessionID:        sess.ID,
		ProviderID:       "mock",
		Model:            "mock",
		PromptTokens:     10,
		CompletionTokens: 5,
	}); err != nil {
		testutil.FailErr(t, "tracker.RecordUsage failed", err)
	}

	srv := hostapi.NewServer(contractfixture.RequiredTestDeps(t, hostapi.Dependencies{Core: hostapi.CoreDependencies{Store: store, Projects: project.NewSQLRegistry(sessionFixture.DB()), Sessions: mgr}}), nil, hostapi.TestAPIToken)
	contractfixture.StopBackgroundOnCleanup(t, srv)
	req := contractfixture.NewAuthedRequest(http.MethodGet, "/v1/cost/summary?session_id="+sess.ID, nil)
	w := httptest.NewRecorder()
	srv.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d body = %s", w.Code, w.Body.String())
	}
}
