package api

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/configdir"
	"github.com/lycaon/lycaon/internal/events"
	"github.com/lycaon/lycaon/internal/gate"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/llm"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/pathgrant"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/secretmatch"
	"github.com/lycaon/lycaon/internal/session/store/storetest"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	wire "github.com/lycaon/lycaon/pkg/api"
)

func TestHarnessControlsRegisterWithoutManualLLM(t *testing.T) {
	t.Setenv(configdir.EnvDev, "1")
	t.Setenv(configdir.EnvHarness, "1")
	srv := NewServer(requiredTestDeps(t, Dependencies{Core: CoreDependencies{Store: storetest.New(t, testdbseed.DefaultProjectID)}}), nil, "harness-test-token")

	for _, path := range []string{"/harness/overlays", "/harness/upgrade-history"} {
		fixture := httptest.NewRecorder()
		srv.ServeHTTP(fixture, httptest.NewRequest(http.MethodPost, path, nil))
		if fixture.Code != http.StatusUnauthorized {
			t.Fatalf("fixture route %s status = %d want authenticated route", path, fixture.Code)
		}
	}

	manual := httptest.NewRecorder()
	manualRequest := httptest.NewRequest(http.MethodGet, "/harness/llm/pending", nil)
	manualRequest.Header.Set("Authorization", "Bearer harness-test-token")
	srv.ServeHTTP(manual, manualRequest)
	if manual.Code != http.StatusNotFound {
		t.Fatalf("manual LLM route status = %d want absent without provider", manual.Code)
	}
}

func TestHarnessPreviewPublishesThroughProjectEventHub(t *testing.T) {
	sessionFixture := storetest.New(t)

	t.Setenv(configdir.EnvDev, "1")
	t.Setenv(configdir.EnvHarness, "1")
	projects := project.NewSQLRegistry(sessionFixture.DB())
	p, err := projects.Create(t.Context(), project.CreateParams{Draft: true, Name: "Preview fixture"})
	testutil.FailErr(t, "register preview project", err)
	sessions := sessionFixture
	sess, err := sessions.Sessions.Create(t.Context(), wire.CreateSessionRequest{}, p.ID)
	testutil.FailErr(t, "create session", err)
	hub := events.NewMemoryHub()
	eventsCh, unsubscribe, err := hub.Subscribe(t.Context(), events.Subscription{Project: p.ID, Viewer: testutil.HostOwner()})
	testutil.FailErr(t, "subscribe project events", err)
	defer unsubscribe()

	srv := NewServer(requiredTestDeps(t, Dependencies{Core: CoreDependencies{Projects: projects, Store: sessions}, Host: HostDependencies{EventPublisher: &events.Publisher{Hub: hub}}}), nil, "harness-test-token")
	payload, err := json.Marshal(wire.PreviewEvent{
		Op: wire.PreviewEventOpAttach, SessionID: sess.ID, PageID: "page-1", Seq: 1,
	})
	testutil.FailErr(t, "encode preview event", err)
	req := httptest.NewRequest(http.MethodPost, "/harness/preview", bytes.NewReader(payload))
	req.Header.Set("Authorization", "Bearer harness-test-token")
	req.Header.Set("Content-Type", "application/json")
	recorder := httptest.NewRecorder()
	srv.ServeHTTP(recorder, req)
	if recorder.Code != http.StatusOK {
		t.Fatalf("preview route status = %d body = %s", recorder.Code, recorder.Body.String())
	}
	envelope := testutil.Receive(t, "preview SSE event", eventsCh)
	if envelope.Topic != wire.EventTopicPreview {
		t.Fatalf("event topic = %q want preview", envelope.Topic)
	}
}

func TestHarnessControlsStayAbsentWithoutExplicitHarness(t *testing.T) {
	t.Setenv(configdir.EnvDev, "1")
	t.Setenv(configdir.EnvHarness, "")
	srv := NewServer(requiredTestDeps(t, Dependencies{Core: CoreDependencies{Store: storetest.New(t, testdbseed.DefaultProjectID)}}), nil, TestAPIToken)

	for _, path := range []string{"/harness/overlays", "/harness/upgrade-history"} {
		recorder := httptest.NewRecorder()
		srv.ServeHTTP(recorder, httptest.NewRequest(http.MethodPost, path, nil))
		if recorder.Code != http.StatusNotFound {
			t.Fatalf("fixture route %s status = %d want absent outside harness", path, recorder.Code)
		}
	}
}

