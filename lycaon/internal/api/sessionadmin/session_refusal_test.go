package sessionadmin

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/lycaon/lycaon/internal/api/httpio"
	"github.com/lycaon/lycaon/internal/people"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/project/projecttest"
	"github.com/lycaon/lycaon/internal/session/chats"
	"github.com/lycaon/lycaon/internal/session/checkpointcontrol"
	"github.com/lycaon/lycaon/internal/session/naming"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/sourceledger"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/apitestdeps"
	"github.com/lycaon/lycaon/internal/usernotice"
	"github.com/lycaon/lycaon/internal/worker"
	wire "github.com/lycaon/lycaon/pkg/api"
)

func TestSessionMutationsRejectInvalidRequestsBeforeUsingSessionServices(t *testing.T) {
	responses := &httpio.Responder{}
	lifecycle := &Lifecycle{responses: responses}
	rewind := &Rewind{responses: responses}
	id := "123e4567-e89b-12d3-a456-426614174000"
	cases := []struct {
		name, body string
		handler    http.HandlerFunc
		code       wire.ApiErrorCode
	}{
		{"patch no field", "{}", lifecycle.HandleUpdateSession, wire.ApiErrorCodeInvalidRequest},
		{"patch two fields", `{"title":"Title","pinned":true}`, lifecycle.HandleUpdateSession, wire.ApiErrorCodeInvalidRequest},
		{"negative pin", `{"pin_position":0}`, lifecycle.HandleUpdateSession, wire.ApiErrorCodeInvalidRequest},
		{"rewind operation", "{}", rewind.HandleRewindSession, wire.ApiErrorCodeInvalidRequest},
		{"rewind message", `{"operation_id":"` + id + `"}`, rewind.HandleRewindSession, wire.ApiErrorCodeInvalidRequest},
		{"rewind digest", `{"operation_id":"` + id + `","message_id":"` + id + `"}`, rewind.HandleRewindSession, wire.ApiErrorCodeInvalidRequest},
		{"rewind mode", `{"operation_id":"` + id + `","message_id":"` + id + `","plan_digest":"digest","mode":"unsupported"}`, rewind.HandleRewindSession, wire.ApiErrorCodeRewindModeUnsupported},
		{"rewind preview", "{}", rewind.HandlePreviewSessionRewind, wire.ApiErrorCodeInvalidRequest},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodPost, "/v1/sessions/session", strings.NewReader(tc.body))
			req.Header.Set("Content-Type", "application/json")
			tc.handler(rec, req)
			assertSessionRefusal(t, rec, tc.code)
		})
	}
}

func TestSessionRefusalsPreserveWrappedDomainFailureCodes(t *testing.T) {
	responses := &httpio.Responder{}
	lifecycle := &Lifecycle{responses: responses}
	rewind := &Rewind{responses: responses}
	cases := []struct {
		failure error
		code    wire.ApiErrorCode
		rewind  bool
	}{
		{naming.ErrInvalidDisplayTitle, wire.ApiErrorCodeInvalidRequest, false},
		{chats.ErrWorkerChildLifecycle, wire.ApiErrorCodeInvalidRequest, false},
		{store.ErrSessionArchived, wire.ApiErrorCodeSessionArchived, false},
		{store.ErrSessionNotPinned, wire.ApiErrorCodeSessionNotPinned, false},
		{chats.ErrSessionBusy, wire.ApiErrorCodeSessionNotIdle, false},
		{chats.ErrSessionWorktreeBound, wire.ApiErrorCodeWorktreeAlreadyBound, false},
		{store.ErrSessionNotFound, wire.ApiErrorCodeSessionNotFound, false},
		{&sourceledger.RewindBlockedError{}, wire.ApiErrorCodeRewindBlocked, true},
		{checkpointcontrol.ErrRewindPlanChanged, wire.ApiErrorCodeRewindPlanChanged, true},
		{checkpointcontrol.ErrSessionNotIdle, wire.ApiErrorCodeSessionNotIdle, true},
		{checkpointcontrol.ErrRewindAnchorIneligible, wire.ApiErrorCodeRewindAnchorIneligible, true},
		{checkpointcontrol.ErrRewindAnchorNotFound, wire.ApiErrorCodeRewindAnchorNotFound, true},
		{checkpointcontrol.ErrRewindOperationConflict, wire.ApiErrorCodeIdempotencyConflict, true},
		{store.ErrSessionNotFound, wire.ApiErrorCodeSessionNotFound, true},
	}
	for _, tc := range cases {
		t.Run(string(tc.code)+fmt.Sprint(tc.rewind), func(t *testing.T) {
			rec := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodPost, "/v1/sessions/session", nil)
			wrapped := fmt.Errorf("operation failed: %w", tc.failure)
			if tc.rewind {
				rewind.writeRewindError(rec, req, wrapped)
			} else {
				lifecycle.writeSessionLifecycleError(rec, req, wrapped)
			}
			assertSessionRefusal(t, rec, tc.code)
		})
	}
}

