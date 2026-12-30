package extensionadmin

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/lycaon/lycaon/internal/api/httpio"
	"github.com/lycaon/lycaon/internal/catalogview"
	"github.com/lycaon/lycaon/internal/commandinvoke"
	"github.com/lycaon/lycaon/internal/configlayout"
	"github.com/lycaon/lycaon/internal/contribution"
	"github.com/lycaon/lycaon/internal/extpacks"
	"github.com/lycaon/lycaon/internal/mcp"
	"github.com/lycaon/lycaon/internal/mcp/mcptest"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/session"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/session/submissions"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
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

type allowAllAuthority struct{}

func (allowAllAuthority) Authorize(context.Context, commandinvoke.Input) error { return nil }

type ctxAwareReceipts struct {
	mu          sync.Mutex
	receipts    map[string]commandinvoke.Receipt
	failOnWrite int
	writes      int
}

func (m *ctxAwareReceipts) Load(ctx context.Context, id string) (commandinvoke.Receipt, bool, error) {
	if err := ctx.Err(); err != nil {
		return commandinvoke.Receipt{}, false, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	r, ok := m.receipts[id]
	return r, ok, nil
}

func (m *ctxAwareReceipts) Save(ctx context.Context, r commandinvoke.Receipt) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.writes++
	if m.failOnWrite > 0 && m.writes == m.failOnWrite {
		return errors.New("simulated receipt save failure")
	}
	m.receipts[r.OperationID] = r
	return nil
}

type hookConnector struct {
	base   *mcptest.Connector
	onCall func()
	calls  *atomic.Int32
}

func (h *hookConnector) Connect(ctx context.Context, entry mcp.MCPProviderEntry, opts mcp.ConnectOpts) (mcp.ProviderSession, error) {
	sess, err := h.base.Connect(ctx, entry, opts)
	if err != nil {
		return nil, err
	}
	return &hookSession{ProviderSession: sess, onCall: h.onCall, calls: h.calls}, nil
}

type hookSession struct {
	mcp.ProviderSession
	onCall func()
	calls  *atomic.Int32
}

func (h *hookSession) CallTool(ctx context.Context, name string, args map[string]any) (*sdkmcp.CallToolResult, error) {
	h.calls.Add(1)
	res, err := h.ProviderSession.CallTool(ctx, name, args)
	if h.onCall != nil {
		h.onCall()
	}
	return res, err
}