// The seeded secret payload takes its closed facts from the surface, so a
// harness card carries what a live screen would.
func TestHarnessSecretSeedDerivesFactsFromTheSurface(t *testing.T) {
	t.Parallel()
	cases := []struct {
		surface   string
		managed   bool
		wantErr   bool
		wantKind  secretmatch.DestinationKind
		wantRedac bool
		wantBreak bool
	}{
		{"", false, false, secretmatch.DestinationModelProvider, true, false},
		{"unknown", false, true, "", false, false},
		{"model", false, true, "", false, false},
		{"web_search", false, false, secretmatch.DestinationService, true, true},
		{"fetch_url", true, false, secretmatch.DestinationService, true, true},
		{"mcp", false, false, secretmatch.DestinationService, true, true},
		{"model_request", false, false, secretmatch.DestinationModelProvider, true, false},
		{"visual_perception", true, false, secretmatch.DestinationModelProvider, true, false},
		{"terminal", false, false, secretmatch.DestinationProcess, false, false},
		{"file", true, false, secretmatch.DestinationFile, false, true},
		{"http_request", true, false, secretmatch.DestinationService, true, true},
		{"command", true, false, secretmatch.DestinationProcess, false, false},
	}
	for _, tc := range cases {
		cpReq := hitl.CheckpointRequest{ToolCallID: "call_1"}
		err := applyHarnessSecretScreen(&cpReq, harnessToolApprovalReq{
			Secret: &harnessSecretReq{Surface: tc.surface, Managed: tc.managed},
		}, "", "")
		if tc.wantErr {
			if err == nil {
				t.Errorf("%s: expected error for undeclared surface, got nil", tc.surface)
			}
			continue
		}
		testutil.FailErr(t, "applyHarnessSecretScreen "+tc.surface, err)
		screen := hitl.PayloadAs[*hitl.SecretScreen](cpReq.Payload)
		if screen == nil {
			t.Fatalf("%s: no secret payload", tc.surface)
		}
		if screen.DestinationKind != tc.wantKind {
			t.Errorf("%s: destination kind = %q, want %q", tc.surface, screen.DestinationKind, tc.wantKind)
		}
		if screen.CanRedact != tc.wantRedac || screen.RedactionBreaks != tc.wantBreak {
			t.Errorf("%s: redaction facts = (%v, %v), want (%v, %v)",
				tc.surface, screen.CanRedact, screen.RedactionBreaks, tc.wantRedac, tc.wantBreak)
		}
		if screen.Managed != tc.managed {
			t.Errorf("%s: managed = %v", tc.surface, screen.Managed)
		}
		if cpReq.Explanation == nil || cpReq.Explanation.What == "" {
			t.Errorf("%s: seeded card has no impact sentence", tc.surface)
		}
	}
}

