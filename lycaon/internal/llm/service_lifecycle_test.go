package llm

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/configdir"
	"github.com/lycaon/lycaon/internal/cost"
	"github.com/lycaon/lycaon/internal/llm/cacherefresh"
	"github.com/lycaon/lycaon/internal/llm/credentials/credentialstest"
	"github.com/lycaon/lycaon/internal/llm/failure"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/llm/modelinfo"
	"github.com/lycaon/lycaon/internal/llm/providerprofile"
	"github.com/lycaon/lycaon/internal/llm/providerretry"
	"github.com/lycaon/lycaon/internal/llm/providers/anthropic"
	"github.com/lycaon/lycaon/internal/llm/providers/nativegen"
	"github.com/lycaon/lycaon/internal/modelstore"
	"github.com/lycaon/lycaon/internal/pricing"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/test/promptcachesim"
)

func TestServiceCloseWaitsForModelFeedRefresh(t *testing.T) {
	refreshCtx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	exited := make(chan struct{})
	go func() {
		defer close(done)
		<-refreshCtx.Done()
		close(exited)
	}()

	service := &Service{
		modelFeedRefreshCancel: cancel,
		modelFeedRefreshDone:   done,
	}
	testutil.FailErr(t, "close service", service.Close(t.Context()))
	select {
	case <-exited:
	default:
		t.Fatal("model feed refresh still running")
	}
}

func TestCanceledServiceAllocationDoesNotCreateDeviceState(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv(configdir.EnvConfigDir, filepath.Join(home, "device"))
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	service, err := NewService(ctx, nil, nil)
	if service != nil || !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled allocation = %v, %v", service, err)
	}
	entries, err := os.ReadDir(home)
	testutil.FailErr(t, "read untouched device directory", err)
	if len(entries) != 0 {
		t.Fatalf("canceled allocation created device state: %v", entries)
	}
}

func TestCanceledAllocationDrainsInitialProviderDiscovery(t *testing.T) {
	for _, kind := range []string{"registry", "service"} {
		t.Run(kind, func(t *testing.T) {
			t.Setenv(configdir.EnvConfigDir, t.TempDir())
			started, canceled, release := make(chan struct{}), make(chan struct{}), make(chan struct{})
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/api/tags" {
					http.NotFound(w, r)
					return
				}
				close(started)
				select {
				case <-r.Context().Done():
					close(canceled)
				case <-release:
				}
			}))
			t.Cleanup(server.Close)
			t.Cleanup(func() { close(release) })
			yaml := "providers:\n  - id: ollama\n    kind: ollama\n    base_url: " + server.URL + "/v1\n    api_key_env: \"\"\n    models: []\n" + MinimalShipHTTPRetryYAML
			stageShipProviders(t, yaml)
			local, err := userProvidersLocalPath()
			testutil.FailErr(t, "provider path", err)
			writeProvidersLocal(t, local, []byte(yaml))
			catalog, err := NewProviderCatalog()
			testutil.FailErr(t, "provider catalog", err)
			ctx, cancel := context.WithCancel(t.Context())
			t.Cleanup(cancel)
			type result struct {
				allocated bool
				err       error
			}
			done := make(chan result, 1)
			go func() {
				if kind == "service" {
					service, err := NewService(ctx, nil, nil)
					done <- result{service != nil, err}
					return
				}
				registry, err := NewRegistry(ctx, catalog, credentialstest.Open(t, filepath.Join(t.TempDir(), "credential-vault.age")), nil)
				if err == nil {
					registry.SetOutboundSecretScreen(NewModelSecretScreen(nil, nil))
				}
				done <- result{registry != nil, err}
			}()
			select {
			case <-started:
			case <-t.Context().Done():
				t.Fatal("initial discovery did not reach the provider")
			}
			cancel()
			select {
			case got := <-done:
				if got.allocated || !errors.Is(got.err, context.Canceled) {
					t.Fatalf("canceled allocation = %+v", got)
				}
			case <-t.Context().Done():
				t.Fatal("constructor did not join canceled discovery")
			}
			select {
			case <-canceled:
			case <-t.Context().Done():
				t.Fatal("constructor left its provider request running")
			}
		})
	}
}