// The notice names what a person can stop: the turn, or the work that outlives it.
func TestRewindRefusalNamesWhatIsStillRunning(t *testing.T) {
	cfg, err := usernotice.LoadNoticeDir(filepath.Join("..", "..", "..", "config", "packs", "painted-wolf", "platform", "host", "user-notices"))
	testutil.FailErr(t, "load user notices", err)
	rewind := &Rewind{responses: &httpio.Responder{Notices: usernotice.NewCatalog(cfg)}}
	refusal := func(failure error) wire.ErrorResponse {
		rec := httptest.NewRecorder()
		rewind.writeRewindError(rec, httptest.NewRequest(http.MethodPost, "/v1/sessions/session/rewind", nil), fmt.Errorf("rewind: %w", failure))
		assertSessionRefusal(t, rec, wire.ApiErrorCodeSessionNotIdle)
		var response wire.ErrorResponse
		testutil.FailErr(t, "decode refusal", json.Unmarshal(rec.Body.Bytes(), &response))
		return response
	}
	turn, workers := refusal(checkpointcontrol.ErrSessionNotIdle), refusal(checkpointcontrol.ErrWorkersInFlight)
	if turn.Details["blocker"] != nil || workers.Details["blocker"] != httpio.BlockerActiveWork {
		t.Fatalf("blockers = %v and %v", turn.Details, workers.Details)
	}
	bound := rewind.responses.ErrorResponse(wire.ApiErrorCodeSessionNotIdle, map[string]any{"blocker": httpio.BlockerBoundElsewhere}, "")
	if turn.Message == workers.Message || turn.Message == bound.Message || workers.Message == bound.Message {
		t.Fatalf("different blockers read the same: %q, %q, %q", turn.Message, workers.Message, bound.Message)
	}
}

func assertSessionRefusal(t *testing.T, rec *httptest.ResponseRecorder, want wire.ApiErrorCode) {
	t.Helper()
	var response wire.ErrorResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &response); err != nil {
		testutil.FailErr(t, "decode session refusal", err)
	}
	if response.Code != want || rec.Code != want.HTTPStatus() {
		t.Fatalf("status=%d code=%s want=%s", rec.Code, response.Code, want)
	}
}

func TestUnavailableWorkerNavigationClearsStaleCandidatesWithoutMutatingInput(t *testing.T) {
	refs := []wire.NavigationReference{{Status: wire.NavigationAmbiguous, Deleted: true, Candidates: []wire.NavigationTarget{{WorkerID: "old"}}}}
	nav := &Navigation{}
	out := nav.ResolveNavigationJob(t.Context(), people.Person{}, "", &project.Project{ID: "project"}, "unavailable-worker", refs)
	if len(out) != 1 || out[0].Status != wire.NavigationUnavailable || out[0].Deleted || out[0].WorkerID != "unavailable-worker" || out[0].Candidates != nil {
		t.Fatalf("unavailable navigation=%+v", out)
	}
	if refs[0].Status != wire.NavigationAmbiguous || !refs[0].Deleted || len(refs[0].Candidates) != 1 {
		t.Fatal("refusal mutated stored references")
	}
}

