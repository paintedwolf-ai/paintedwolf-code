package extensionadmin

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/api/httpio"
	"github.com/lycaon/lycaon/internal/commandinvoke"
	"github.com/lycaon/lycaon/internal/contribution"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/session"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/session/submissions"
	"github.com/lycaon/lycaon/internal/testutil"
	wire "github.com/lycaon/lycaon/pkg/api"
)

// memoryReceipts is an invocation receipt store that counts its use.
type memoryReceipts struct {
	mu       sync.Mutex
	receipts map[string]commandinvoke.Receipt
	loads    int
	saves    int
}

func (m *memoryReceipts) Load(_ context.Context, id string) (commandinvoke.Receipt, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.loads++
	r, ok := m.receipts[id]
	return r, ok, nil
}

func (m *memoryReceipts) Save(_ context.Context, r commandinvoke.Receipt) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.saves++
	m.receipts[r.OperationID] = r
	return nil
}

func (m *memoryReceipts) counts() (int, int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.loads, m.saves
}

type knownProjects struct {
	project.Registry
	projects map[string]*project.Project
}

func (k knownProjects) Get(_ context.Context, id string) (*project.Project, error) {
	if p, ok := k.projects[id]; ok {
		return p, nil
	}
	return nil, project.ErrNotFound
}

type knownSessions map[string]*wire.Session

func (k knownSessions) Get(_ context.Context, id string) (*wire.Session, error) {
	if s, ok := k[id]; ok {
		return s, nil
	}
	return nil, store.ErrSessionNotFound
}

func (knownSessions) GetWorktreeBinding(context.Context, string) (*store.WorktreeBinding, bool, error) {
	return nil, false, nil
}

func (knownSessions) ResolveEffectiveMode(context.Context, string) (store.RootAuthority, error) {
	return store.RootAuthority{}, nil
}

// A stored invocation replays only for the route and scope that recorded it:
// the exact retry returns the recorded response without running the command
// again, and the same operation id on the other route, another scope or other
// arguments is an idempotency conflict. Unknown scopes are refused before any
// receipt is read.
func TestInvokeReplayIsBoundToItsRouteAndScope(t *testing.T) {
	commandID := contribution.ID{Provider: "acme/reviewer", Name: "go-home"}
	ours := &project.Project{ID: "project-a"}
	other := &project.Project{ID: "project-b"}
	chat := &wire.Session{ID: "chat-a", ProjectID: ours.ID, WorkspacePath: t.TempDir()}
	req := wire.CommandInvokeRequest{OperationID: uuid.NewString(), FrameRevision: "frame-1", Args: map[string]any{"target": "home"}}
	recorded := wire.CommandInvokeResponse{Status: "completed", FrameRevision: "frame-1", UIEffect: &wire.CommandUIEffect{Kind: "navigate", Destination: "home"}}
	digest, err := commandinvoke.RequestDigest(string(wire.ContributionInvocationProject), ours.ID, commandID.String(), req)
	testutil.FailErr(t, "digest", err)
	encoded, err := commandinvoke.EncodeResponse(http.StatusOK, recorded)
	testutil.FailErr(t, "encode", err)
	receipts := &memoryReceipts{receipts: map[string]commandinvoke.Receipt{
		req.OperationID: {OperationID: req.OperationID, InputDigest: digest, ResponseJSON: encoded},
	}}
	// No contribution source is wired: reaching command execution would panic.
	s := &Execution{
		responses: &httpio.Responder{Logger: slog.New(slog.DiscardHandler)},
		Projects:  knownProjects{projects: map[string]*project.Project{ours.ID: ours, other.ID: other}},
		Store:     knownSessions{chat.ID: chat},
		Sessions:  &session.Host{Submissions: &submissions.Service{}},
		Runtime:   ContributionRuntime{Receipts: receipts},
	}
	invoke := func(handle http.HandlerFunc, id string, body wire.CommandInvokeRequest) *httptest.ResponseRecorder {
		t.Helper()
		data, err := json.Marshal(body)
		testutil.FailErr(t, "encode request", err)
		r := httptest.NewRequest(http.MethodPost, "/invoke", strings.NewReader(string(data)))
		r.Header.Set("Content-Type", "application/json")
		routeCtx := chi.NewRouteContext()
		routeCtx.URLParams.Add("id", id)
		routeCtx.URLParams.Add("command_id", url.PathEscape(commandID.String()))
		rec := httptest.NewRecorder()
		handle(rec, r.WithContext(context.WithValue(r.Context(), chi.RouteCtxKey, routeCtx)))
		return rec
	}
	refusal := func(name string, rec *httptest.ResponseRecorder, want wire.ApiErrorCode) {
		t.Helper()
		var out wire.ErrorResponse
		testutil.FailErr(t, "decode "+name, json.Unmarshal(rec.Body.Bytes(), &out))
		if out.Code != want || rec.Code != want.HTTPStatus() {
			t.Errorf("%s answered %d %s, want %s", name, rec.Code, rec.Body.String(), want)
		}
	}

	refusal("unknown project", invoke(s.HandleInvokeProjectCommand, "project-missing", req), wire.ApiErrorCodeProjectNotFound)
	refusal("unknown session", invoke(s.HandleInvokeSessionCommand, "chat-missing", req), wire.ApiErrorCodeSessionNotFound)
	if loads, _ := receipts.counts(); loads != 0 {
		t.Fatalf("unknown scopes read %d receipts", loads)
	}

	rec := invoke(s.HandleInvokeProjectCommand, ours.ID, req)
	var replayed wire.CommandInvokeResponse
	testutil.FailErr(t, "decode replay", json.Unmarshal(rec.Body.Bytes(), &replayed))
	if rec.Code != http.StatusOK || replayed.UIEffect == nil || *replayed.UIEffect != *recorded.UIEffect || replayed.FrameRevision != recorded.FrameRevision {
		t.Fatalf("exact retry answered %d %s, want the recorded response", rec.Code, rec.Body.String())
	}

	changed := req
	changed.Args = map[string]any{"target": "settings"}
	refusal("session route", invoke(s.HandleInvokeSessionCommand, chat.ID, req), wire.ApiErrorCodeIdempotencyConflict)
	refusal("other project", invoke(s.HandleInvokeProjectCommand, other.ID, req), wire.ApiErrorCodeIdempotencyConflict)
	refusal("other arguments", invoke(s.HandleInvokeProjectCommand, ours.ID, changed), wire.ApiErrorCodeIdempotencyConflict)
	if loads, saves := receipts.counts(); loads != 4 || saves != 0 {
		t.Fatalf("replays read %d and wrote %d receipts, want four reads and no writes", loads, saves)
	}
}