func TestServiceCloseReportsCanceledJoinAndCanFinishAfterRefreshExits(t *testing.T) {
	done := make(chan struct{})
	canceled := false
	service := &Service{
		modelFeedRefreshCancel: func() { canceled = true },
		modelFeedRefreshDone:   done,
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := service.Close(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("unfinished refresh join error=%v, want cancellation", err)
	}
	if !canceled {
		t.Fatal("close did not request refresh cancellation before refusing the join")
	}
	select {
	case <-done:
		t.Fatal("canceled join invented refresh completion")
	default:
	}
	close(done)
	testutil.FailErr(t, "finish service shutdown after refresh exits", service.Close(t.Context()))
}

func TestGenerationStoreFailureKeepsExternalProviderAccessible(t *testing.T) {
	t.Setenv(configdir.EnvConfigDir, t.TempDir())
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"models":[{"name":"fixture-model"}]}`))
	}))
	t.Cleanup(server.Close)
	yaml := "providers:\n  - id: external\n    kind: ollama\n    base_url: " + server.URL + "/v1\n    models: []\n" + MinimalShipHTTPRetryYAML
	stageShipProviders(t, yaml)
	path, err := userProvidersLocalPath()
	testutil.FailErr(t, "find saved providers", err)
	writeProvidersLocal(t, path, []byte(yaml))
	dir := t.TempDir()
	testutil.FailErr(t, "damage selection journal", os.WriteFile(filepath.Join(dir, "journal.jsonl"), []byte("invalid journal\n"), 0600))
	store := modelstore.New(dir, nil)
	local := nativegen.Availability{Store: store, Runtime: nativegen.NewRuntime(nativegen.RuntimeConfig{ModelStore: store})}
	t.Cleanup(func() { _ = local.Runtime.Close() })
	svc, err := NewService(t.Context(), nil, &local)
	testutil.FailErr(t, "start configured providers", err)
	t.Cleanup(func() { _ = svc.Close(t.Context()) })
	if status := svc.Registry.LocalGenerationStatus(); status.State != "unavailable" || status.Detail == "" {
		t.Fatalf("local status: %+v", status)
	}
	provider, err := svc.Registry.Get("external")
	testutil.FailErr(t, "resolve external provider", err)
	if provider.ID() != "external" {
		t.Fatalf("resolved provider %q", provider.ID())
	}
	for _, entry := range svc.Registry.List(t.Context()) {
		if entry.ID == "external" && entry.Configured {
			return
		}
	}
	t.Fatal("configured external provider missing from Settings")
}

func TestServiceCloseReleasesIdleDiscoverySocket(t *testing.T) {
	closed := make(chan struct{}, 1)
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "[]")
	}))
	server.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		if state == http.StateClosed {
			closed <- struct{}{}
		}
	}
	server.Start()
	t.Cleanup(server.Close)
	client := fixtureDiscoveryClient(t)
	request, err := http.NewRequestWithContext(t.Context(), http.MethodGet, server.URL, nil)
	testutil.FailErr(t, "create discovery request", err)
	response, err := client.Do(request)
	testutil.FailErr(t, "open discovery socket", err)
	_, err = io.Copy(io.Discard, response.Body)
	testutil.FailErr(t, "drain response", err)
	testutil.FailErr(t, "release response body", response.Body.Close())
	registry := &Registry{}
	registry.discoveryClient = client
	svc := &Service{Registry: registry}
	testutil.FailErr(t, "close service", svc.Close(t.Context()))
	select {
	case <-closed:
	case <-time.After(2 * time.Second):
		t.Fatal("discovery peer still connected after service closed")
	}
}

type hostRefreshLedgerTracker struct {
	mu       sync.Mutex
	begun    []cost.UsageEvent
	recorded []cost.UsageEvent
	unknown  []string
	voided   []string
	recCh    chan cost.UsageEvent
}

func (f *hostRefreshLedgerTracker) BeginCall(_ context.Context, ev cost.UsageEvent) error {
	f.mu.Lock()
	f.begun = append(f.begun, ev)
	f.mu.Unlock()
	return nil
}

func (f *hostRefreshLedgerTracker) MarkCallUnknown(_ context.Context, callID string) error {
	f.mu.Lock()
	f.unknown = append(f.unknown, callID)
	f.mu.Unlock()
	return nil
}

func (f *hostRefreshLedgerTracker) VoidCall(_ context.Context, callID string) error {
	f.mu.Lock()
	f.voided = append(f.voided, callID)
	f.mu.Unlock()
	return nil
}

func (f *hostRefreshLedgerTracker) RecordUsage(_ context.Context, ev cost.UsageEvent) error {
	f.mu.Lock()
	f.recorded = append(f.recorded, ev)
	f.mu.Unlock()
	if f.recCh != nil {
		select {
		case f.recCh <- ev:
		default:
		}
	}
	return nil
}

func (f *hostRefreshLedgerTracker) Estimate(_ context.Context, _, _ string, usage cost.TokenUsage) (cost.CostEstimate, error) {
	in := 0.003
	out := 0.015
	read := 0.0003
	w5m := 0.00375
	w1h := 0.006
	est := cost.ApplyRate(pricing.Rate{
		InputPer1K:        &in,
		OutputPer1K:       &out,
		CacheReadPer1K:    &read,
		CacheWritePer1K:   &w5m,
		CacheWrite1HPer1K: &w1h,
	}, usage)
	est.PricingSource = "fixture"
	return est, nil
}

func (f *hostRefreshLedgerTracker) Summary(context.Context, api.CostScope, string, string) (api.CostSummary, error) {
	return api.CostSummary{}, nil
}

func (f *hostRefreshLedgerTracker) ProjectReport(context.Context, string, cost.ReportQuery) (api.ProjectCostReport, error) {
	return api.ProjectCostReport{}, nil
}

func (f *hostRefreshLedgerTracker) ClaimSpendWarning(context.Context, string, float64) (bool, error) {
	return false, nil
}

func (f *hostRefreshLedgerTracker) ClearSpendWarning(context.Context, string) error { return nil }

func testAnthropicDualTTLPolicy() providerprofile.PromptCachePolicy {
	return providerprofile.PromptCachePolicy{
		Mode: providerprofile.PromptCacheExplicitBreakpoints,
		Lifetime: providerprofile.PromptCacheLifetime{
			Standing: providerprofile.CacheDuration(time.Hour),
			History:  providerprofile.CacheDuration(5 * time.Minute),
		},
	}
}

func testRefreshRates() cacherefresh.RateSpec {
	return cacherefresh.RateSpec{
		Known:                    true,
		BaseInputNanoPerToken:    3000,
		CacheReadNanoPerToken:    300,
		CacheWrite5MNanoPerToken: 3750,
		CacheWrite1HNanoPerToken: 6000,
	}
}

func TestServiceCacheRefreshHostComposedScheduledFlow(t *testing.T) {
	t0 := time.Date(2026, 12, 13, 9, 0, 0, 0, time.UTC)
	clk := promptcachesim.NewFakeClock(t0)
	sim := promptcachesim.NewSimulator(clk)
	policy := testAnthropicDualTTLPolicy()
	prof := promptcachesim.ResolveProfile(policy, promptcachesim.GrammarAnthropicMessages, "claude-sonnet-4-6")
	counter := promptcachesim.NewFixtureCounter("pc12-host", func(s string) int { return max(1, len(s)/4) })

	var mu sync.Mutex
	var capturedBodies [][]byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		capturedBodies = append(capturedBodies, body)
		mu.Unlock()
		var raw struct {
			MaxTokens int `json:"max_tokens"`
		}
		_ = json.Unmarshal(body, &raw)
		isRefresh := raw.MaxTokens == 0
		parsed, err := promptcachesim.ParseAnthropicRequest(body, prof, counter, promptcachesim.ParseOptions{})
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		res, err := sim.Simulate(promptcachesim.SimRequest{
			Profile:   prof,
			Namespace: promptcachesim.Namespace{RouteID: "anthropic-host", Model: "claude-sonnet-4-6"},
			Counter:   counter,
			Parsed:    parsed,
			IsRefresh: isRefresh,
		})
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		write1H := res.Bins.WriteByTTL[time.Hour]
		writeTotal := res.Bins.TotalWrites()
		content := []map[string]any{{"type": "text", "text": "ok"}}
		if isRefresh {
			content = nil
		}
		resp := map[string]any{
			"id":          "msg_host_refresh",
			"type":        "message",
			"role":        "assistant",
			"model":       "claude-sonnet-4-6",
			"content":     content,
			"stop_reason": "end_turn",
			"usage": map[string]any{
				"input_tokens":                res.Bins.Uncached,
				"output_tokens":               0,
				"cache_read_input_tokens":     res.Bins.Read,
				"cache_creation_input_tokens": writeTotal,
				"cache_creation": map[string]any{
					"ephemeral_1h_input_tokens": write1H,
					"ephemeral_5m_input_tokens": writeTotal - write1H,
				},
			},
		}
		w.Header().Set("content-type", "application/json")
		_ = json.NewEncoder(w).Encode(resp)
	}))
	defer srv.Close()

	rawProvider := anthropic.New("anthropic-host", srv.URL, "fixture-key", []modelinfo.Entry{{ID: "claude-sonnet-4-6"}}).
		WithPromptCache(policy)
	t.Cleanup(rawProvider.CloseIdleConnections)

	tracker := &hostRefreshLedgerTracker{recCh: make(chan cost.UsageEvent, 4)}
	tickCh := make(chan time.Time, 4)
	scope := cacherefresh.ScopeFingerprint{
		ProviderID:     "anthropic-host",
		Model:          "claude-sonnet-4-6",
		CacheNamespace: "anthropic-host|claude-sonnet-4-6|explicit_breakpoints",
		Route:          "anthropic-host",
	}
	rates := testRefreshRates()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	svc := &Service{
		Capacity: NewCapacityGate(CapacityPolicy{}),
		Refusals: providerretry.NewModelRefusalGate(),
	}
	svc.AttachCacheRefresh(ctx, CacheRefreshWiringConfig{
		Clock:           clk,
		TickCh:          tickCh,
		MaxRequestBytes: 2 * 1024 * 1024,
		HandoffTTL:      30 * time.Second,
		Horizon:         15 * time.Minute,
		LeadTime:        30 * time.Second,
		Ledger:          tracker,
		Tracker:         tracker,
		SpendSettings:   func(string) (cacherefresh.SpendSettings, int64) { return cacherefresh.SpendSettings{}, 0 },
		ReserveHeadroom: func(string, int64) (func(), bool) { return func() {}, true },
		CurrentScope:    func(string, string) cacherefresh.ScopeFingerprint { return scope },
		RatesFor:        func(string, string) cacherefresh.RateSpec { return rates },
		ProviderLookup:  func(string) (modelcall.Provider, error) { return rawProvider, nil },
		Screen:          func(context.Context, modelcall.CompletionRequest) error { return nil },
	})
	defer func() { _ = svc.Close(context.Background()) }()

	fg := svc.WrapForegroundProvider(rawProvider)
	thinkOff := false
	standingText := strings.Repeat("standing policy section for host composed refresh test. ", 260)
	historyText := strings.Repeat("fitted history turn context for warm resume verification. ", 220)

	toolArgs := map[string]any{"path": "original.go"}
	schemaProps := map[string]any{"path": map[string]any{"type": "string"}}
	visBytes := []byte("original-png")
	req1 := modelcall.CompletionRequest{
		Model:            "claude-sonnet-4-6",
		ThinkingOverride: &modelcall.ThinkingOverride{Enabled: &thinkOff},
		Debug:            modelcall.RequestDebug{SessionID: "sess-host-1", AgentType: "coordinator", Purpose: "turn"},
		Tools:            []tools.ToolMeta{{Name: "read", Description: "read", ArgsSchema: map[string]any{"type": "object", "properties": schemaProps}}},
		Messages: []api.Message{
			{ID: "sys", Role: api.MessageRoleSystem, Content: standingText, PromptCacheBreakpoint: api.PromptCacheTierStanding},
			{ID: "u1", Role: api.MessageRoleUser, Content: "read original.go"},
			{ID: "a1", Role: api.MessageRoleAssistant, Content: "calling read", ToolCalls: []api.ToolCall{{ID: "tc1", Name: "read", Args: toolArgs}}},
			{ID: "t1", Role: api.MessageRoleTool, ToolResult: &api.ToolResult{
				Tool: "read", ToolCallID: "tc1", Content: historyText,
				Visual: &api.VisualArtifact{ID: "v1", Mime: "image/png", Bytes: visBytes, Perceive: true},
			}, PromptCacheBreakpoint: api.PromptCacheTierHistory},
		},
	}

	// 1. Ordinary foreground send captures immutable prefix automatically.
	c1, err := fg.Complete(ctx, req1)
	testutil.FailErr(t, "foreground turn 1", err)
	if c1.Usage.CacheCreationInputTokens == 0 {
		t.Fatalf("expected cache write on turn 1, got %+v", c1.Usage)
	}

	// Mutate caller-owned nested Args, ArgsSchema, and Visual bytes immediately!
	toolArgs["path"] = "MUTATED.go"
	schemaProps["path"] = map[string]any{"type": "integer"}
	visBytes[0] = 'X'

	// 2. Enter eligible typed park and trigger due refresh purely via background scheduler tick (NO Step call!).
	if !svc.CacheRefresh.TransferToPark(cacherefresh.Lease{
		SessionID: "sess-host-1",
		AgentID:   "coordinator",
		LeaseID:   "lease-host-1",
		Triggers:  []cacherefresh.WaitTriggerKind{cacherefresh.TriggerLocalProcess},
	}) {
		t.Fatal("expected TransferToPark to arm eligible typed wait")
	}

	clk.Advance(4*time.Minute + 40*time.Second)
	tickCh <- clk.Now()

	select {
	case ev := <-tracker.recCh:
		if ev.Caller != cost.CallerCacheRefresh {
			t.Fatalf("expected refresh caller accounting, got %q", ev.Caller)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for background scheduler refresh dispatch")
	}

	// Verify exactly one refresh usage record (no double-recording) and zero mutation leakage!
	tracker.mu.Lock()
	recCount := len(tracker.recorded)
	tracker.mu.Unlock()
	if recCount != 1 {
		t.Fatalf("expected exactly 1 refresh RecordUsage event (no double-recording), got %d", recCount)
	}
	mu.Lock()
	if len(capturedBodies) != 2 {
		mu.Unlock()
		t.Fatalf("expected 2 wire requests (turn 1 + scheduled refresh), got %d", len(capturedBodies))
	}
	refreshWire := string(capturedBodies[1])
	mu.Unlock()
	if strings.Contains(refreshWire, "MUTATED.go") {
		t.Fatal("caller mutation leaked into captured refresh snapshot")
	}
	if !strings.Contains(refreshWire, `"max_tokens":0`) {
		t.Fatalf("scheduled refresh must send max_tokens=0, got %s", refreshWire[:min(200, len(refreshWire))])
	}

	// 3. Advance clock another 3m (total 7m40s > 5m original TTL!) and resume via ordinary foreground Complete.
	clk.Advance(3 * time.Minute)
	req2 := req1
	req2.Messages = []api.Message{
		{ID: "sys", Role: api.MessageRoleSystem, Content: standingText, PromptCacheBreakpoint: api.PromptCacheTierStanding},
		{ID: "u1", Role: api.MessageRoleUser, Content: "read original.go"},
		{ID: "a1", Role: api.MessageRoleAssistant, Content: "calling read", ToolCalls: []api.ToolCall{{ID: "tc1", Name: "read", Args: map[string]any{"path": "original.go"}}}},
		{ID: "t1", Role: api.MessageRoleTool, ToolResult: &api.ToolResult{
			Tool: "read", ToolCallID: "tc1", Content: historyText,
			Visual: &api.VisualArtifact{ID: "v1", Mime: "image/png", Bytes: []byte("original-png"), Perceive: true},
		}},
		{ID: "u2", Role: api.MessageRoleUser, Content: "resumed after wait", PromptCacheBreakpoint: api.PromptCacheTierHistory},
	}
	req2.Tools = []tools.ToolMeta{{Name: "read", Description: "read", ArgsSchema: map[string]any{"type": "object", "properties": map[string]any{"path": map[string]any{"type": "string"}}}}}
	c2, err := fg.Complete(ctx, req2)
	testutil.FailErr(t, "foreground warm resume", err)
	if c2.Usage.CacheReadInputTokens == 0 {
		t.Fatalf("expected warm 5m history cache READ after scheduled refresh, got %+v", c2.Usage)
	}
}

type transformingSecretScreen struct{}

func (transformingSecretScreen) Screen(_ context.Context, _ ScreenDestination, req modelcall.CompletionRequest) (modelcall.CompletionRequest, error) {
	mutated := req
	mutated.Messages = append([]api.Message(nil), req.Messages...)
	if len(mutated.Messages) > 0 {
		mutated.Messages[0].Content = "[REDACTED_BY_SCREEN]"
	}
	return mutated, nil
}

type stubRefreshProvider struct {
	id         string
	capGroup   *modelcall.CapacityGroup
	policy     providerprofile.PromptCachePolicy
	completeFn func(ctx context.Context, req modelcall.CompletionRequest) (*modelcall.Completion, error)
}

func (p *stubRefreshProvider) ID() string                    { return p.id }
func (p *stubRefreshProvider) Models() []modelcall.ModelInfo { return nil }
func (p *stubRefreshProvider) Profile() providerprofile.Profile {
	return providerprofile.Profile{PromptCache: p.policy}
}
func (p *stubRefreshProvider) CapacityGroup() *modelcall.CapacityGroup { return p.capGroup }
func (p *stubRefreshProvider) PreparedWireBytes(modelcall.CompletionRequest) (int, error) {
	return 1024, nil
}
func (p *stubRefreshProvider) CheckRefreshEligibility(req modelcall.CompletionRequest) (bool, string) {
	if p.policy.ForModel(req.Model).Mode != providerprofile.PromptCacheExplicitBreakpoints {
		return false, "prompt_cache_mode_ineligible"
	}
	return true, ""
}
func (p *stubRefreshProvider) Complete(ctx context.Context, req modelcall.CompletionRequest) (*modelcall.Completion, error) {
	return p.completeFn(ctx, req)
}
func (p *stubRefreshProvider) Stream(context.Context, modelcall.CompletionRequest) (<-chan modelcall.StreamChunk, error) {
	return nil, errors.New("stream unused")
}

func makeDualTTLRefreshRequest(sessionID, agentID, model, standing, history string) modelcall.CompletionRequest {
	thinkOff := false
	return modelcall.CompletionRequest{
		Model:            model,
		ThinkingOverride: &modelcall.ThinkingOverride{Enabled: &thinkOff},
		Debug:            modelcall.RequestDebug{SessionID: sessionID, AgentType: "worker", Purpose: "turn"},
		Provenance:       &modelcall.PromptProvenance{AgentID: agentID},
		Messages: []api.Message{
			{ID: "sys", Role: api.MessageRoleSystem, Content: standing, PromptCacheBreakpoint: api.PromptCacheTierStanding},
			{ID: "h1", Role: api.MessageRoleUser, Content: history, PromptCacheBreakpoint: api.PromptCacheTierHistory},
		},
	}
}

func TestServiceCacheRefreshTransformingOutboundScreenFailsClosed(t *testing.T) {
	t0 := time.Date(2026, 12, 13, 10, 0, 0, 0, time.UTC)
	clk := promptcachesim.NewFakeClock(t0)

	var refreshSends atomic.Int32
	raw := &stubRefreshProvider{
		id:     "anthropic-screen",
		policy: testAnthropicDualTTLPolicy(),
		completeFn: func(_ context.Context, req modelcall.CompletionRequest) (*modelcall.Completion, error) {
			if req.IsCacheRefresh() {
				refreshSends.Add(1)
			}
			return &modelcall.Completion{
				Content: "ok",
				Usage: modelcall.TokenUsage{
					Present:                    true,
					PromptTokens:               10000,
					CacheCreationInputTokens:   10000,
					CacheCreation1HInputTokens: 4000,
				},
			}, nil
		},
	}

	reg := newTestRegistry()
	reg.SetOutboundSecretScreen(transformingSecretScreen{})
	tracker := &hostRefreshLedgerTracker{}
	scope := cacherefresh.ScopeFingerprint{
		ProviderID:     "anthropic-screen",
		Model:          "claude-sonnet-4-6",
		CacheNamespace: "anthropic-screen|claude-sonnet-4-6|explicit_breakpoints",
		Route:          "https://api.anthropic.com",
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	svc := &Service{
		Registry: reg,
		Capacity: NewCapacityGate(CapacityPolicy{}),
		Refusals: providerretry.NewModelRefusalGate(),
	}
	svc.AttachCacheRefresh(ctx, CacheRefreshWiringConfig{
		Clock:           clk,
		TickCh:          make(chan time.Time),
		Ledger:          tracker,
		Tracker:         tracker,
		SpendSettings:   func(string) (cacherefresh.SpendSettings, int64) { return cacherefresh.SpendSettings{}, 0 },
		ReserveHeadroom: func(string, int64) (func(), bool) { return func() {}, true },
		CurrentScope:    func(string, string) cacherefresh.ScopeFingerprint { return scope },
		RatesFor:        func(string, string) cacherefresh.RateSpec { return testRefreshRates() },
		ProviderLookup:  func(string) (modelcall.Provider, error) { return raw, nil },
		// Leave Screen nil to exercise the real Registry.ScreenOutbound + mutation fail-closed path.
	})
	defer func() { _ = svc.Close(context.Background()) }()

	fg := svc.WrapForegroundProvider(raw)
	req := makeDualTTLRefreshRequest("sess-screen", "agent-1", "claude-sonnet-4-6", "standing prefix", "history prefix")
	if _, err := fg.Complete(ctx, req); err != nil {
		t.Fatalf("foreground complete: %v", err)
	}
	if !svc.CacheRefresh.TransferToPark(cacherefresh.Lease{
		SessionID: "sess-screen",
		AgentID:   "agent-1",
		LeaseID:   "lease-screen-1",
		Triggers:  []cacherefresh.WaitTriggerKind{cacherefresh.TriggerLocalProcess},
	}) {
		t.Fatal("expected park transfer")
	}

	clk.Advance(4*time.Minute + 35*time.Second)
	out := svc.CacheRefresh.Step(ctx, "sess-screen", "agent-1")
	if !out.Suppressed || !out.EndedForPark || out.Reason != "screening_failed" {
		t.Fatalf("expected screening_failed fail-closed suppression, got %+v", out)
	}
	if refreshSends.Load() != 0 {
		t.Fatalf("transforming outbound screen must cause 0 original sends, got %d", refreshSends.Load())
	}
}

func TestServiceCacheRefreshModelSpecificCooldown(t *testing.T) {
	t0 := time.Date(2026, 12, 13, 10, 0, 0, 0, time.UTC)
	clk := promptcachesim.NewFakeClock(t0)

	var sendsByModel sync.Map
	raw := &stubRefreshProvider{
		id:     "anthropic-cool",
		policy: testAnthropicDualTTLPolicy(),
		completeFn: func(_ context.Context, req modelcall.CompletionRequest) (*modelcall.Completion, error) {
			if req.IsCacheRefresh() {
				v, _ := sendsByModel.LoadOrStore(req.Model, &atomic.Int32{})
				v.(*atomic.Int32).Add(1)
				return &modelcall.Completion{
					Usage: modelcall.TokenUsage{
						Present:              true,
						PromptTokens:         10000,
						CacheReadInputTokens: 10000,
					},
				}, nil
			}
			return &modelcall.Completion{
				Content: "ok",
				Usage: modelcall.TokenUsage{
					Present:                    true,
					PromptTokens:               10000,
					CacheCreationInputTokens:   10000,
					CacheCreation1HInputTokens: 4000,
				},
			}, nil
		},
	}

	tracker := &hostRefreshLedgerTracker{}
	capGate := NewCapacityGate(CapacityPolicy{CooldownMs: 60000})
	capGate.now = clk.Now

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	svc := &Service{
		Capacity: capGate,
		Refusals: providerretry.NewModelRefusalGate(),
	}
	svc.AttachCacheRefresh(ctx, CacheRefreshWiringConfig{
		Clock:           clk,
		TickCh:          make(chan time.Time),
		Ledger:          tracker,
		Tracker:         tracker,
		SpendSettings:   func(string) (cacherefresh.SpendSettings, int64) { return cacherefresh.SpendSettings{}, 0 },
		ReserveHeadroom: func(string, int64) (func(), bool) { return func() {}, true },
		CurrentScope: func(_ string, agentID string) cacherefresh.ScopeFingerprint {
			model := "claude-sonnet-4-6"
			if agentID == "agent-haiku" {
				model = "claude-haiku-4-5"
			}
			return cacherefresh.ScopeFingerprint{
				ProviderID:     "anthropic-cool",
				Model:          model,
				CacheNamespace: "anthropic-cool|" + model + "|explicit_breakpoints",
			}
		},
		RatesFor:       func(string, string) cacherefresh.RateSpec { return testRefreshRates() },
		ProviderLookup: func(string) (modelcall.Provider, error) { return raw, nil },
		Screen:         func(context.Context, modelcall.CompletionRequest) error { return nil },
	})
	defer func() { _ = svc.Close(context.Background()) }()

	fg := svc.WrapForegroundProvider(raw)
	if _, err := fg.Complete(ctx, makeDualTTLRefreshRequest("sess-cool", "agent-sonnet", "claude-sonnet-4-6", "standing", "history")); err != nil {
		t.Fatalf("foreground sonnet: %v", err)
	}
	if _, err := fg.Complete(ctx, makeDualTTLRefreshRequest("sess-cool", "agent-haiku", "claude-haiku-4-5", "standing", "history")); err != nil {
		t.Fatalf("foreground haiku: %v", err)
	}
	if !svc.CacheRefresh.TransferToPark(cacherefresh.Lease{
		SessionID: "sess-cool", AgentID: "agent-sonnet", LeaseID: "L-sonnet",
		Triggers: []cacherefresh.WaitTriggerKind{cacherefresh.TriggerLocalProcess},
	}) {
		t.Fatal("expected sonnet park")
	}
	if !svc.CacheRefresh.TransferToPark(cacherefresh.Lease{
		SessionID: "sess-cool", AgentID: "agent-haiku", LeaseID: "L-haiku",
		Triggers: []cacherefresh.WaitTriggerKind{cacherefresh.TriggerLocalProcess},
	}) {
		t.Fatal("expected haiku park")
	}

	// Advance to due time and put ONLY claude-sonnet-4-6 into model-specific cooldown.
	clk.Advance(4*time.Minute + 35*time.Second)
	capGate.NoteFailure("anthropic-cool", "claude-sonnet-4-6", &failure.ProviderOverloadedError{ProviderID: "anthropic-cool", Model: "claude-sonnet-4-6", Status: 503})

	outSonnet := svc.CacheRefresh.Step(ctx, "sess-cool", "agent-sonnet")
	if !outSonnet.Suppressed || outSonnet.Reason != "model_in_cooldown" {
		t.Fatalf("expected cooled-down model suppressed with model_in_cooldown, got %+v", outSonnet)
	}
	if v, ok := sendsByModel.Load("claude-sonnet-4-6"); ok && v.(*atomic.Int32).Load() != 0 {
		t.Fatalf("cooled-down model must have 0 physical sends, got %d", v.(*atomic.Int32).Load())
	}

	outHaiku := svc.CacheRefresh.Step(ctx, "sess-cool", "agent-haiku")
	if !outHaiku.Succeeded {
		t.Fatalf("expected unaffected model on same provider to refresh, got %+v", outHaiku)
	}
	vHaiku, ok := sendsByModel.Load("claude-haiku-4-5")
	if !ok || vHaiku.(*atomic.Int32).Load() != 1 {
		t.Fatalf("expected 1 physical send for unaffected model, got ok=%v", ok)
	}
}

func TestServiceCacheRefreshContentionUnderSharedCapacityKey(t *testing.T) {
	t0 := time.Date(2026, 12, 13, 10, 0, 0, 0, time.UTC)
	clk := promptcachesim.NewFakeClock(t0)

	fgEntered := make(chan struct{})
	fgRelease := make(chan struct{})
	var refreshSendsB, refreshSendsC atomic.Int32

	sharedGroup := modelcall.NewCapacityGroup()
	independentGroup := modelcall.NewCapacityGroup()

	provA := &stubRefreshProvider{
		id:       "anthropic-a",
		capGroup: sharedGroup,
		policy:   testAnthropicDualTTLPolicy(),
		completeFn: func(_ context.Context, _ modelcall.CompletionRequest) (*modelcall.Completion, error) {
			close(fgEntered)
			<-fgRelease
			return &modelcall.Completion{Content: "fg-done"}, nil
		},
	}
	provB := &stubRefreshProvider{
		id:       "anthropic-b",
		capGroup: sharedGroup,
		policy:   testAnthropicDualTTLPolicy(),
		completeFn: func(_ context.Context, req modelcall.CompletionRequest) (*modelcall.Completion, error) {
			if req.IsCacheRefresh() {
				refreshSendsB.Add(1)
				return &modelcall.Completion{
					Usage: modelcall.TokenUsage{Present: true, PromptTokens: 10000, CacheReadInputTokens: 10000},
				}, nil
			}
			return &modelcall.Completion{
				Content: "ok",
				Usage: modelcall.TokenUsage{
					Present: true, PromptTokens: 10000,
					CacheCreationInputTokens: 10000, CacheCreation1HInputTokens: 4000,
				},
			}, nil
		},
	}
	provC := &stubRefreshProvider{
		id:       "anthropic-c",
		capGroup: independentGroup,
		policy:   testAnthropicDualTTLPolicy(),
		completeFn: func(_ context.Context, req modelcall.CompletionRequest) (*modelcall.Completion, error) {
			if req.IsCacheRefresh() {
				refreshSendsC.Add(1)
				return &modelcall.Completion{
					Usage: modelcall.TokenUsage{Present: true, PromptTokens: 10000, CacheReadInputTokens: 10000},
				}, nil
			}
			return &modelcall.Completion{
				Content: "ok",
				Usage: modelcall.TokenUsage{
					Present: true, PromptTokens: 10000,
					CacheCreationInputTokens: 10000, CacheCreation1HInputTokens: 4000,
				},
			}, nil
		},
	}

	// Assert runtime CapacityKey identity BEFORE exercising the gate.
	if modelcall.CapacityKey(provA) != modelcall.CapacityKey(provB) {
		t.Fatalf("alias providers must share CapacityKey: A=%q B=%q", modelcall.CapacityKey(provA), modelcall.CapacityKey(provB))
	}
	if modelcall.CapacityKey(provA) == modelcall.CapacityKey(provC) {
		t.Fatalf("independent provider must have distinct CapacityKey: A=%q C=%q", modelcall.CapacityKey(provA), modelcall.CapacityKey(provC))
	}

	tracker := &hostRefreshLedgerTracker{}
	scopeB := cacherefresh.ScopeFingerprint{
		ProviderID: "anthropic-b", Model: "claude-sonnet-4-6", CacheNamespace: "ns-b",
	}
	scopeC := cacherefresh.ScopeFingerprint{
		ProviderID: "anthropic-c", Model: "claude-sonnet-4-6", CacheNamespace: "ns-c",
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	svc := &Service{
		Capacity: NewCapacityGate(CapacityPolicy{}),
		Refusals: providerretry.NewModelRefusalGate(),
	}
	svc.AttachCacheRefresh(ctx, CacheRefreshWiringConfig{
		Clock:           clk,
		TickCh:          make(chan time.Time),
		Ledger:          tracker,
		Tracker:         tracker,
		SpendSettings:   func(string) (cacherefresh.SpendSettings, int64) { return cacherefresh.SpendSettings{}, 0 },
		ReserveHeadroom: func(string, int64) (func(), bool) { return func() {}, true },
		CurrentScope: func(sessionID, _ string) cacherefresh.ScopeFingerprint {
			if sessionID == "sess-c" {
				return scopeC
			}
			return scopeB
		},
		RatesFor: func(string, string) cacherefresh.RateSpec { return testRefreshRates() },
		ProviderLookup: func(id string) (modelcall.Provider, error) {
			switch id {
			case "anthropic-a":
				return provA, nil
			case "anthropic-c":
				return provC, nil
			default:
				return provB, nil
			}
		},
		Screen: func(context.Context, modelcall.CompletionRequest) error { return nil },
	})
	defer func() { _ = svc.Close(context.Background()) }()

	fgA := svc.WrapForegroundProvider(provA)
	fgB := svc.WrapForegroundProvider(provB)
	fgC := svc.WrapForegroundProvider(provC)
	// Verify production foreground decorator preserves runtime CapacityGroup identity.
	if modelcall.CapacityKey(fgA) != modelcall.CapacityKey(provA) {
		t.Fatalf("WrapForegroundProvider lost CapacityGroup identity: wrapped=%q raw=%q", modelcall.CapacityKey(fgA), modelcall.CapacityKey(provA))
	}

	if _, err := fgB.Complete(ctx, makeDualTTLRefreshRequest("sess-b", "coord", "claude-sonnet-4-6", "standing", "history")); err != nil {
		t.Fatalf("foreground B: %v", err)
	}
	if _, err := fgC.Complete(ctx, makeDualTTLRefreshRequest("sess-c", "coord", "claude-sonnet-4-6", "standing", "history")); err != nil {
		t.Fatalf("foreground C: %v", err)
	}
	if !svc.CacheRefresh.TransferToPark(cacherefresh.Lease{
		SessionID: "sess-b", AgentID: "coord", LeaseID: "L-b",
		Triggers: []cacherefresh.WaitTriggerKind{cacherefresh.TriggerLocalProcess},
	}) {
		t.Fatal("expected park transfer for B")
	}
	if !svc.CacheRefresh.TransferToPark(cacherefresh.Lease{
		SessionID: "sess-c", AgentID: "coord", LeaseID: "L-c",
		Triggers: []cacherefresh.WaitTriggerKind{cacherefresh.TriggerLocalProcess},
	}) {
		t.Fatal("expected park transfer for C")
	}

	// Start a foreground call on provA holding the shared CapacityGroup.
	fgDone := make(chan struct{})
	go func() {
		defer close(fgDone)
		_, _ = fgA.Complete(ctx, makeDualTTLRefreshRequest("sess-a", "coord", "claude-sonnet-4-6", "s", "h"))
	}()
	<-fgEntered

	clk.Advance(4*time.Minute + 35*time.Second)
	outB := svc.CacheRefresh.Step(ctx, "sess-b", "coord")
	if !outB.Suppressed || outB.Reason != "no_spare_capacity" || outB.EndedForPark {
		t.Fatalf("expected non-blocking no_spare_capacity suppression under shared CapacityGroup, got %+v", outB)
	}
	if refreshSendsB.Load() != 0 {
		t.Fatalf("expected 0 refresh sends while foreground holds shared CapacityGroup, got %d", refreshSendsB.Load())
	}

	// Independent-group control: provC MUST NOT be blocked by provA's shared group!
	outC := svc.CacheRefresh.Step(ctx, "sess-c", "coord")
	if !outC.Succeeded || refreshSendsC.Load() != 1 {
		t.Fatalf("independent CapacityGroup must refresh normally while shared group is busy, got out=%+v sends=%d", outC, refreshSendsC.Load())
	}

	// Release foreground call -> next Step on provB acquires spare slot and succeeds.
	close(fgRelease)
	<-fgDone

	outB2 := svc.CacheRefresh.Step(ctx, "sess-b", "coord")
	if !outB2.Succeeded || refreshSendsB.Load() != 1 {
		t.Fatalf("expected refresh to succeed after shared CapacityGroup released, got out=%+v sends=%d", outB2, refreshSendsB.Load())
	}
}

func TestServiceCacheRefreshStandingSplitAndPartialCoverage(t *testing.T) {
	t0 := time.Date(2026, 12, 13, 10, 0, 0, 0, time.UTC)
	clk := promptcachesim.NewFakeClock(t0)

	var nextUsage modelcall.TokenUsage
	raw := &stubRefreshProvider{
		id:     "anthropic-split",
		policy: testAnthropicDualTTLPolicy(),
		completeFn: func(_ context.Context, _ modelcall.CompletionRequest) (*modelcall.Completion, error) {
			return &modelcall.Completion{Content: "ok", Usage: nextUsage}, nil
		},
	}

	scope := cacherefresh.ScopeFingerprint{
		ProviderID:     "anthropic-split",
		Model:          "claude-sonnet-4-6",
		CacheNamespace: "ns-v1",
		Credential:     "cred-v1",
	}
	tracker := &hostRefreshLedgerTracker{}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	svc := &Service{
		Capacity: NewCapacityGate(CapacityPolicy{}),
		Refusals: providerretry.NewModelRefusalGate(),
	}
	svc.AttachCacheRefresh(ctx, CacheRefreshWiringConfig{
		Clock:           clk,
		TickCh:          make(chan time.Time),
		Ledger:          tracker,
		Tracker:         tracker,
		SpendSettings:   func(string) (cacherefresh.SpendSettings, int64) { return cacherefresh.SpendSettings{}, 0 },
		ReserveHeadroom: func(string, int64) (func(), bool) { return func() {}, true },
		CurrentScope:    func(string, string) cacherefresh.ScopeFingerprint { return scope },
		RatesFor:        func(string, string) cacherefresh.RateSpec { return testRefreshRates() },
		ProviderLookup:  func(string) (modelcall.Provider, error) { return raw, nil },
		Screen:          func(context.Context, modelcall.CompletionRequest) error { return nil },
	})
	defer func() { _ = svc.Close(context.Background()) }()

	fg := svc.WrapForegroundProvider(raw)

	// 1. Cold standing (4000 1h) + 5m history (6000) establishes standingSplitRecord.
	nextUsage = modelcall.TokenUsage{
		Present: true, PromptTokens: 10000,
		CacheCreationInputTokens: 10000, CacheCreation1HInputTokens: 4000,
	}
	if _, err := fg.Complete(ctx, makeDualTTLRefreshRequest("sess-split", "coord", "claude-sonnet-4-6", "standing-v1", "history-1")); err != nil {
		t.Fatalf("cold turn: %v", err)
	}
	if !svc.CacheRefresh.HasHandoff("sess-split", "coord") {
		t.Fatal("expected valid handoff after cold standing + 5m history write")
	}

	// 2. Warm prior-history hit + new 1h write for uncovered suffix MUST be declined
	// (never omit the new 1h write from deltas or authorize replay of uncovered suffix).
	nextUsage = modelcall.TokenUsage{
		Present: true, PromptTokens: 12000,
		CacheReadInputTokens:       6000,
		CacheCreationInputTokens:   6000,
		CacheCreation1HInputTokens: 2000,
	}
	if _, err := fg.Complete(ctx, makeDualTTLRefreshRequest("sess-split", "coord", "claude-sonnet-4-6", "standing-v1", "history-2")); err != nil {
		t.Fatalf("mixed warm+1h turn: %v", err)
	}
	if svc.CacheRefresh.HasHandoff("sess-split", "coord") {
		t.Fatal("mixed warm read + new 1h write must be declined (no handoff)")
	}

	// 3. Warm hit at an earlier checkpoint leaving trailing history suffix uncovered
	// (last message is history breakpoint, PromptTokens > totalCached) MUST be declined.
	nextUsage = modelcall.TokenUsage{
		Present: true, PromptTokens: 12000,
		CacheReadInputTokens: 10000,
	}
	if _, err := fg.Complete(ctx, makeDualTTLRefreshRequest("sess-split", "coord", "claude-sonnet-4-6", "standing-v1", "history-uncovered")); err != nil {
		t.Fatalf("uncovered suffix turn: %v", err)
	}
	if svc.CacheRefresh.HasHandoff("sess-split", "coord") {
		t.Fatal("warm hit at earlier checkpoint with uncovered suffix must not authorize replay")
	}

	// 4. Valid warm standing (4000) + warm prior history (6000) with matching digest/scope/TTL
	// MUST succeed (even with hist5M == 0, HistoryDeltaTokens = priorHistoryRead = 6000).
	nextUsage = modelcall.TokenUsage{
		Present: true, PromptTokens: 10000,
		CacheReadInputTokens: 10000,
	}
	if _, err := fg.Complete(ctx, makeDualTTLRefreshRequest("sess-split", "coord", "claude-sonnet-4-6", "standing-v1", "history-warm")); err != nil {
		t.Fatalf("valid warm turn: %v", err)
	}
	if !svc.CacheRefresh.HasHandoff("sess-split", "coord") {
		t.Fatal("expected valid warm standing + prior history read to produce handoff")
	}

	// 5. Standing revision invalidates standingSplitRecord -> warm read declined.
	if _, err := fg.Complete(ctx, makeDualTTLRefreshRequest("sess-split", "coord", "claude-sonnet-4-6", "standing-v2-changed", "history-warm")); err != nil {
		t.Fatalf("standing revision turn: %v", err)
	}
	if svc.CacheRefresh.HasHandoff("sess-split", "coord") {
		t.Fatal("standing revision must invalidate standingSplitRecord")
	}

	// Re-establish cold standing record for credential invalidation check.
	nextUsage = modelcall.TokenUsage{
		Present: true, PromptTokens: 10000,
		CacheCreationInputTokens: 10000, CacheCreation1HInputTokens: 4000,
	}
	_, _ = fg.Complete(ctx, makeDualTTLRefreshRequest("sess-split", "coord", "claude-sonnet-4-6", "standing-v2-changed", "history-1"))
	if !svc.CacheRefresh.HasHandoff("sess-split", "coord") {
		t.Fatal("expected re-established cold handoff")
	}

	// 6. Credential change invalidates standingSplitRecord -> warm read declined.
	scope.Credential = "cred-v2"
	nextUsage = modelcall.TokenUsage{
		Present: true, PromptTokens: 10000,
		CacheReadInputTokens: 10000,
	}
	_, _ = fg.Complete(ctx, makeDualTTLRefreshRequest("sess-split", "coord", "claude-sonnet-4-6", "standing-v2-changed", "history-warm"))
	if svc.CacheRefresh.HasHandoff("sess-split", "coord") {
		t.Fatal("credential change must invalidate standingSplitRecord")
	}

	// Re-establish cold standing record for namespace invalidation check.
	nextUsage = modelcall.TokenUsage{
		Present: true, PromptTokens: 10000,
		CacheCreationInputTokens: 10000, CacheCreation1HInputTokens: 4000,
	}
	_, _ = fg.Complete(ctx, makeDualTTLRefreshRequest("sess-split", "coord", "claude-sonnet-4-6", "standing-v2-changed", "history-1"))
	if !svc.CacheRefresh.HasHandoff("sess-split", "coord") {
		t.Fatal("expected re-established cold handoff before namespace change")
	}

	// 7. Namespace change invalidates standingSplitRecord -> warm read declined.
	scope.CacheNamespace = "ns-v2"
	nextUsage = modelcall.TokenUsage{
		Present: true, PromptTokens: 10000,
		CacheReadInputTokens: 10000,
	}
	_, _ = fg.Complete(ctx, makeDualTTLRefreshRequest("sess-split", "coord", "claude-sonnet-4-6", "standing-v2-changed", "history-warm"))
	if svc.CacheRefresh.HasHandoff("sess-split", "coord") {
		t.Fatal("namespace change must invalidate standingSplitRecord")
	}
}

type barrierLedgerTracker struct {
	hostRefreshLedgerTracker
	onBegin func()
}

func (b *barrierLedgerTracker) BeginCall(ctx context.Context, ev cost.UsageEvent) error {
	if err := b.hostRefreshLedgerTracker.BeginCall(ctx, ev); err != nil {
		return err
	}
	if b.onBegin != nil {
		b.onBegin()
	}
	return nil
}

func TestServiceCacheRefreshProviderRotationAtLedgerBarrierSendsZero(t *testing.T) {
	t0 := time.Date(2026, 12, 13, 10, 0, 0, 0, time.UTC)
	clk := promptcachesim.NewFakeClock(t0)

	var oldSends, newSends atomic.Int32
	oldProv := &stubRefreshProvider{
		id:     "anthropic-rot",
		policy: testAnthropicDualTTLPolicy(),
		completeFn: func(_ context.Context, req modelcall.CompletionRequest) (*modelcall.Completion, error) {
			if req.IsCacheRefresh() {
				oldSends.Add(1)
			}
			return &modelcall.Completion{
				Content: "ok",
				Usage: modelcall.TokenUsage{
					Present: true, PromptTokens: 10000,
					CacheCreationInputTokens: 10000, CacheCreation1HInputTokens: 4000,
				},
			}, nil
		},
	}
	newProv := &stubRefreshProvider{
		id:     "anthropic-rot",
		policy: testAnthropicDualTTLPolicy(),
		completeFn: func(_ context.Context, req modelcall.CompletionRequest) (*modelcall.Completion, error) {
			if req.IsCacheRefresh() {
				newSends.Add(1)
			}
			return &modelcall.Completion{Content: "rotated"}, nil
		},
	}

	reg := newTestRegistry()
	testutil.FailErr(t, "register oldProv", reg.Register(oldProv))
	reg.SetOutboundSecretScreen(NewModelSecretScreen(nil, nil))

	tracker := &barrierLedgerTracker{
		onBegin: func() {
			// Rotate provider in Registry right at the Ledger.BeginCall barrier
			// (after post-admission scope check, immediately before Dispatch).
			_ = reg.Register(newProv)
		},
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	svc := &Service{
		Registry: reg,
		Capacity: NewCapacityGate(CapacityPolicy{}),
		Refusals: providerretry.NewModelRefusalGate(),
	}
	svc.AttachCacheRefresh(ctx, CacheRefreshWiringConfig{
		Clock:           clk,
		TickCh:          make(chan time.Time),
		Ledger:          tracker,
		Tracker:         tracker,
		SpendSettings:   func(string) (cacherefresh.SpendSettings, int64) { return cacherefresh.SpendSettings{}, 0 },
		ReserveHeadroom: func(string, int64) (func(), bool) { return func() {}, true },
		RatesFor:        func(string, string) cacherefresh.RateSpec { return testRefreshRates() },
		// Use live Registry (ProviderLookup=nil, Screen=nil, CurrentScope=nil) to bind generation through dispatch.
	})
	defer func() { _ = svc.Close(context.Background()) }()

	fg := svc.WrapForegroundProvider(oldProv)
	if _, err := fg.Complete(ctx, makeDualTTLRefreshRequest("sess-rot", "coord", "claude-sonnet-4-6", "standing", "history")); err != nil {
		t.Fatalf("foreground turn 1: %v", err)
	}
	if !svc.CacheRefresh.TransferToPark(cacherefresh.Lease{
		SessionID: "sess-rot", AgentID: "coord", LeaseID: "L-rot",
		Triggers: []cacherefresh.WaitTriggerKind{cacherefresh.TriggerLocalProcess},
	}) {
		t.Fatal("expected park transfer")
	}

	clk.Advance(4*time.Minute + 35*time.Second)
	out := svc.CacheRefresh.Step(ctx, "sess-rot", "coord")
	if out.Succeeded || out.Reason != "dispatch_not_accepted" {
		t.Fatalf("expected dispatch_not_accepted on provider rotation at ledger barrier, got %+v", out)
	}
	if oldSends.Load() != 0 || newSends.Load() != 0 {
		t.Fatalf("provider rotation at ledger barrier must cause 0 physical sends, got old=%d new=%d", oldSends.Load(), newSends.Load())
	}
	tracker.mu.Lock()
	voided := len(tracker.voided)
	tracker.mu.Unlock()
	if voided != 1 {
		t.Fatalf("expected rotated pre-send call voided in ledger, got voided=%d", voided)
	}
}

func TestServiceCacheRefreshFlightBindingCancellationAndSupersession(t *testing.T) {
	t0 := time.Date(2026, 12, 13, 10, 0, 0, 0, time.UTC)

	t.Run("cancellation during screening sends zero and releases flight binding", func(t *testing.T) {
		clk := promptcachesim.NewFakeClock(t0)
		var sends atomic.Int32
		raw := &stubRefreshProvider{
			id:     "anthropic-cancel-screen",
			policy: testAnthropicDualTTLPolicy(),
			completeFn: func(_ context.Context, req modelcall.CompletionRequest) (*modelcall.Completion, error) {
				if req.IsCacheRefresh() {
					sends.Add(1)
				}
				return &modelcall.Completion{
					Content: "ok",
					Usage: modelcall.TokenUsage{
						Present: true, PromptTokens: 10000,
						CacheCreationInputTokens: 10000, CacheCreation1HInputTokens: 4000,
					},
				}, nil
			},
		}

		screenEntered := make(chan *cacherefresh.FlightBinding, 1)
		tracker := &hostRefreshLedgerTracker{}
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		svc := &Service{
			Capacity: NewCapacityGate(CapacityPolicy{}),
			Refusals: providerretry.NewModelRefusalGate(),
		}
		svc.AttachCacheRefresh(ctx, CacheRefreshWiringConfig{
			Clock:           clk,
			TickCh:          make(chan time.Time),
			Ledger:          tracker,
			Tracker:         tracker,
			SpendSettings:   func(string) (cacherefresh.SpendSettings, int64) { return cacherefresh.SpendSettings{}, 0 },
			ReserveHeadroom: func(string, int64) (func(), bool) { return func() {}, true },
			CurrentScope: func(string, string) cacherefresh.ScopeFingerprint {
				return cacherefresh.ScopeFingerprint{ProviderID: "anthropic-cancel-screen", Model: "claude-sonnet-4-6"}
			},
			RatesFor:       func(string, string) cacherefresh.RateSpec { return testRefreshRates() },
			ProviderLookup: func(string) (modelcall.Provider, error) { return raw, nil },
			Screen: func(sctx context.Context, _ modelcall.CompletionRequest) error {
				screenEntered <- cacherefresh.FlightFromContext(sctx)
				<-sctx.Done()
				return sctx.Err()
			},
		})
		defer func() { _ = svc.Close(context.Background()) }()

		fg := svc.WrapForegroundProvider(raw)
		_, _ = fg.Complete(ctx, makeDualTTLRefreshRequest("sess-cs", "coord", "claude-sonnet-4-6", "standing", "history"))
		if !svc.CacheRefresh.TransferToPark(cacherefresh.Lease{
			SessionID: "sess-cs", AgentID: "coord", LeaseID: "L-cs",
			Triggers: []cacherefresh.WaitTriggerKind{cacherefresh.TriggerLocalProcess},
		}) {
			t.Fatal("expected park transfer")
		}
		clk.Advance(4*time.Minute + 35*time.Second)

		stepDone := make(chan cacherefresh.RefreshOutcome, 1)
		go func() {
			stepDone <- svc.CacheRefresh.Step(ctx, "sess-cs", "coord")
		}()
		flight := <-screenEntered
		svc.CacheRefresh.CancelForForeground("sess-cs", "coord")
		out := <-stepDone
		if !out.Suppressed || sends.Load() != 0 {
			t.Fatalf("expected suppressed 0 sends on cancel during screening, got out=%+v sends=%d", out, sends.Load())
		}
		if _, stillHeld := flight.Approved(); stillHeld {
			t.Fatal("flight binding must be released after cancellation during screening")
		}
	})

	t.Run("cancellation after screening before admission sends zero and releases flight binding", func(t *testing.T) {
		clk := promptcachesim.NewFakeClock(t0)
		var sends atomic.Int32
		raw := &stubRefreshProvider{
			id:     "anthropic-cancel-postscreen",
			policy: testAnthropicDualTTLPolicy(),
			completeFn: func(_ context.Context, req modelcall.CompletionRequest) (*modelcall.Completion, error) {
				if req.IsCacheRefresh() {
					sends.Add(1)
				}
				return &modelcall.Completion{
					Content: "ok",
					Usage: modelcall.TokenUsage{
						Present: true, PromptTokens: 10000,
						CacheCreationInputTokens: 10000, CacheCreation1HInputTokens: 4000,
					},
				}, nil
			},
		}

		var capturedFlight *cacherefresh.FlightBinding
		tracker := &hostRefreshLedgerTracker{}
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		svc := &Service{
			Capacity: NewCapacityGate(CapacityPolicy{}),
			Refusals: providerretry.NewModelRefusalGate(),
		}
		svc.AttachCacheRefresh(ctx, CacheRefreshWiringConfig{
			Clock:           clk,
			TickCh:          make(chan time.Time),
			Ledger:          tracker,
			Tracker:         tracker,
			SpendSettings:   func(string) (cacherefresh.SpendSettings, int64) { return cacherefresh.SpendSettings{}, 0 },
			ReserveHeadroom: func(string, int64) (func(), bool) { return func() {}, true },
			CurrentScope: func(string, string) cacherefresh.ScopeFingerprint {
				return cacherefresh.ScopeFingerprint{ProviderID: "anthropic-cancel-postscreen", Model: "claude-sonnet-4-6"}
			},
			RatesFor:       func(string, string) cacherefresh.RateSpec { return testRefreshRates() },
			ProviderLookup: func(string) (modelcall.Provider, error) { return raw, nil },
			Screen: func(sctx context.Context, _ modelcall.CompletionRequest) error {
				capturedFlight = cacherefresh.FlightFromContext(sctx)
				// Cancel right as screening completes, before admission/dispatch.
				svc.CacheRefresh.CancelForForeground("sess-cp", "coord")
				return nil
			},
		})
		defer func() { _ = svc.Close(context.Background()) }()

		fg := svc.WrapForegroundProvider(raw)
		_, _ = fg.Complete(ctx, makeDualTTLRefreshRequest("sess-cp", "coord", "claude-sonnet-4-6", "standing", "history"))
		if !svc.CacheRefresh.TransferToPark(cacherefresh.Lease{
			SessionID: "sess-cp", AgentID: "coord", LeaseID: "L-cp",
			Triggers: []cacherefresh.WaitTriggerKind{cacherefresh.TriggerLocalProcess},
		}) {
			t.Fatal("expected park transfer")
		}
		clk.Advance(4*time.Minute + 35*time.Second)

		out := svc.CacheRefresh.Step(ctx, "sess-cp", "coord")
		if !out.Suppressed || sends.Load() != 0 {
			t.Fatalf("expected suppressed 0 sends on cancel after screening, got out=%+v sends=%d", out, sends.Load())
		}
		if capturedFlight == nil {
			t.Fatal("expected flight binding captured during screening")
		}
		if _, stillHeld := capturedFlight.Approved(); stillHeld {
			t.Fatal("flight binding must be released after post-screen cancellation")
		}
	})

	t.Run("superseded flight and replacement for same agent have isolated flight bindings", func(t *testing.T) {
		clk := promptcachesim.NewFakeClock(t0)
		oldScreenBlocked := make(chan *cacherefresh.FlightBinding, 1)
		releaseOldScreen := make(chan struct{})
		var screenCount atomic.Int32
		var refreshSends atomic.Int32
		var newFlight *cacherefresh.FlightBinding

		raw := &stubRefreshProvider{
			id:     "anthropic-supersede",
			policy: testAnthropicDualTTLPolicy(),
			completeFn: func(_ context.Context, req modelcall.CompletionRequest) (*modelcall.Completion, error) {
				if req.IsCacheRefresh() {
					refreshSends.Add(1)
					return &modelcall.Completion{
						Usage: modelcall.TokenUsage{Present: true, PromptTokens: 10000, CacheReadInputTokens: 10000},
					}, nil
				}
				return &modelcall.Completion{
					Content: "ok",
					Usage: modelcall.TokenUsage{
						Present: true, PromptTokens: 10000,
						CacheCreationInputTokens: 10000, CacheCreation1HInputTokens: 4000,
					},
				}, nil
			},
		}

		tracker := &hostRefreshLedgerTracker{}
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		svc := &Service{
			Capacity: NewCapacityGate(CapacityPolicy{}),
			Refusals: providerretry.NewModelRefusalGate(),
		}
		svc.AttachCacheRefresh(ctx, CacheRefreshWiringConfig{
			Clock:           clk,
			TickCh:          make(chan time.Time),
			Ledger:          tracker,
			Tracker:         tracker,
			SpendSettings:   func(string) (cacherefresh.SpendSettings, int64) { return cacherefresh.SpendSettings{}, 0 },
			ReserveHeadroom: func(string, int64) (func(), bool) { return func() {}, true },
			CurrentScope: func(string, string) cacherefresh.ScopeFingerprint {
				return cacherefresh.ScopeFingerprint{ProviderID: "anthropic-supersede", Model: "claude-sonnet-4-6"}
			},
			RatesFor:       func(string, string) cacherefresh.RateSpec { return testRefreshRates() },
			ProviderLookup: func(string) (modelcall.Provider, error) { return raw, nil },
			Screen: func(sctx context.Context, _ modelcall.CompletionRequest) error {
				n := screenCount.Add(1)
				f := cacherefresh.FlightFromContext(sctx)
				if n == 1 {
					oldScreenBlocked <- f
					<-releaseOldScreen
					return nil
				}
				newFlight = f
				return nil
			},
		})
		defer func() { _ = svc.Close(context.Background()) }()

		fg := svc.WrapForegroundProvider(raw)
		_, _ = fg.Complete(ctx, makeDualTTLRefreshRequest("sess-sup", "coord", "claude-sonnet-4-6", "standing", "history-1"))
		if !svc.CacheRefresh.TransferToPark(cacherefresh.Lease{
			SessionID: "sess-sup", AgentID: "coord", LeaseID: "L-old",
			Triggers: []cacherefresh.WaitTriggerKind{cacherefresh.TriggerLocalProcess},
		}) {
			t.Fatal("expected old park transfer")
		}
		clk.Advance(4*time.Minute + 35*time.Second)

		oldDone := make(chan cacherefresh.RefreshOutcome, 1)
		go func() {
			oldDone <- svc.CacheRefresh.Step(ctx, "sess-sup", "coord")
		}()
		oldFlight := <-oldScreenBlocked

		// Supersede old flight with a new foreground turn + new park lease for the SAME agent
		// while the old flight is still blocked in screening!
		_, _ = fg.Complete(ctx, makeDualTTLRefreshRequest("sess-sup", "coord", "claude-sonnet-4-6", "standing", "history-2"))
		if !svc.CacheRefresh.TransferToPark(cacherefresh.Lease{
			SessionID: "sess-sup", AgentID: "coord", LeaseID: "L-new",
			Triggers: []cacherefresh.WaitTriggerKind{cacherefresh.TriggerLocalProcess},
		}) {
			t.Fatal("expected replacement park transfer")
		}
		clk.Advance(4*time.Minute + 35*time.Second)

		// Replacement flight runs and succeeds with its own isolated FlightBinding.
		newOut := svc.CacheRefresh.Step(ctx, "sess-sup", "coord")
		if !newOut.Succeeded || refreshSends.Load() != 1 {
			t.Fatalf("expected replacement flight to succeed cleanly, got out=%+v sends=%d", newOut, refreshSends.Load())
		}

		// Now unblock the superseded old flight: it MUST NOT send or disturb the replacement!
		close(releaseOldScreen)
		oldOut := <-oldDone
		if oldOut.Succeeded || refreshSends.Load() != 1 {
			t.Fatalf("superseded flight must not send or succeed, got oldOut=%+v sends=%d", oldOut, refreshSends.Load())
		}
		if oldFlight == newFlight || oldFlight.Gen == newFlight.Gen {
			t.Fatal("superseded and replacement flights must have distinct FlightBindings")
		}
		if _, held := oldFlight.Approved(); held {
			t.Fatal("old flight binding must be released")
		}
		if _, held := newFlight.Approved(); held {
			t.Fatal("new flight binding must be released")
		}
	})
}

type blockingTailStreamProvider struct {
	*stubRefreshProvider
	releaseClose chan struct{}
}

func (p *blockingTailStreamProvider) Stream(_ context.Context, _ modelcall.CompletionRequest) (<-chan modelcall.StreamChunk, error) {
	ch := make(chan modelcall.StreamChunk, 2)
	go func() {
		defer close(ch)
		ch <- modelcall.StreamChunk{
			Content: "calling tool",
			Done:    true,
			Usage: modelcall.TokenUsage{
				Present:                    true,
				PromptTokens:               30000,
				CompletionTokens:           50,
				CacheCreationInputTokens:   30000,
				CacheCreation1HInputTokens: 20000,
			},
		}
		<-p.releaseClose
	}()
	return ch, nil
}

func TestForegroundStreamRecordsCandidateBeforeTerminalChunk(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	clk := promptcachesim.NewFakeClock(time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC))
	releaseClose := make(chan struct{})
	defer close(releaseClose)

	stub := &blockingTailStreamProvider{
		stubRefreshProvider: &stubRefreshProvider{
			id:     "anthropic-stream-order",
			policy: testAnthropicDualTTLPolicy(),
		},
		releaseClose: releaseClose,
	}
	tracker := &hostRefreshLedgerTracker{}
	svc := &Service{
		Capacity: NewCapacityGate(CapacityPolicy{}),
		Refusals: providerretry.NewModelRefusalGate(),
	}
	svc.AttachCacheRefresh(ctx, CacheRefreshWiringConfig{
		Clock:           clk,
		TickCh:          make(chan time.Time),
		Ledger:          tracker,
		Tracker:         tracker,
		SpendSettings:   func(string) (cacherefresh.SpendSettings, int64) { return cacherefresh.SpendSettings{}, 0 },
		ReserveHeadroom: func(string, int64) (func(), bool) { return func() {}, true },
		CurrentScope: func(string, string) cacherefresh.ScopeFingerprint {
			return cacherefresh.ScopeFingerprint{ProviderID: "anthropic-stream-order", Model: "claude-sonnet-4-6"}
		},
		RatesFor:       func(string, string) cacherefresh.RateSpec { return testRefreshRates() },
		ProviderLookup: func(string) (modelcall.Provider, error) { return stub, nil },
		Screen:         func(context.Context, modelcall.CompletionRequest) error { return nil },
	})
	defer func() { _ = svc.Close(context.Background()) }()

	fg := svc.WrapForegroundProvider(stub)
	stream, err := fg.Stream(ctx, makeDualTTLRefreshRequest("sess-stream-order", "coord", "claude-sonnet-4-6", "standing", "history"))
	if err != nil {
		t.Fatalf("Stream: %v", err)
	}
	var gotDone bool
	for chunk := range stream {
		if chunk.Done {
			gotDone = true
			// Inner provider channel is still open; TransferToPark MUST succeed
			// immediately on the terminal chunk without racing channel close.
			if !svc.CacheRefresh.TransferToPark(cacherefresh.Lease{
				SessionID: "sess-stream-order",
				AgentID:   "coord",
				LeaseID:   "L-stream-order",
				Triggers:  []cacherefresh.WaitTriggerKind{cacherefresh.TriggerSessionProgram},
			}) {
				t.Fatal("TransferToPark returned false on terminal chunk before inner stream closed")
			}
			break
		}
	}
	if !gotDone {
		t.Fatal("expected terminal chunk")
	}
	if !svc.CacheRefresh.HasActivePark("sess-stream-order", "coord") {
		t.Fatal("expected active park after terminal-chunk TransferToPark")
	}
}

func TestStandingSplitReuseInvalidationAndLineageBinding(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	clk := promptcachesim.NewFakeClock(time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC))

	var mu sync.Mutex
	curScope := cacherefresh.ScopeFingerprint{
		ProviderID:     "anthropic-split",
		Model:          "claude-sonnet-4-6",
		CacheNamespace: "anthropic-split|claude-sonnet-4-6|explicit_breakpoints",
		Route:          "https://api.anthropic.com",
		Credential:     "gen:1|trust:remote",
		Policy:         "rev:1|srev:1",
		Controls:       "thinking:off",
		Lineage:        "ord:1|seq:1",
	}
	var turnIdx int
	var refreshSends atomic.Int32
	stub := &stubRefreshProvider{
		id:     "anthropic-split",
		policy: testAnthropicDualTTLPolicy(),
		completeFn: func(_ context.Context, req modelcall.CompletionRequest) (*modelcall.Completion, error) {
			if req.IsCacheRefresh() {
				refreshSends.Add(1)
				return &modelcall.Completion{
					Usage: modelcall.TokenUsage{Present: true, PromptTokens: 30000, CacheReadInputTokens: 30000},
				}, nil
			}
			mu.Lock()
			turnIdx++
			n := turnIdx
			mu.Unlock()
			if n == 1 {
				return &modelcall.Completion{
					Content: "turn1",
					Usage: modelcall.TokenUsage{
						Present:                    true,
						PromptTokens:               24000,
						CompletionTokens:           40,
						CacheCreationInputTokens:   24000,
						CacheCreation1HInputTokens: 20000,
					},
				}, nil
			}
			return &modelcall.Completion{
				Content: "turn2",
				Usage: modelcall.TokenUsage{
					Present:                  true,
					PromptTokens:             30000,
					CompletionTokens:         40,
					CacheReadInputTokens:     24000,
					CacheCreationInputTokens: 6000,
				},
			}, nil
		},
	}

	tracker := &hostRefreshLedgerTracker{}
	svc := &Service{
		Capacity: NewCapacityGate(CapacityPolicy{}),
		Refusals: providerretry.NewModelRefusalGate(),
	}
	svc.AttachCacheRefresh(ctx, CacheRefreshWiringConfig{
		Clock:           clk,
		TickCh:          make(chan time.Time),
		Ledger:          tracker,
		Tracker:         tracker,
		SpendSettings:   func(string) (cacherefresh.SpendSettings, int64) { return cacherefresh.SpendSettings{}, 0 },
		ReserveHeadroom: func(string, int64) (func(), bool) { return func() {}, true },
		CurrentScope: func(string, string) cacherefresh.ScopeFingerprint {
			mu.Lock()
			defer mu.Unlock()
			return curScope
		},
		RatesFor:       func(string, string) cacherefresh.RateSpec { return testRefreshRates() },
		ProviderLookup: func(string) (modelcall.Provider, error) { return stub, nil },
		Screen:         func(context.Context, modelcall.CompletionRequest) error { return nil },
	})
	defer func() { _ = svc.Close(context.Background()) }()

	fg := svc.WrapForegroundProvider(stub)
	baseTool := []tools.ToolMeta{{Name: "read_file", Description: "read"}}

	seedCold := func(sessID string, baseScope cacherefresh.ScopeFingerprint) {
		mu.Lock()
		turnIdx = 0
		curScope = baseScope
		mu.Unlock()
		req := makeDualTTLRefreshRequest(sessID, "coord", "claude-sonnet-4-6", "standing-v1", "history-1")
		req.Tools = baseTool
		if _, err := fg.Complete(ctx, req); err != nil {
			t.Fatalf("cold turn (%s): %v", sessID, err)
		}
	}

	// 1. Advancing transcript Lineage reuses standing split AND keeps parked
	// CandidatePrefix strictly Lineage-bound.
	seedCold("sess-lineage", curScope)
	mu.Lock()
	curScope.Lineage = "ord:3|seq:3"
	mu.Unlock()
	warmReq := makeDualTTLRefreshRequest("sess-lineage", "coord", "claude-sonnet-4-6", "standing-v1", "history-2")
	warmReq.Tools = baseTool
	if _, err := fg.Complete(ctx, warmReq); err != nil {
		t.Fatalf("warm turn: %v", err)
	}
	if !svc.CacheRefresh.TransferToPark(cacherefresh.Lease{
		SessionID: "sess-lineage", AgentID: "coord", LeaseID: "L-lin",
		Triggers: []cacherefresh.WaitTriggerKind{cacherefresh.TriggerLocalProcess},
	}) {
		t.Fatal("expected standing split reuse across advancing transcript lineage")
	}
	// Mutating Lineage while parked MUST suppress refresh with 0 sends.
	mu.Lock()
	curScope.Lineage = "ord:3|seq:99"
	mu.Unlock()
	clk.Advance(4*time.Minute + 35*time.Second)
	out := svc.CacheRefresh.Step(ctx, "sess-lineage", "coord")
	if !out.Suppressed || out.Reason != "scope_changed" || refreshSends.Load() != 0 {
		t.Fatalf("expected parked candidate to remain lineage-bound (scope_changed, 0 sends), got out=%+v sends=%d", out, refreshSends.Load())
	}

	// 2. Credential, Policy, standing content, and Tools changes MUST each
	// invalidate standing split reuse immediately.
	cases := []struct {
		name   string
		mutate func(s *cacherefresh.ScopeFingerprint, req *modelcall.CompletionRequest)
	}{
		{
			name: "credential_change",
			mutate: func(s *cacherefresh.ScopeFingerprint, _ *modelcall.CompletionRequest) {
				s.Credential = "gen:2|trust:remote"
			},
		},
		{
			name: "policy_change",
			mutate: func(s *cacherefresh.ScopeFingerprint, _ *modelcall.CompletionRequest) {
				s.Policy = "rev:2|srev:1"
			},
		},
		{
			name: "standing_content_change",
			mutate: func(_ *cacherefresh.ScopeFingerprint, req *modelcall.CompletionRequest) {
				req.Messages[0].Content = "standing-v2"
			},
		},
		{
			name: "tools_change",
			mutate: func(_ *cacherefresh.ScopeFingerprint, req *modelcall.CompletionRequest) {
				req.Tools = []tools.ToolMeta{{Name: "read_file", Description: "read"}, {Name: "write_file", Description: "write"}}
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sessID := "sess-" + tc.name
			base := cacherefresh.ScopeFingerprint{
				ProviderID:     "anthropic-split",
				Model:          "claude-sonnet-4-6",
				CacheNamespace: "anthropic-split|claude-sonnet-4-6|explicit_breakpoints",
				Route:          "https://api.anthropic.com",
				Credential:     "gen:1|trust:remote",
				Policy:         "rev:1|srev:1",
				Controls:       "thinking:off",
				Lineage:        "ord:1|seq:1",
			}
			seedCold(sessID, base)
			// Consume turn 1 handoff so only a valid turn 2 candidate can arm park.
			svc.CacheRefresh.DropHandoff(sessID, "coord")

			nextScope := base
			nextScope.Lineage = "ord:3|seq:3"
			nextReq := makeDualTTLRefreshRequest(sessID, "coord", "claude-sonnet-4-6", "standing-v1", "history-2")
			nextReq.Tools = baseTool
			tc.mutate(&nextScope, &nextReq)
			mu.Lock()
			curScope = nextScope
			mu.Unlock()
			if _, err := fg.Complete(ctx, nextReq); err != nil {
				t.Fatalf("warm turn (%s): %v", tc.name, err)
			}
			if svc.CacheRefresh.TransferToPark(cacherefresh.Lease{
				SessionID: sessID, AgentID: "coord", LeaseID: "L-" + tc.name,
				Triggers: []cacherefresh.WaitTriggerKind{cacherefresh.TriggerLocalProcess},
			}) {
				t.Fatalf("expected standing split invalidation on %s (TransferToPark must return false)", tc.name)
			}
		})
	}
}
