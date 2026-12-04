package modeladmin

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/lycaon/lycaon/internal/api/httpio"
	"github.com/lycaon/lycaon/internal/events"
	"github.com/lycaon/lycaon/internal/llm"
	"github.com/lycaon/lycaon/internal/llm/credentials/credentialstest"
	"github.com/lycaon/lycaon/internal/project/projecttest"
	"github.com/lycaon/lycaon/internal/testutil"
	wire "github.com/lycaon/lycaon/pkg/api"
)

type openRouterStub struct {
	mu                sync.Mutex
	validTokens       map[string]bool
	failCatalog       bool
	keyStatusOverride int
	blockKeyForToken  string
	blockKeyStarted   chan struct{}
	blockKeyRelease   chan struct{}
	completionCalls   atomic.Int32
	keyCalls          atomic.Int32
	modelCalls        atomic.Int32
	sensitiveMetadata string
}

func newOpenRouterStub(t *testing.T, validTokens ...string) (*openRouterStub, *httptest.Server) {
	t.Helper()
	stub := &openRouterStub{
		validTokens:       make(map[string]bool, len(validTokens)),
		sensitiveMetadata: "acct-metadata-secret-do-not-leak",
	}
	for _, tok := range validTokens {
		stub.validTokens[tok] = true
	}
	srv := httptest.NewServer(http.HandlerFunc(stub.serveHTTP))
	t.Cleanup(srv.Close)
	return stub, srv
}