// The route runs the host-executed effects it can complete itself and refuses
// every other compiled kind before any executor runs: a kind Den executes, an
// operation that did not resolve to the action it names, and a kind outside
// the declared vocabulary. A refusal is unhandled, so no receipt is stored.
func TestExecuteCommandRefusesKindsWithoutARouteExecutor(t *testing.T) {
	s := &Execution{responses: &httpio.Responder{Logger: slog.New(slog.DiscardHandler)}}
	run := func(kind wire.ContributionActionKind) (*httptest.ResponseRecorder, int, wire.CommandInvokeResponse, bool) {
		rec := httptest.NewRecorder()
		in := commandinvoke.Input{Resolved: contribution.ResolvedCommand{Action: contribution.Action{
			Kind: kind, Text: "draft", Destination: "home", URL: "https://example.com/docs",
		}}}
		status, body, handled := s.executeCommand(rec, httptest.NewRequest(http.MethodPost, "/invoke", nil), invokeScope{}, wire.CommandInvokeRequest{}, in)
		return rec, status, body, handled
	}
	refused := []wire.ContributionActionKind{"retired_kind"}
	effects := 0
	for _, kind := range wire.AllContributionActionKindValues() {
		switch {
		case contribution.ExecutorFor(kind) == wire.ContributionExecutorDen || kind == wire.ContributionActionOperation:
			refused = append(refused, kind)
		case contribution.InvocationScopeFor(kind) == wire.ContributionInvocationProject:
			_, status, body, handled := run(kind)
			if !handled || status != http.StatusOK || body.UIEffect == nil || body.UIEffect.Kind != string(kind) {
				t.Errorf("%s: handled=%v status=%d body=%+v, want its completed effect", kind, handled, status, body)
			}
			effects++
		default:
			// Session-scoped host executors need their services.
		}
	}
	if effects == 0 || len(refused) < 3 {
		t.Fatalf("declared vocabulary yielded %d effect kinds and refusals %v", effects, refused)
	}
	for _, kind := range refused {
		rec, status, body, handled := run(kind)
		var out wire.ErrorResponse
		testutil.FailErr(t, "decode refusal", json.Unmarshal(rec.Body.Bytes(), &out))
		if handled || status != 0 || body.Status != "" || out.Code != wire.ApiErrorCodeCommandUnavailable {
			t.Errorf("%s: handled=%v status=%d body=%+v refusal=%s, want command_unavailable before execution", kind, handled, status, body, out.Code)
		}
	}
}