func TestAdmittedSessionMutationsRetainMissingChatRefusal(t *testing.T) {
	deps := apitestdeps.Deps{}
	apitestdeps.Fill(t, &deps)
	lifecycle := &Lifecycle{Sessions: deps.Sessions, responses: &httpio.Responder{Logger: slog.New(slog.DiscardHandler)}}
	for _, body := range []string{`{"title":"Valid title"}`, `{"archived":true}`, `{"pinned":true}`, `{"pin_position":1}`} {
		req := httptest.NewRequest(http.MethodPatch, "/v1/sessions/missing", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		route := chi.NewRouteContext()
		route.URLParams.Add("id", "missing")
		req = req.WithContext(context.WithValue(req.Context(), chi.RouteCtxKey, route))
		rec := httptest.NewRecorder()
		lifecycle.HandleUpdateSession(rec, req)
		assertSessionRefusal(t, rec, wire.ApiErrorCodeSessionNotFound)
	}
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodDelete, "/v1/sessions/missing", nil)
	route := chi.NewRouteContext()
	route.URLParams.Add("id", "missing")
	req = req.WithContext(context.WithValue(req.Context(), chi.RouteCtxKey, route))
	lifecycle.HandleDeleteSession(rec, req)
	assertSessionRefusal(t, rec, wire.ApiErrorCodeSessionNotFound)
}

func TestSessionReadsAndAbortRefuseMissingChatBeforeProjection(t *testing.T) {
	deps := apitestdeps.Deps{}
	apitestdeps.Fill(t, &deps)
	responses := &httpio.Responder{Logger: slog.New(slog.DiscardHandler)}
	bootstrap := &Bootstrap{SessionStore: deps.Store.Sessions, responses: responses}
	transcript := &Transcript{SessionStore: deps.Store.Sessions, Invocations: deps.Invocations, responses: responses}
	lifecycle := &Lifecycle{Sessions: deps.Sessions, responses: responses}
	navigation := &Navigation{SessionStore: deps.Store.Sessions, responses: responses}
	for _, tc := range []struct {
		handle http.HandlerFunc
		body   string
	}{{bootstrap.HandleSessionBootstrap, ""}, {transcript.HandleMarkSessionSeen, ""}, {transcript.HandleGetCommandProgramReceipt, ""}, {lifecycle.HandleAbortSession, ""}, {navigation.HandleResolveMessageNavigation, `{"message_id":"missing","content_sha256":"` + strings.Repeat("a", 64) + `"}`}} {
		req := httptest.NewRequest(http.MethodPost, "/v1/sessions/missing", strings.NewReader(tc.body))
		req.Header.Set("Content-Type", "application/json")
		route := chi.NewRouteContext()
		route.URLParams.Add("id", "missing")
		req = req.WithContext(context.WithValue(req.Context(), chi.RouteCtxKey, route))
		rec := httptest.NewRecorder()
		tc.handle(rec, req)
		assertSessionRefusal(t, rec, wire.ApiErrorCodeSessionNotFound)
	}
	p, err := projecttest.CreateWithRoot(t.Context(), deps.Projects, t.TempDir())
	testutil.FailErr(t, "create session project", err)
	sess, err := deps.Store.Sessions.CreateWithStatus(t.Context(), wire.CreateSessionRequest{ProjectID: p.ID, Posture: wire.SessionPostureBuild}, p.ID, wire.SessionStatusIdle)
	testutil.FailErr(t, "create session for program receipt refusal", err)
	for _, tc := range []struct {
		target      string
		invocations any
		wantStatus  int
	}{
		{"/v1/sessions/" + sess.ID + "/programs/missing", nil, http.StatusInternalServerError},
		{"/v1/sessions/" + sess.ID + "/programs/missing?limit=0", deps.Invocations, http.StatusBadRequest},
		{"/v1/sessions/" + sess.ID + "/programs/missing", deps.Invocations, http.StatusNotFound},
	} {
		req := httptest.NewRequest(http.MethodGet, tc.target, nil)
		route := chi.NewRouteContext()
		route.URLParams.Add("id", sess.ID)
		route.URLParams.Add("program_id", "missing")
		req = req.WithContext(context.WithValue(req.Context(), chi.RouteCtxKey, route))
		rec := httptest.NewRecorder()
		(&Transcript{SessionStore: deps.Store.Sessions, Invocations: deps.Invocations, responses: responses}).HandleGetCommandProgramReceipt(rec, req)
		if tc.invocations == nil {
			rec = httptest.NewRecorder()
			(&Transcript{SessionStore: deps.Store.Sessions, responses: responses}).HandleGetCommandProgramReceipt(rec, req)
		}
		if rec.Code != tc.wantStatus {
			t.Fatalf("target=%s status=%d want=%d", tc.target, rec.Code, tc.wantStatus)
		}
		if tc.wantStatus == http.StatusNotFound {
			assertSessionRefusal(t, rec, wire.ApiErrorCodeCommandProgramNotFound)
		}
	}
	workers, checkpoints, err := bootstrap.sessionBootstrapWorkersAndCheckpoints(t.Context(), "project", "session")
	if err != nil || workers == nil || checkpoints == nil || len(workers) != 0 || len(checkpoints) != 0 {
		t.Fatalf("optional bootstrap services invented work: workers=%v checkpoints=%v err=%v", workers, checkpoints, err)
	}
}