func (s *openRouterStub) serveHTTP(w http.ResponseWriter, r *http.Request) {
	switch r.URL.Path {
	case "/v1/chat/completions", "/v1/completions":
		s.completionCalls.Add(1)
		http.Error(w, "probe must not call completions", http.StatusTeapot)
		return
	case "/v1/models":
		s.modelCalls.Add(1)
		s.mu.Lock()
		failCatalog := s.failCatalog
		s.mu.Unlock()
		if failCatalog {
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`{"error":"catalog unavailable"}`))
			return
		}
		// OpenRouter serves the public text catalog for any bearer (including absent or invalid).
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": []map[string]any{
				{
					"id":                   "anthropic/claude-sonnet-4",
					"context_length":       200000,
					"supported_parameters": []string{"tools", "reasoning"},
					"pricing": map[string]string{
						"prompt":     "0.000003",
						"completion": "0.000015",
					},
					"architecture": map[string]any{
						"input_modalities":  []string{"text"},
						"output_modalities": []string{"text"},
					},
				},
			},
		})
	case "/v1/key":
		s.keyCalls.Add(1)
		auth := r.Header.Get("Authorization")
		token := strings.TrimPrefix(auth, "Bearer ")
		s.mu.Lock()
		blockForToken := s.blockKeyForToken
		started := s.blockKeyStarted
		release := s.blockKeyRelease
		override := s.keyStatusOverride
		valid := s.validTokens
		meta := s.sensitiveMetadata
		s.mu.Unlock()
		shouldBlock := blockForToken == "" || blockForToken == token
		if shouldBlock && started != nil {
			select {
			case started <- struct{}{}:
			default:
			}
		}
		if shouldBlock && release != nil {
			select {
			case <-release:
			case <-r.Context().Done():
				return
			}
		}
		if override != 0 {
			w.WriteHeader(override)
			_, _ = w.Write([]byte(`{"error":{"message":"` + meta + `"}}`))
			return
		}
		if auth == "" || !strings.HasPrefix(auth, "Bearer ") || !valid[token] {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":{"code":401,"message":"` + meta + `"}}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":{"label":"` + meta + `","usage":1.5,"limit":100,"limit_remaining":98.5}}`))
	default:
		http.NotFound(w, r)
	}
}

type openRouterTestHarness struct {
	dir         string
	router      chi.Router
	service     *llm.Service
	logBuf      *bytes.Buffer
	catalogPath string
	vaultPath   string
}

func newOpenRouterHarness(t *testing.T, dir string) *openRouterTestHarness {
	t.Helper()
	catalogPath := filepath.Join(dir, "providers.local.yaml")
	vaultPath := filepath.Join(dir, "vault.age")
	catalog, err := llm.NewProviderCatalogAt(catalogPath)
	testutil.FailErr(t, "load provider catalog", err)
	creds := credentialstest.Open(t, vaultPath)
	registry, err := llm.NewRegistry(t.Context(), catalog, creds, nil)
	testutil.FailErr(t, "create provider registry", err)
	service := &llm.Service{Catalog: catalog, Registry: registry, Credentials: creds}
	t.Cleanup(func() {
		testutil.FailErr(t, "close provider registry", service.Close(context.WithoutCancel(t.Context())))
	})
	var logBuf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	handler := New(service, projecttest.NewRegistry(t), events.NewMemoryHub(), &httpio.Responder{Logger: logger})
	router := chi.NewRouter()
	router.Get("/v1/providers", handler.ListProviders)
	router.Post("/v1/providers", handler.CreateProvider)
	router.Patch("/v1/providers/{provider_id}", handler.UpdateProvider)
	router.Put("/v1/providers/{provider_id}/credential", handler.SetCredential)
	router.Delete("/v1/providers/{provider_id}/credential", handler.DeleteCredential)
	router.Post("/v1/providers/{provider_id}/test", handler.TestProvider)
	router.Post("/v1/providers/{provider_id}/refresh-models", handler.RefreshModels)
	return &openRouterTestHarness{
		dir:         dir,
		router:      router,
		service:     service,
		logBuf:      &logBuf,
		catalogPath: catalogPath,
		vaultPath:   vaultPath,
	}
}

func (h *openRouterTestHarness) createOpenRouter(t *testing.T, id, baseURL string) {
	t.Helper()
	body, err := json.Marshal(map[string]any{
		"id":               id,
		"kind":             "openrouter",
		"label":            id,
		"base_url":         baseURL,
		"requires_api_key": true,
	})
	testutil.FailErr(t, "marshal create provider", err)
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/v1/providers", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	h.router.ServeHTTP(rec, req)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create provider %q HTTP %d: %s", id, rec.Code, rec.Body.String())
	}
}

func (h *openRouterTestHarness) setCredential(t *testing.T, id, apiKey string) {
	t.Helper()
	body, err := json.Marshal(map[string]string{"api_key": apiKey})
	testutil.FailErr(t, "marshal credential", err)
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPut, "/v1/providers/"+id+"/credential", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	h.router.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("set credential %q HTTP %d: %s", id, rec.Code, rec.Body.String())
	}
}

func (h *openRouterTestHarness) updateBaseURL(t *testing.T, id, baseURL string) {
	t.Helper()
	body, err := json.Marshal(map[string]string{"base_url": baseURL})
	testutil.FailErr(t, "marshal update provider", err)
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPatch, "/v1/providers/"+id, bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	h.router.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("update provider %q HTTP %d: %s", id, rec.Code, rec.Body.String())
	}
}

func (h *openRouterTestHarness) testProvider(t *testing.T, ctx context.Context, id string) (wire.ProviderProbeResult, string) {
	t.Helper()
	req := httptest.NewRequestWithContext(ctx, http.MethodPost, "/v1/providers/"+id+"/test", nil)
	rec := httptest.NewRecorder()
	h.router.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("test provider %q HTTP %d: %s", id, rec.Code, rec.Body.String())
	}
	var out wire.ProviderProbeResult
	testutil.FailErr(t, "decode probe result", json.Unmarshal(rec.Body.Bytes(), &out))
	return out, rec.Body.String()
}

func (h *openRouterTestHarness) getProviderMeta(t *testing.T, id string) wire.ProviderMeta {
	t.Helper()
	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/v1/providers", nil)
	rec := httptest.NewRecorder()
	h.router.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("list providers HTTP %d: %s", rec.Code, rec.Body.String())
	}
	var list wire.ProviderListResponse
	testutil.FailErr(t, "decode provider list", json.Unmarshal(rec.Body.Bytes(), &list))
	for _, p := range list.Providers {
		if p.ID == id {
			return p
		}
	}
	t.Fatalf("provider %q not found in list", id)
	return wire.ProviderMeta{}
}

func TestOpenRouterSettingsProbeAcceptance(t *testing.T) {
	const validKey = "sk-or-v1-accepted-key"
	stub, srv := newOpenRouterStub(t, validKey)
	h := newOpenRouterHarness(t, t.TempDir())
	h.createOpenRouter(t, "openrouter", srv.URL+"/v1")

	// 1. Absent credential -> explicit missing-credential status.
	res, raw := h.testProvider(t, t.Context(), "openrouter")
	if res.OK || res.Code != wire.ApiErrorCodeProviderNotConfigured {
		t.Fatalf("absent credential probe = %+v, want provider_not_configured", res)
	}
	if !strings.Contains(strings.ToLower(res.Message), "api key") {
		t.Fatalf("absent credential message = %q, want explicit missing API key message", res.Message)
	}
	if strings.Contains(raw, stub.sensitiveMetadata) {
		t.Fatalf("payload leaked account metadata: %s", raw)
	}

	// 2. Invalid token -> credential rejection even though public /models returns 200.
	h.setCredential(t, "openrouter", "sk-or-v1-invalid-key")
	res, raw = h.testProvider(t, t.Context(), "openrouter")
	if res.OK || res.Code != wire.ApiErrorCodeProviderCredentialRejected {
		t.Fatalf("invalid token probe = %+v, want provider_credential_rejected", res)
	}
	if meta := h.getProviderMeta(t, "openrouter"); meta.CredentialVerifiedAt != nil {
		t.Fatalf("invalid token published CredentialVerifiedAt = %v", meta.CredentialVerifiedAt)
	} else if meta.LastConnectionTest == nil || meta.LastConnectionTest.Status != "credential_rejected" {
		t.Fatalf("invalid token LastConnectionTest = %+v, want status=credential_rejected", meta.LastConnectionTest)
	}
	if strings.Contains(raw, stub.sensitiveMetadata) || strings.Contains(h.logBuf.String(), stub.sensitiveMetadata) {
		t.Fatalf("invalid token probe leaked account metadata to payload or logs")
	}

	// Passive / explicit RefreshModels must not falsely mark an invalid key verified.
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/v1/providers/openrouter/refresh-models", nil)
	rec := httptest.NewRecorder()
	h.router.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("refresh-models HTTP %d: %s", rec.Code, rec.Body.String())
	}
	if meta := h.getProviderMeta(t, "openrouter"); meta.CredentialVerifiedAt != nil {
		t.Fatalf("refresh-models falsely set CredentialVerifiedAt = %v", meta.CredentialVerifiedAt)
	}

	// 3. Accepted token + valid catalog -> successful test.
	h.setCredential(t, "openrouter", validKey)
	res, raw = h.testProvider(t, t.Context(), "openrouter")
	if !res.OK {
		t.Fatalf("valid token probe failed: %+v", res)
	}
	if strings.Contains(raw, stub.sensitiveMetadata) || strings.Contains(h.logBuf.String(), stub.sensitiveMetadata) {
		t.Fatalf("valid token probe leaked account metadata to payload or logs")
	}
	meta := h.getProviderMeta(t, "openrouter")
	if !meta.ReadyToAssign || meta.CredentialVerifiedAt == nil {
		t.Fatalf("after valid test meta = %+v, want ReadyToAssign=true and CredentialVerifiedAt!=nil", meta)
	}

	// 4. Throttling (429) and server error (503) remain distinct from rejection.
	stub.mu.Lock()
	stub.keyStatusOverride = http.StatusTooManyRequests
	stub.mu.Unlock()
	res, _ = h.testProvider(t, t.Context(), "openrouter")
	if res.OK || res.Code != wire.ApiErrorCodeProviderRateLimited {
		t.Fatalf("429 probe = %+v, want provider_rate_limited", res)
	}

	stub.mu.Lock()
	stub.keyStatusOverride = http.StatusServiceUnavailable
	stub.mu.Unlock()
	res, _ = h.testProvider(t, t.Context(), "openrouter")
	if res.OK || res.Code != wire.ApiErrorCodeProviderServerError {
		t.Fatalf("503 probe = %+v, want provider_server_error", res)
	}

	stub.mu.Lock()
	stub.keyStatusOverride = 0
	stub.mu.Unlock()

	// 5. Valid key + failed catalog -> exercised separately as catalog failure, not rejection.
	stub.mu.Lock()
	stub.failCatalog = true
	stub.mu.Unlock()
	// Clear prior verification first via endpoint update to same base URL.
	h.updateBaseURL(t, "openrouter", srv.URL+"/v1")
	if meta := h.getProviderMeta(t, "openrouter"); meta.CredentialVerifiedAt != nil {
		t.Fatalf("endpoint update kept stale CredentialVerifiedAt = %v", meta.CredentialVerifiedAt)
	}
	res, _ = h.testProvider(t, t.Context(), "openrouter")
	if res.OK || res.Code != wire.ApiErrorCodeModelCatalogRefreshFailed {
		t.Fatalf("valid key + failed catalog probe = %+v, want model_catalog_refresh_failed", res)
	}
	if meta := h.getProviderMeta(t, "openrouter"); meta.CredentialVerifiedAt != nil {
		t.Fatalf("valid key + failed catalog published CredentialVerifiedAt = %v", meta.CredentialVerifiedAt)
	}
	stub.mu.Lock()
	stub.failCatalog = false
	stub.mu.Unlock()

	// 6. Timeout -> unreachable state.
	stub.mu.Lock()
	stub.blockKeyRelease = make(chan struct{})
	stub.mu.Unlock()
	timeoutCtx, cancel := context.WithTimeout(t.Context(), 30*time.Millisecond)
	res, _ = h.testProvider(t, timeoutCtx, "openrouter")
	cancel()
	stub.mu.Lock()
	close(stub.blockKeyRelease)
	stub.blockKeyRelease = nil
	stub.mu.Unlock()
	if res.OK || res.Code != wire.ApiErrorCodeModelCatalogUnreachable {
		t.Fatalf("timeout probe = %+v, want model_catalog_unreachable", res)
	}

	// Zero completion requests across every scenario.
	if got := stub.completionCalls.Load(); got != 0 {
		t.Fatalf("completionCalls = %d, want 0", got)
	}
}

func TestOpenRouterTwoInstancesIndependentAndRestartState(t *testing.T) {
	const keyA = "sk-or-v1-instance-a"
	stub, srv := newOpenRouterStub(t, keyA)
	dir := t.TempDir()
	h := newOpenRouterHarness(t, dir)

	h.createOpenRouter(t, "openrouter-a", srv.URL+"/v1")
	h.createOpenRouter(t, "openrouter-b", srv.URL+"/v1")
	h.setCredential(t, "openrouter-a", keyA)
	h.setCredential(t, "openrouter-b", "sk-or-v1-invalid-b")

	resA, _ := h.testProvider(t, t.Context(), "openrouter-a")
	resB, _ := h.testProvider(t, t.Context(), "openrouter-b")
	if !resA.OK {
		t.Fatalf("instance A probe failed: %+v", resA)
	}
	if resB.OK || resB.Code != wire.ApiErrorCodeProviderCredentialRejected {
		t.Fatalf("instance B probe = %+v, want provider_credential_rejected", resB)
	}
	metaA := h.getProviderMeta(t, "openrouter-a")
	metaB := h.getProviderMeta(t, "openrouter-b")
	if metaA.CredentialVerifiedAt == nil {
		t.Fatal("instance A missing CredentialVerifiedAt after successful probe")
	}
	if metaB.CredentialVerifiedAt != nil {
		t.Fatalf("instance B unexpectedly has CredentialVerifiedAt = %v", metaB.CredentialVerifiedAt)
	}

	// Simulate sidecar restart against the same providers.local.yaml and vault.age.
	restarted := newOpenRouterHarness(t, dir)
	afterRestartA := restarted.getProviderMeta(t, "openrouter-a")
	if !afterRestartA.Configured || !afterRestartA.CredentialPresent || !afterRestartA.ReadyToAssign {
		t.Fatalf("after restart meta = %+v, want Configured/CredentialPresent/ReadyToAssign true", afterRestartA)
	}
	if afterRestartA.CredentialVerifiedAt != nil {
		t.Fatalf("after restart CredentialVerifiedAt = %v, want nil (untested since restart)", afterRestartA.CredentialVerifiedAt)
	}
	if got := stub.completionCalls.Load(); got != 0 {
		t.Fatalf("completionCalls = %d, want 0", got)
	}
}

func TestOpenRouterKeyReplacementDuringInFlightTest(t *testing.T) {
	const oldValidKey = "sk-or-v1-old-valid"
	stub, srv := newOpenRouterStub(t, oldValidKey)
	h := newOpenRouterHarness(t, t.TempDir())

	h.createOpenRouter(t, "openrouter", srv.URL+"/v1")
	h.setCredential(t, "openrouter", oldValidKey)

	started := make(chan struct{}, 1)
	release := make(chan struct{})
	stub.mu.Lock()
	stub.blockKeyStarted = started
	stub.blockKeyRelease = release
	stub.mu.Unlock()

	type probeOutcome struct {
		res wire.ProviderProbeResult
	}
	done := make(chan probeOutcome, 1)
	go func() {
		res, _ := h.testProvider(t, t.Context(), "openrouter")
		done <- probeOutcome{res: res}
	}()

	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for in-flight /key probe to reach stub")
	}

	// Replace the key with an invalid replacement while the old key's probe is in flight.
	h.setCredential(t, "openrouter", "sk-or-v1-replacement-invalid")

	// Allow the old key's probe to complete with 200 OK.
	close(release)

	outcome := <-done
	if outcome.res.OK || outcome.res.Code != wire.ApiErrorCodeProviderConfigurationChanged {
		t.Fatalf("stale in-flight probe = %+v, want ok=false code=provider_configuration_changed", outcome.res)
	}

	// The replacement key must NOT be marked healthy/verified.
	if meta := h.getProviderMeta(t, "openrouter"); meta.CredentialVerifiedAt != nil || meta.LastConnectionTest != nil {
		t.Fatalf("stale in-flight probe marked replacement key: verified=%v lastTest=%+v", meta.CredentialVerifiedAt, meta.LastConnectionTest)
	}
	if got := stub.completionCalls.Load(); got != 0 {
		t.Fatalf("completionCalls = %d, want 0", got)
	}
}

func TestOpenRouterObsoleteRejectionCannotOverwriteHealthyReplacement(t *testing.T) {
	const (
		oldInvalidKey  = "sk-or-v1-old-invalid"
		newAcceptedKey = "sk-or-v1-new-accepted"
	)
	stub, srv := newOpenRouterStub(t, newAcceptedKey)
	h := newOpenRouterHarness(t, t.TempDir())

	h.createOpenRouter(t, "openrouter", srv.URL+"/v1")
	h.setCredential(t, "openrouter", oldInvalidKey)

	started := make(chan struct{}, 1)
	release := make(chan struct{})
	stub.mu.Lock()
	stub.blockKeyForToken = oldInvalidKey
	stub.blockKeyStarted = started
	stub.blockKeyRelease = release
	stub.mu.Unlock()

	done := make(chan wire.ProviderProbeResult, 1)
	go func() {
		res, _ := h.testProvider(t, t.Context(), "openrouter")
		done <- res
	}()

	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for old failing /key probe to reach stub")
	}

	// Replace with a valid key and run a passing test while the old failing probe is still in flight.
	h.setCredential(t, "openrouter", newAcceptedKey)
	resNew, _ := h.testProvider(t, t.Context(), "openrouter")
	if !resNew.OK {
		t.Fatalf("replacement key probe failed: %+v", resNew)
	}
	healthyMeta := h.getProviderMeta(t, "openrouter")
	if healthyMeta.CredentialVerifiedAt == nil || healthyMeta.LastConnectionTest == nil || healthyMeta.LastConnectionTest.Status != "passed" {
		t.Fatalf("healthy replacement meta = %+v, want verified + passed", healthyMeta)
	}

	// Release the obsolete failing request so its 401 arrives AFTER the healthy replacement test.
	close(release)
	staleRes := <-done
	if staleRes.OK || staleRes.Code != wire.ApiErrorCodeProviderConfigurationChanged {
		t.Fatalf("obsolete failing probe = %+v, want provider_configuration_changed", staleRes)
	}

	// The current healthy replacement key must remain verified and passed.
	afterMeta := h.getProviderMeta(t, "openrouter")
	if afterMeta.CredentialVerifiedAt == nil || afterMeta.LastConnectionTest == nil || afterMeta.LastConnectionTest.Status != "passed" {
		t.Fatalf("obsolete rejection overwrote healthy replacement: verified=%v lastTest=%+v", afterMeta.CredentialVerifiedAt, afterMeta.LastConnectionTest)
	}
	if got := stub.completionCalls.Load(); got != 0 {
		t.Fatalf("completionCalls = %d, want 0", got)
	}
}

func TestNonOpenRouterRefreshDoesNotOverwriteFailedExplicitConnectionTest(t *testing.T) {
	var failCatalog atomic.Bool
	failCatalog.Store(true)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/models" {
			http.NotFound(w, r)
			return
		}
		if failCatalog.Load() {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":{"message":"invalid api key"}}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":[{"id":"gpt-4o-mini"}]}`))
	}))
	t.Cleanup(srv.Close)

	h := newOpenRouterHarness(t, t.TempDir())
	body, err := json.Marshal(map[string]any{
		"id":               "openai-check",
		"kind":             "openai",
		"label":            "OpenAI check",
		"base_url":         srv.URL,
		"requires_api_key": true,
	})
	testutil.FailErr(t, "marshal openai provider", err)
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/v1/providers", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	h.router.ServeHTTP(rec, req)
	if rec.Code != http.StatusCreated && rec.Code != http.StatusOK {
		t.Fatalf("create openai status = %d body = %s", rec.Code, rec.Body.String())
	}
	h.setCredential(t, "openai-check", "sk-test-token")

	// Explicit connection test fails (401 -> failed last_connection_test).
	probeRes, _ := h.testProvider(t, t.Context(), "openai-check")
	if probeRes.OK {
		t.Fatalf("expected initial explicit test to fail, got %+v", probeRes)
	}
	beforeMeta := h.getProviderMeta(t, "openai-check")
	if beforeMeta.LastConnectionTest == nil || beforeMeta.LastConnectionTest.Status == "passed" {
		t.Fatalf("expected failed LastConnectionTest before refresh, got %+v", beforeMeta.LastConnectionTest)
	}
	priorStatus := beforeMeta.LastConnectionTest.Status

	// Subsequent catalog refresh succeeds: accepted-at observation updates,
	// but last_connection_test must NOT be overwritten or manufactured as passed.
	failCatalog.Store(false)
	refreshRec := httptest.NewRecorder()
	refreshReq := httptest.NewRequest(http.MethodPost, "/v1/providers/openai-check/refresh-models", nil)
	h.router.ServeHTTP(refreshRec, refreshReq)
	if refreshRec.Code != http.StatusOK {
		t.Fatalf("refresh status = %d body = %s", refreshRec.Code, refreshRec.Body.String())
	}
	afterMeta := h.getProviderMeta(t, "openai-check")
	if afterMeta.LastConnectionTest == nil || afterMeta.LastConnectionTest.Status != priorStatus {
		t.Fatalf("RefreshModels overwrote explicit LastConnectionTest: before=%q after=%+v", priorStatus, afterMeta.LastConnectionTest)
	}
}