func TestHarnessToolApprovalValidatesSecretSurfaceBoundary(t *testing.T) {
	sessionFixture := storetest.New(t)
	t.Setenv(configdir.EnvDev, "1")
	t.Setenv(configdir.EnvHarness, "1")
	projects := project.NewSQLRegistry(sessionFixture.DB())
	p, err := projects.Create(t.Context(), project.CreateParams{Draft: true, Name: "Secret surface boundary"})
	testutil.FailErr(t, "create project", err)
	sess, err := sessionFixture.Sessions.Create(t.Context(), wire.CreateSessionRequest{}, p.ID)
	testutil.FailErr(t, "create session", err)
	srv := NewServer(requiredTestDeps(t, Dependencies{Core: CoreDependencies{Projects: projects, Store: sessionFixture}}), nil, "harness-test-token")

	post := func(secret map[string]any) *httptest.ResponseRecorder {
		body, err := json.Marshal(map[string]any{
			"session_id": sess.ID,
			"command":    "printf fixture",
			"secret":     secret,
		})
		testutil.FailErr(t, "encode tool approval request", err)
		req := httptest.NewRequest(http.MethodPost, "/harness/checkpoints/tool_approval", bytes.NewReader(body))
		req.Header.Set("Authorization", "Bearer harness-test-token")
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		return rec
	}

	// Undeclared surface is rejected at the HTTP boundary without mutating the transcript.
	rejected := post(map[string]any{"surface": "model", "destination": "fixture-model"})
	if rejected.Code != http.StatusBadRequest {
		t.Fatalf("undeclared surface status = %d body = %s, want 400", rejected.Code, rejected.Body.String())
	}
	var errResp wire.ErrorResponse
	testutil.FailErr(t, "decode error response", json.Unmarshal(rejected.Body.Bytes(), &errResp))
	if errResp.Code != wire.ApiErrorCodeInvalidRequest {
		t.Fatalf("undeclared surface code = %q, want %q", errResp.Code, wire.ApiErrorCodeInvalidRequest)
	}
	msgs, err := sessionFixture.Transcript.GetMessages(t.Context(), sess.ID)
	testutil.FailErr(t, "read transcript after rejected request", err)
	if len(msgs) != 0 {
		t.Fatalf("rejected request appended %d transcript messages, want 0", len(msgs))
	}

	// Recipient with an undeclared surface or mismatched kind is also rejected with 400.
	badRecipient := post(map[string]any{
		"surface": string(secretmatch.SurfaceCommand),
		"recipients": []map[string]any{
			{"id": "bad", "label": "bad", "surface": "model", "kind": "model_provider"},
		},
	})
	if badRecipient.Code != http.StatusBadRequest {
		t.Fatalf("undeclared recipient surface status = %d body = %s, want 400", badRecipient.Code, badRecipient.Body.String())
	}

	// Declared surface and omitted surface (defaulting to model_request) both succeed.
	for _, surface := range []string{string(secretmatch.SurfaceModel), ""} {
		ok := post(map[string]any{
			"surface":     surface,
			"destination": "fixture-model",
			"rule_title":  "Fixture credential",
			"shape":       "fixture",
		})
		if ok.Code != http.StatusOK {
			t.Fatalf("surface %q status = %d body = %s, want 200", surface, ok.Code, ok.Body.String())
		}
	}
}

func TestHarnessResponsePreservesProviderStreamFailure(t *testing.T) {
	provider := llm.NewManualProvider()
	provider.SetAuto(false, "")
	stream, err := provider.Stream(t.Context(), modelcall.CompletionRequest{})
	testutil.FailErr(t, "start manual stream", err)
	pending, ok := provider.Pending(t.Context(), "", time.Second)
	if !ok {
		t.Fatal("manual request was not pending")
	}
	body, err := json.Marshal(map[string]any{
		"id": pending.ID,
		"stream_chunks": []map[string]any{
			{"content": "partial response"},
			{"error": "fixture provider disconnected", "done": true},
		},
	})
	testutil.FailErr(t, "encode failed response", err)
	server := NewServer(requiredTestDeps(t, Dependencies{Core: CoreDependencies{Store: storetest.New(t, testdbseed.DefaultProjectID)}, Harness: HarnessDependencies{ManualLLM: provider}}), nil, "harness-test-token")
	response := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodPost, "/harness/llm/respond", strings.NewReader(string(body)))
	request.Header.Set("Content-Type", "application/json")
	server.Routes.HarnessControl.handleHarnessLLMRespond(response, request)
	if response.Code != http.StatusOK {
		t.Fatalf("response = %d: %s", response.Code, response.Body.String())
	}
	first := <-stream
	if first.Content != "partial response" || first.Err != nil || first.Done {
		t.Fatalf("partial chunk = %+v", first)
	}
	last := <-stream
	if last.Err == nil || last.Err.Error() != "fixture provider disconnected" || !last.Done {
		t.Fatalf("terminal chunk = %+v", last)
	}
	if _, open := <-stream; open {
		t.Fatal("failed stream stayed open")
	}
	if _, pending := provider.Pending(t.Context(), "", 0); pending {
		t.Fatal("failed stream retained its pending request")
	}
	if err := provider.RespondWithChunks(pending.ID, "duplicate", nil, nil); err == nil {
		t.Fatal("settled failure accepted a second response")
	}
}