// A chat still opens when one of its stored worker jobs cannot be read.
func TestSessionBootstrapOpensWithOneDamagedWorkerJob(t *testing.T) {
	deps := apitestdeps.Deps{}
	apitestdeps.Fill(t, &deps)
	p, err := projecttest.CreateWithRoot(t.Context(), deps.Projects, t.TempDir())
	testutil.FailErr(t, "create session project", err)
	sess, err := deps.Store.Sessions.CreateWithStatus(t.Context(), wire.CreateSessionRequest{ProjectID: p.ID, Posture: wire.SessionPostureBuild}, p.ID, wire.SessionStatusIdle)
	testutil.FailErr(t, "create session", err)
	services := worker.NewSQLServices(deps.Database, 4)
	q := services.Queue
	badJob, err := q.EnqueueWithProjectID(t.Context(), p.ID, wire.WorkerTask{
		ParentSessionID: sess.ID, ProjectID: p.ID,
		AgentType: "implementer", Prompt: "bad", Brief: "Bad", ExecutionTarget: wire.ExecutionTargetLocal,
	})
	testutil.FailErr(t, "enqueue bad job", err)
	goodJob, err := q.EnqueueWithProjectID(t.Context(), p.ID, wire.WorkerTask{
		ParentSessionID: sess.ID, ProjectID: p.ID,
		AgentType: "implementer", Prompt: "good", Brief: "Good", ExecutionTarget: wire.ExecutionTargetLocal,
	})
	testutil.FailErr(t, "enqueue good job", err)
	_, err = deps.Database.ExecContext(t.Context(), `UPDATE worker_jobs SET result_json = '[]' WHERE id = ?`, badJob)
	testutil.FailErr(t, "damage bad job", err)

	bootstrap := &Bootstrap{Tasks: services.Tasks}
	workers, checkpoints, err := bootstrap.sessionBootstrapWorkersAndCheckpoints(t.Context(), p.ID, sess.ID)
	testutil.FailErr(t, "session bootstrap with damaged worker job", err)
	unreadable := map[string]bool{}
	for _, w := range workers {
		unreadable[w.ID] = w.WorkspaceKind == wire.WorkerWorkspaceKindUnreadable
	}
	if want := map[string]bool{badJob: true, goodJob: false}; !maps.Equal(unreadable, want) || len(checkpoints) != 0 {
		t.Fatalf("workers=%+v checkpoints=%+v, want unreadable %v", workers, checkpoints, want)
	}
}
