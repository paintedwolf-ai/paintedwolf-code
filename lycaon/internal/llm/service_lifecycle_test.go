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
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/configdir"
	"github.com/lycaon/lycaon/internal/cost"
	"github.com/lycaon/lycaon/internal/llm/cacherefresh"
	"github.com/lycaon/lycaon/internal/llm/credentials/credentialstest"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/llm/providerprofile"
	"github.com/lycaon/lycaon/internal/llm/providerretry"
	"github.com/lycaon/lycaon/internal/llm/providers/anthropic"
	"github.com/lycaon/lycaon/internal/llm/providers/nativegen"
	"github.com/lycaon/lycaon/internal/modelstore"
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

func (f *hostRefreshLedgerTracker) SessionTotal(_ context.Context, _ string) (int64, error) {
	return 0, nil
}

func (f *hostRefreshLedgerTracker) MonthlyTotal(_ context.Context) (int64, error) { return 0, nil }

func TestServiceCacheRefreshHostComposedScheduledFlow(t *testing.T) {
	t0 := time.Date(2026, 12, 13, 9, 0, 0, 0, time.UTC)
	clk := promptcachesim.NewFakeClock(t0)
	sim := promptcachesim.NewSimulator(clk)
	prof := promptcachesim.ResolveProfile(providerprofile.Anthropic().PromptCache, promptcachesim.GrammarAnthropicMessages, "claude-sonnet-4-6")
	counter := promptcachesim.NewFixtureCounter("pc12-host", func(s string) int { return max(1, len(s)/4) })

	var mu sync.Mutex
	var capturedBodies [][]byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		capturedBodies = append(capturedBodies, body)
		mu.Unlock()
		parsed, err := promptcachesim.ParseAnthropicRequest(body, prof, counter, promptcachesim.ParseOptions{})
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		res := sim.Simulate(promptcachesim.SimRequest{
			Profile:   prof,
			Namespace: promptcachesim.Namespace{RouteID: "anthropic-host", Model: "claude-sonnet-4-6"},
			Parsed:    parsed,
		})
		write1H := res.Billing.WriteByTTL[time.Hour]
		writeTotal := res.Billing.TotalWrites()
		resp := map[string]any{
			"id":          "msg_host_refresh",
			"type":        "message",
			"role":        "assistant",
			"model":       "claude-sonnet-4-6",
			"content":     []map[string]any{{"type": "text", "text": "ok"}},
			"stop_reason": "end_turn",
			"usage": map[string]any{
				"input_tokens":                res.Billing.Uncached,
				"output_tokens":               0,
				"cache_read_input_tokens":     res.Billing.Read,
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

	rawProvider := anthropic.New("anthropic-host", srv.URL, "fixture-key", "claude-sonnet-4-6", providerprofile.Anthropic())
	t.Cleanup(rawProvider.CloseIdleConnections)

	tracker := &hostRefreshLedgerTracker{recCh: make(chan cost.UsageEvent, 4)}
	tickCh := make(chan time.Time, 4)
	scope := cacherefresh.ScopeFingerprint{
		ProviderID:     "anthropic-host",
		Model:          "claude-sonnet-4-6",
		CacheNamespace: "anthropic-host|claude-sonnet-4-6|explicit_breakpoints",
		Route:          "anthropic-host",
	}
	rates := cacherefresh.RateSpec{
		Known:                    true,
		BaseInputNanoPerToken:    3000,
		CacheReadNanoPerToken:    300,
		CacheWrite5MNanoPerToken: 3750,
		CacheWrite1HNanoPerToken: 6000,
	}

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
	if !svc.CacheRefresh.EnterPark(cacherefresh.Lease{
		SessionID: "sess-host-1",
		AgentID:   "coordinator",
		LeaseID:   "lease-host-1",
		Triggers:  []cacherefresh.WaitTrigger{cacherefresh.TriggerLongRunningCommand},
	}) {
		t.Fatal("expected EnterPark to arm eligible typed wait")
	}

	clk.Advance(4*time.Minute + 40*time.Second)
	tickCh <- clk.Now()

	select {
	case ev := <-tracker.recCh:
		if ev.Caller != modelcall.DispatchPurposeRefresh {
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