func manualHarnessServer(t *testing.T) (*Server, *llm.ManualProvider) {
	t.Helper()
	t.Setenv(configdir.EnvDev, "1")
	t.Setenv(configdir.EnvHarness, "1")
	provider := llm.NewManualProvider()
	provider.SetAuto(false, "")
	return NewServer(requiredTestDeps(t, Dependencies{Core: CoreDependencies{Store: storetest.New(t, testdbseed.DefaultProjectID)}, Harness: HarnessDependencies{ManualLLM: provider}}), nil, "harness-test-token"), provider
}

func manualHarnessRequest(s *Server, method, path, body string, authorized bool) *httptest.ResponseRecorder {
	request := httptest.NewRequest(method, path, strings.NewReader(body))
	request.Header.Set("Content-Type", "application/json")
	if authorized {
		request.Header.Set("Authorization", "Bearer harness-test-token")
	}
	response := httptest.NewRecorder()
	s.ServeHTTP(response, request)
	return response
}

// encodesAlike compares wire values by their encoding: a nil required array or
// map encodes empty and decodes as empty.
func encodesAlike(t *testing.T, got, want any) bool {
	t.Helper()
	gotJSON, err := json.Marshal(got)
	testutil.FailErr(t, "encode received value", err)
	wantJSON, err := json.Marshal(want)
	testutil.FailErr(t, "encode sent value", err)
	return bytes.Equal(gotJSON, wantJSON)
}