func TestInvokeCommandRunsOnceAcrossRequestCancellationAndUnfinishedReceipt(t *testing.T) {
	newExec := func(t *testing.T, receipts commandinvoke.Receipts, onCall func(), calls *atomic.Int32) (*Execution, string, string) {
		t.Helper()
		projectDir := t.TempDir()
		proj := &project.Project{
			ID:    "proj-once",
			Name:  "Once",
			Roots: []project.Root{{ID: "root-1", Label: "main", Path: projectDir}},
		}
		globalMCP := filepath.Join(t.TempDir(), "mcp.yaml")
		testutil.FailErr(t, "write mcp config", os.WriteFile(globalMCP, []byte(
			"providers:\n  - id: tracker\n    url: http://127.0.0.1:8765/mcp\n    enabled: true\n",
		), 0o600))
		conn := &hookConnector{
			base: &mcptest.Connector{
				Tools:   map[string][]*sdkmcp.Tool{"tracker": {{Name: "search_issues", Description: "search"}}},
				Results: map[string]map[string]string{"tracker": {"search_issues": "done"}},
			},
			onCall: onCall,
			calls:  calls,
		}
		mcpRT, err := mcp.NewRuntime(mcp.RuntimeOptions{
			StatePath:          t.TempDir(),
			GlobalOverridePath: globalMCP,
			Connector:          conn,
		})
		testutil.FailErr(t, "new mcp runtime", err)
		t.Cleanup(func() { _ = mcpRT.Close(context.Background()) })
		mcpRT.Tools.SetToolRegistry(tools.NewDefaultRegistry())
		testutil.FailErr(t, "load mcp catalog", mcpRT.Catalog.Load(t.Context()))
		testutil.FailErr(t, "sync mcp tools", mcpRT.Tools.SyncTools(t.Context()))

		packDir := filepath.Join(t.TempDir(), "acme-reviewer")
		testutil.FailErr(t, "mkdir pack", os.MkdirAll(filepath.Join(packDir, "contributions", "commands"), 0o755))
		testutil.FailErr(t, "mkdir reqs", os.MkdirAll(filepath.Join(packDir, "contributions", "mcp-requirements"), 0o755))
		testutil.FailErr(t, "write manifest", os.WriteFile(filepath.Join(packDir, "extension.yaml"), []byte(
			"manifest_version: 1\nid: acme/reviewer\nname: Reviewer\nversion: 1.0.0\ncompatibility:\n  extension_api: ^1.0.0\n",
		), 0o644))
		testutil.FailErr(t, "write cmd", os.WriteFile(filepath.Join(packDir, "contributions", "commands", "search.yaml"), []byte(
			"id: acme/reviewer:search\ntitle: Search\naction:\n  kind: mcp_tool\n  requirement: acme/reviewer:tracker\n  tool: search_issues\n",
		), 0o644))
		testutil.FailErr(t, "write req", os.WriteFile(filepath.Join(packDir, "contributions", "mcp-requirements", "tracker.yaml"), []byte(
			"id: acme/reviewer:tracker\nprovider_id: tracker\nrequired_tools: [search_issues]\npurpose: Tracker\n",
		), 0o644))
		man, err := extpacks.LoadManifest(packDir)
		testutil.FailErr(t, "load manifest", err)
		pc, err := extpacks.InventoryPack(extpacks.Pack{ID: "acme/reviewer", Root: extpacks.OnDisk(packDir)}, man)
		testutil.FailErr(t, "inventory pack", err)
		stock, err := extpacks.DiscoverStockContent()
		testutil.FailErr(t, "discover stock", err)
		desired := extpacks.EmptyDesired()
		desired.Packs = append(desired.Packs, extpacks.DesiredPack{ID: "acme/reviewer"})
		boot := extpacks.Resolve(t.Context(), extpacks.ResolveInput{
			Packs:   append(stock, pc),
			Desired: desired,
		})
		moduleRoot := configlayout.FindModuleRoot()
		host := &session.Host{Submissions: &submissions.Service{}}
		host.Catalog.SetCatalogViewCache(catalogview.NewCache(moduleRoot, slog.New(slog.DiscardHandler)))
		host.Catalog.Configure(moduleRoot, boot, nil)
		t.Cleanup(func() { host.Catalog.Stop() })

		responses := &httpio.Responder{Logger: slog.New(slog.DiscardHandler)}
		contribs := &Contributions{
			MCP:       mcpRT.Catalog,
			MCPCalls:  mcpRT.Calls,
			Projects:  knownProjects{projects: map[string]*project.Project{proj.ID: proj}},
			Sessions:  host,
			responses: responses,
		}
		frame, err := contribs.CaptureContributionFrame(t.Context(), proj.ID, projectDir)
		testutil.FailErr(t, "capture frame", err)
		chat := &wire.Session{ID: "chat-once", ProjectID: proj.ID, WorkspacePath: projectDir}
		exec := &Execution{
			Contributions: contribs,
			MCP:           mcpRT.Calls,
			Projects:      knownProjects{projects: map[string]*project.Project{proj.ID: proj}},
			Store:         knownSessions{chat.ID: chat},
			Sessions:      host,
			Runtime: ContributionRuntime{
				Authority: allowAllAuthority{},
				Receipts:  receipts,
			},
			responses: responses,
		}
		return exec, chat.ID, frame.Revision
	}

	postInvoke := func(t *testing.T, ctx context.Context, exec *Execution, sessionID string, body wire.CommandInvokeRequest) *httptest.ResponseRecorder {
		t.Helper()
		data, err := json.Marshal(body)
		testutil.FailErr(t, "marshal request", err)
		r := httptest.NewRequest(http.MethodPost, "/invoke", strings.NewReader(string(data))).WithContext(ctx)
		r.Header.Set("Content-Type", "application/json")
		routeCtx := chi.NewRouteContext()
		routeCtx.URLParams.Add("id", sessionID)
		routeCtx.URLParams.Add("command_id", url.PathEscape("acme/reviewer:search"))
		rec := httptest.NewRecorder()
		exec.HandleInvokeSessionCommand(rec, r.WithContext(context.WithValue(r.Context(), chi.RouteCtxKey, routeCtx)))
		return rec
	}

	t.Run("cancelled_request_still_persists_receipt_and_runs_tool_once", func(t *testing.T) {
		var calls atomic.Int32
		receipts := &ctxAwareReceipts{receipts: map[string]commandinvoke.Receipt{}}
		reqCtx, cancel := context.WithCancel(t.Context())
		defer cancel()
		exec, sessionID, frameRev := newExec(t, receipts, cancel, &calls)
		req := wire.CommandInvokeRequest{OperationID: uuid.NewString(), FrameRevision: frameRev}

		_ = postInvoke(t, reqCtx, exec, sessionID, req)
		retry := postInvoke(t, t.Context(), exec, sessionID, req)
		if calls.Load() != 1 {
			t.Fatalf("tool called %d times, want 1", calls.Load())
		}
		if retry.Code != http.StatusOK {
			t.Fatalf("retry status = %d body = %s, want 200 replay", retry.Code, retry.Body.String())
		}
	})

	t.Run("unfinished_receipt_reports_unknown_outcome_without_rerunning", func(t *testing.T) {
		var calls atomic.Int32
		receipts := &ctxAwareReceipts{receipts: map[string]commandinvoke.Receipt{}, failOnWrite: 2}
		exec, sessionID, frameRev := newExec(t, receipts, nil, &calls)
		req := wire.CommandInvokeRequest{OperationID: uuid.NewString(), FrameRevision: frameRev}

		first := postInvoke(t, t.Context(), exec, sessionID, req)
		if first.Code < 500 {
			t.Fatalf("first call with failed final save answered %d %s, want 5xx", first.Code, first.Body.String())
		}
		retry := postInvoke(t, t.Context(), exec, sessionID, req)
		if calls.Load() != 1 {
			t.Fatalf("tool called %d times after unfinished receipt, want 1", calls.Load())
		}
		var out wire.ErrorResponse
		testutil.FailErr(t, "decode unknown outcome", json.Unmarshal(retry.Body.Bytes(), &out))
		if out.Code != wire.ApiErrorCodeIdempotencyConflict {
			t.Fatalf("retry code = %q (status %d body %s), want %q", out.Code, retry.Code, retry.Body.String(), wire.ApiErrorCodeIdempotencyConflict)
		}
	})
}