func TestHarnessManualRoutesProtectAndPreservePendingRequest(t *testing.T) {
	server, provider := manualHarnessServer(t)
	calls := []wire.ToolCall{{ID: "call-1", Name: "inspect"}}
	messages := []wire.Message{{Role: wire.MessageRoleAssistant, Content: "Inspect this", ToolCalls: calls, ToolResult: &wire.ToolResult{ToolCallID: "prior-call", Content: "observed result"}}}
	schema := map[string]any{"type": "object", "properties": map[string]any{"path": map[string]any{"type": "string"}}}
	stream, err := provider.Stream(t.Context(), modelcall.CompletionRequest{
		Model: "fixture-model", Debug: modelcall.RequestDebug{SessionID: "session-1"},
		Messages: messages, Tools: []tools.ToolMeta{{Name: "inspect", Description: "Inspect a path", ArgsSchema: schema}},
	})
	testutil.FailErr(t, "start manual request", err)
	pending, ok := provider.Pending(t.Context(), "session-1", 0)
	if !ok {
		t.Fatal("request was not pending")
	}
	for _, route := range []struct{ method, path, body string }{
		{http.MethodGet, "/harness/llm/pending", ""},
		{http.MethodPost, "/harness/llm/respond", `{"id":"` + pending.ID + `","content":"unauthorized"}`},
		{http.MethodPost, "/harness/llm/auto", `{"enabled":true,"text":"unauthorized"}`},
	} {
		response := manualHarnessRequest(server, route.method, route.path, route.body, false)
		if response.Code != http.StatusUnauthorized {
			t.Fatalf("%s unauthorized status = %d", route.path, response.Code)
		}
	}
	if current, ok := provider.Pending(t.Context(), "session-1", 0); !ok || current.ID != pending.ID {
		t.Fatal("unauthorized control settled the pending request")
	}
	response := manualHarnessRequest(server, http.MethodGet, "/harness/llm/pending?session_id=%20session-1%20&wait=1", "", true)
	var dto harnessPendingDTO
	testutil.FailErr(t, "decode pending response", json.Unmarshal(response.Body.Bytes(), &dto))
	if response.Code != http.StatusOK || !dto.Pending || dto.ID != pending.ID || dto.SessionID != "session-1" || dto.Model != "fixture-model" || !reflect.DeepEqual(dto.Tools, []string{"inspect"}) || len(dto.Messages) != 1 || dto.Messages[0].Content != messages[0].Content || dto.Messages[0].Role != "assistant" || !encodesAlike(t, dto.Messages[0].ToolCalls, calls) {
		t.Fatalf("pending request lost provider facts: status=%d dto=%+v", response.Code, dto)
	}
	if !encodesAlike(t, dto.Messages, messages) || len(dto.ToolSchemas) != 1 || dto.ToolSchemas[0].Name != "inspect" || dto.ToolSchemas[0].Description != "Inspect a path" || !reflect.DeepEqual(dto.ToolSchemas[0].Schema, schema) {
		t.Fatalf("pending request lost model-visible results or schemas: %+v", dto)
	}
	absent := manualHarnessRequest(server, http.MethodGet, "/harness/llm/pending?session_id=other", "", true)
	if absent.Code != http.StatusOK || strings.TrimSpace(absent.Body.String()) != `{"pending":false}` {
		t.Fatalf("foreign session pending = %d %s", absent.Code, absent.Body.String())
	}
	for _, invalid := range []struct {
		body   string
		status int
	}{{`{`, http.StatusBadRequest}, {`{}`, http.StatusBadRequest}, {`{"id":"unknown"}`, http.StatusNotFound}} {
		body := invalid.body
		rejected := manualHarnessRequest(server, http.MethodPost, "/harness/llm/respond", body, true)
		if rejected.Code != invalid.status {
			t.Fatalf("invalid response %q = %d %s", body, rejected.Code, rejected.Body.String())
		}
		if current, ok := provider.Pending(t.Context(), "session-1", 0); !ok || current.ID != pending.ID {
			t.Fatal("invalid response settled the request")
		}
	}
	body := `{"id":"` + pending.ID + `","content":"accepted"}`
	accepted := manualHarnessRequest(server, http.MethodPost, "/harness/llm/respond", body, true)
	if accepted.Code != http.StatusOK {
		t.Fatalf("valid response = %d %s", accepted.Code, accepted.Body.String())
	}
	chunk := testutil.Receive(t, "manual response", stream)
	if chunk.Content != "accepted" || !chunk.Done || chunk.Err != nil {
		t.Fatalf("provider response = %+v", chunk)
	}
	if _, open := <-stream; open {
		t.Fatal("settled response stream remained open")
	}
	duplicate := manualHarnessRequest(server, http.MethodPost, "/harness/llm/respond", body, true)
	if duplicate.Code != http.StatusNotFound {
		t.Fatalf("duplicate response = %d", duplicate.Code)
	}
}

func TestHarnessAutoControlSettlesWaitingTurnAndCanReturnToManual(t *testing.T) {
	server, provider := manualHarnessServer(t)
	stream, err := provider.Stream(t.Context(), modelcall.CompletionRequest{})
	testutil.FailErr(t, "start waiting turn", err)
	malformed := manualHarnessRequest(server, http.MethodPost, "/harness/llm/auto", `{`, true)
	if malformed.Code != http.StatusBadRequest {
		t.Fatalf("malformed auto = %d", malformed.Code)
	}
	if _, ok := provider.Pending(t.Context(), "", 0); !ok {
		t.Fatal("malformed auto control settled waiting turn")
	}
	response := manualHarnessRequest(server, http.MethodPost, "/harness/llm/auto", `{"enabled":true,"text":"resume waiting turn"}`, true)
	if response.Code != http.StatusOK {
		t.Fatalf("enable auto = %d %s", response.Code, response.Body.String())
	}
	chunk := testutil.Receive(t, "resumed waiting turn", stream)
	if chunk.Content != "resume waiting turn" || !chunk.Done {
		t.Fatalf("resumed turn = %+v", chunk)
	}
	if _, open := <-stream; open {
		t.Fatal("resumed turn remained open")
	}
	if _, ok := provider.Pending(t.Context(), "", 0); ok {
		t.Fatal("auto control retained pending turn")
	}
	completion, err := provider.Complete(t.Context(), modelcall.CompletionRequest{})
	testutil.FailErr(t, "complete auto turn", err)
	if completion.Content != "resume waiting turn" {
		t.Fatalf("auto reply = %q", completion.Content)
	}
	disabled := manualHarnessRequest(server, http.MethodPost, "/harness/llm/auto", `{"enabled":false}`, true)
	if disabled.Code != http.StatusOK {
		t.Fatalf("disable auto = %d", disabled.Code)
	}
	manual, err := provider.Stream(t.Context(), modelcall.CompletionRequest{})
	testutil.FailErr(t, "start restored manual turn", err)
	pending, ok := provider.Pending(t.Context(), "", 0)
	if !ok {
		t.Fatal("disabled auto did not restore manual waiting")
	}
	testutil.FailErr(t, "settle restored turn", provider.RespondWithChunks(pending.ID, "manual again", nil, nil))
	chunk = testutil.Receive(t, "restored manual response", manual)
	if chunk.Content != "manual again" || !chunk.Done {
		t.Fatalf("restored response = %+v", chunk)
	}
	if _, open := <-manual; open {
		t.Fatal("restored manual stream remained open")
	}
}

func TestHarnessManualPendingCarriesAndOmitsCloseoutObservations(t *testing.T) {
	server, provider := manualHarnessServer(t)

	// 1. Absent observations: closeout_observations key must be omitted.
	streamNil, err := provider.Stream(t.Context(), modelcall.CompletionRequest{
		Model:    "fixture-model",
		Debug:    modelcall.RequestDebug{SessionID: "sess-absent"},
		Messages: []wire.Message{{Role: wire.MessageRoleUser, Content: "check"}},
	})
	testutil.FailErr(t, "start absent-observations request", err)
	respNil := manualHarnessRequest(server, http.MethodGet, "/harness/llm/pending?session_id=sess-absent", "", true)
	if respNil.Code != http.StatusOK {
		t.Fatalf("absent pending status = %d body = %s", respNil.Code, respNil.Body.String())
	}
	var rawNil map[string]any
	testutil.FailErr(t, "decode raw absent pending", json.Unmarshal(respNil.Body.Bytes(), &rawNil))
	if _, present := rawNil["closeout_observations"]; present {
		t.Fatalf("absent closeout_observations must be omitted, got %s", respNil.Body.String())
	}
	pendNil, ok := provider.Pending(t.Context(), "sess-absent", 0)
	if !ok {
		t.Fatal("absent-observations request was not pending")
	}
	testutil.FailErr(t, "settle absent request", provider.RespondWithChunks(pendNil.ID, "done", nil, nil))
	for range streamNil {
	}

	// 2. Populated observations: round-trips checklist and verification_summary identically.
	obs := &modelcall.CloseoutObservations{
		ModelChecklist: "- [x] Run verification",
		VerificationSummary: &wire.CompletionReportVerificationSummary{
			Attempts: []wire.CompletionReportVerificationAttempt{{
				CheckRef:        "call-verify-1",
				ToolCallID:      "call-verify-1",
				DisplayName:     "echo VERIFY_OK gate.go",
				RunDisposition:  wire.VerificationRunDispositionObservation,
				ExecutionState:  wire.VerificationExecutionStateExecuted,
				ObservedVerdict: wire.VerificationObservedVerdictPassed,
				SourceMatch:     "unknown",
				Coverage:        wire.VerificationCoverageUndeclared,
			}},
		},
	}
	reqWithObs := modelcall.CompletionRequest{
		Model: "fixture-model",
		Debug: modelcall.RequestDebug{
			SessionID:            "sess-present",
			CloseoutObservations: obs,
		},
		Messages: []wire.Message{{Role: wire.MessageRoleUser, Content: "check"}},
	}
	// RequestDebug.CloseoutObservations is tagged json:"-" so it never leaks onto wire JSON.
	rawDebug, err := json.Marshal(reqWithObs.Debug)
	testutil.FailErr(t, "marshal RequestDebug", err)
	if strings.Contains(string(rawDebug), "call-verify-1") || strings.Contains(string(rawDebug), "closeout_observations") {
		t.Fatalf("RequestDebug serialized CloseoutObservations: %s", string(rawDebug))
	}

	streamObs, err := provider.Stream(t.Context(), reqWithObs)
	testutil.FailErr(t, "start populated-observations request", err)
	respObs := manualHarnessRequest(server, http.MethodGet, "/harness/llm/pending?session_id=sess-present", "", true)
	if respObs.Code != http.StatusOK {
		t.Fatalf("populated pending status = %d body = %s", respObs.Code, respObs.Body.String())
	}
	var dto harnessPendingDTO
	testutil.FailErr(t, "decode populated pending", json.Unmarshal(respObs.Body.Bytes(), &dto))
	if dto.CloseoutObservations == nil {
		t.Fatalf("expected typed closeout_observations, got nil: %s", respObs.Body.String())
	}
	if !encodesAlike(t, dto.CloseoutObservations, obs) {
		t.Fatalf("closeout_observations mismatch: got=%+v want=%+v", dto.CloseoutObservations, obs)
	}
	pendObs, ok := provider.Pending(t.Context(), "sess-present", 0)
	if !ok {
		t.Fatal("populated-observations request was not pending")
	}
	testutil.FailErr(t, "settle populated request", provider.RespondWithChunks(pendObs.ID, "done", nil, nil))
	for range streamObs {
	}
}

func TestHarnessPathCardIsRaisedByTheGateForItsAccess(t *testing.T) {
	t.Parallel()
	read := hitl.ApprovalPathSubject{Path: "/harness/in.cfg", Access: pathgrant.AccessRead}
	write := hitl.ApprovalPathSubject{Path: "/harness/out.cfg", Access: pathgrant.AccessWrite}
	for _, tc := range []struct {
		name     string
		subjects []hitl.ApprovalPathSubject
		want     wire.ApprovalGate
	}{
		{"read", []hitl.ApprovalPathSubject{read}, wire.GateOutsideRootsRead},
		{"write", []hitl.ApprovalPathSubject{write}, wire.GateOutsideRootsWrite},
		{"read and write", []hitl.ApprovalPathSubject{read, write}, wire.GateOutsideRootsWrite},
		{"no path", nil, wire.GateExplicitApprovalRequest},
	} {
		verdict, decision := gate.Evaluate(harnessApprovalFacts(harnessToolApprovalReq{PathSubjects: tc.subjects}), gate.DefaultPosture)
		if verdict != gate.Ask || decision.Primary != tc.want {
			t.Errorf("%s: %v by %v, want asked by %v", tc.name, verdict, decision, tc.want)
		}
	}
}

func TestHarnessPathCardOffersCreationUnderAFolderThatDoesNotExist(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		subject hitl.ApprovalPathSubject
	}{
		{"folder", hitl.ApprovalPathSubject{
			Path: "/harness/absent/out", Access: pathgrant.AccessWrite, Folder: true,
			Create: []string{"/harness/absent/out"},
		}},
		{"file with its parents", hitl.ApprovalPathSubject{
			Path: "/harness/absent/a/f.txt", Access: pathgrant.AccessWrite,
			Create: []string{"/harness/absent/a", "/harness/absent/a/f.txt"},
		}},
	} {
		req := harnessToolApprovalReq{PathSubjects: []hitl.ApprovalPathSubject{tc.subject}}
		cp := hitl.CheckpointRequest{ProposedAction: &hitl.ProposedAction{
			Invocation:   hitl.ActionInvocation{Tool: "command"},
			Presentation: hitl.ActionPresentation{Command: "mkdir"},
			Scope:        hitl.ActionScope{SessionID: "s1", ProjectID: "p1"},
		}}
		if err := applyHarnessPathSubjects(&cp, req, "mkdir", "", ""); err != nil {
			t.Errorf("%s: %v", tc.name, err)
			continue
		}
		for _, option := range cp.ApprovalPlan.Options {
			for _, delta := range option.Authority {
				if delta.Grant != nil && len(delta.CreateDirectories) != len(tc.subject.Create) {
					t.Errorf("%s: %s creates %v, want %v", tc.name, option.ID, delta.CreateDirectories, tc.subject.Create)
				}
			}
		}
	}
}
