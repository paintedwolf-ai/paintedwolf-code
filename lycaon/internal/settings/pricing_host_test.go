package settings_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/configlayout"
	"github.com/lycaon/lycaon/internal/cost"
	"github.com/lycaon/lycaon/internal/cost/costtest"
	"github.com/lycaon/lycaon/internal/modelfeed"
	"github.com/lycaon/lycaon/internal/modelfeed/modelfeedtest"
	"github.com/lycaon/lycaon/internal/pricing"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/testutil"
	wire "github.com/lycaon/lycaon/pkg/api"
)

type countingFetcher struct {
	n atomic.Int32
}

func (c *countingFetcher) Get(context.Context, string) ([]byte, error) {
	c.n.Add(1)
	return nil, nil
}

func newHostFeed(t *testing.T) *modelfeed.Feed {
	t.Helper()
	body, err := os.ReadFile(filepath.Join(configlayout.FindModuleRoot(), "internal", "pricing", "testdata", "models-dev", "api.json"))
	testutil.FailErr(t, "read fixture", err)
	return modelfeedtest.Publish(t, body)
}

type stubKinds struct{}

func (stubKinds) PricedAsModelID(_, model string) string { return model }

func (stubKinds) LocalFree(instanceID string) bool { return instanceID == "local-1" }

func (stubKinds) ProviderKind(instanceID string) (string, bool) {
	switch instanceID {
	case "fireworks-1":
		return "fireworks", true
	case "openai", "openai-1":
		return "openai", true
	default:
		return "", false
	}
}

func TestPricingHostKillSwitchQuiet(t *testing.T) {
	store, err := settings.NewPricingStoreAt(filepath.Join(t.TempDir(), "pricing.yaml"))
	testutil.FailErr(t, "NewPricingStoreAt", err)
	cfg, err := pricing.LoadSourcesConfig()
	testutil.FailErr(t, "LoadSourcesConfig", err)

	fetcher := &countingFetcher{}
	tracker := costtest.NewTracker(t, cost.NoopPricer{})
	host := &settings.PricingHost{
		Store:     store,
		Catalog:   cfg,
		CacheDir:  t.TempDir(),
		Tracker:   tracker,
		GetBytes:  fetcher.Get,
		ModelFeed: newHostFeed(t),
		Kinds:     stubKinds{},
	}

	off := false
	testutil.FailErr(t, "PutGlobal off", store.PutGlobal(settings.PricingUserOverlay{
		CostTrackingEnabled: &off,
		Sources: []settings.PricingSourcePref{
			{ID: "models-dev", Enabled: true},
			{ID: "litellm", Enabled: false},
			{ID: "ai-pricing-fyi", Enabled: false},
		},
	}))
	testutil.FailErr(t, "SyncFromStore off", host.SyncFromStore(context.Background()))
	if fetcher.n.Load() != 0 {
		t.Fatalf("tracking off must not fetch; got %d", fetcher.n.Load())
	}
	testutil.FailErr(t, "begin local call while tracking is off", tracker.BeginCall(t.Context(), cost.UsageEvent{
		ID: "local-off", SessionID: "session-local", ProviderID: "local-1", Model: "local-model",
	}))
	testutil.FailErr(t, "mark local call unknown", tracker.MarkCallUnknown(t.Context(), "local-off"))
	localSummary, err := tracker.Summary(t.Context(), "session", "session-local", "")
	testutil.FailErr(t, "summarize local call", err)
	if localSummary.UnknownCalls != 1 || localSummary.UnknownChargedCalls != 0 {
		t.Fatalf("tracking-off local classification = %+v, want one no-charge unknown call", localSummary)
	}

	on := true
	testutil.FailErr(t, "PutGlobal on", store.PutGlobal(settings.PricingUserOverlay{
		CostTrackingEnabled: &on,
		Sources: []settings.PricingSourcePref{
			{ID: "models-dev", Enabled: true},
			{ID: "litellm", Enabled: false},
			{ID: "ai-pricing-fyi", Enabled: false},
		},
	}))
	testutil.FailErr(t, "SyncFromStore on", host.SyncFromStore(context.Background()))
	waitPricingSettled(t, host)
	if fetcher.n.Load() != 0 {
		t.Fatalf("models-dev must project from modelfeed without HTTP; got %d", fetcher.n.Load())
	}

	est, err := tracker.Estimate(context.Background(), "openai-1", "gpt-4.1", cost.TokenUsage{
		PromptTokens: 1000, CompletionTokens: 1000,
	})
	testutil.FailErr(t, "Estimate", err)
	if est.Unpriced || est.PricingSource != "models-dev" {
		t.Fatalf("est = %+v", est)
	}
}

func TestPricingHostRejectsRefreshForDisabledSourceWithoutFetching(t *testing.T) {
	store, err := settings.NewPricingStoreAt(filepath.Join(t.TempDir(), "pricing.yaml"))
	testutil.FailErr(t, "NewPricingStoreAt", err)
	cfg, err := pricing.LoadSourcesConfig()
	testutil.FailErr(t, "LoadSourcesConfig", err)
	on := true
	testutil.FailErr(t, "PutGlobal", store.PutGlobal(settings.PricingUserOverlay{
		CostTrackingEnabled: &on,
		Sources: []settings.PricingSourcePref{
			{ID: "models-dev", Enabled: true},
			{ID: "litellm", Enabled: false},
			{ID: "ai-pricing-fyi", Enabled: false},
		},
	}))
	fetcher := &countingFetcher{}
	host := &settings.PricingHost{
		Store: store, Catalog: cfg, CacheDir: t.TempDir(),
		Tracker: costtest.NewTracker(t, cost.NoopPricer{}), GetBytes: fetcher.Get,
		ModelFeed: newHostFeed(t), Kinds: stubKinds{},
	}
	_, err = host.RefreshSource(context.Background(), "litellm")
	if !errors.Is(err, settings.ErrPricingSourceDisabled) {
		t.Fatalf("error = %v, want ErrPricingSourceDisabled", err)
	}
	if fetcher.n.Load() != 0 {
		t.Fatalf("disabled refresh must not fetch; got %d requests", fetcher.n.Load())
	}
}

func TestPricingHostRefreshErrorsStayStructured(t *testing.T) {
	store, err := settings.NewPricingStoreAt(filepath.Join(t.TempDir(), "pricing.yaml"))
	testutil.FailErr(t, "NewPricingStoreAt", err)
	cfg, err := pricing.LoadSourcesConfig()
	testutil.FailErr(t, "LoadSourcesConfig", err)
	off := false
	testutil.FailErr(t, "PutGlobal", store.PutGlobal(settings.PricingUserOverlay{
		CostTrackingEnabled: &off,
		Sources:             []settings.PricingSourcePref{{ID: "models-dev", Enabled: true}},
	}))
	host := &settings.PricingHost{Store: store, Catalog: cfg, Tracker: costtest.NewTracker(t, cost.NoopPricer{})}

	_, err = host.RefreshSource(t.Context(), "models-dev")
	if !errors.Is(err, settings.ErrCostTrackingDisabled) {
		t.Fatalf("disabled tracking error = %v", err)
	}
	if code := settings.RefreshErrorCode(err); code != wire.ApiErrorCodePricingSourceDisabled {
		t.Fatalf("mapped disabled error = %q", code)
	}

	_, err = host.RefreshSource(t.Context(), "missing")
	if !errors.Is(err, pricing.ErrUnknownID) {
		t.Fatalf("unknown source error = %v", err)
	}
}

func TestPricingHostAutoRefreshRetriesFailedSource(t *testing.T) {
	store, err := settings.NewPricingStoreAt(filepath.Join(t.TempDir(), "pricing.yaml"))
	testutil.FailErr(t, "NewPricingStoreAt", err)
	cfg, err := pricing.LoadSourcesConfig()
	testutil.FailErr(t, "LoadSourcesConfig", err)

	// Auto-refresh retries a source with an invalid cached response.
	good, err := os.ReadFile(filepath.Join(configlayout.FindModuleRoot(), "internal", "pricing", "testdata", "litellm", "model_prices.json"))
	testutil.FailErr(t, "read litellm fixture", err)
	fetcher := &flakyFetcher{bodies: [][]byte{[]byte("not-json{{{"), good}}
	tracker := costtest.NewTracker(t, cost.NoopPricer{})
	host := &settings.PricingHost{
		Store:           store,
		Catalog:         cfg,
		CacheDir:        t.TempDir(),
		Tracker:         tracker,
		GetBytes:        fetcher.Get,
		ModelFeed:       newHostFeed(t),
		Kinds:           stubKinds{},
		RefreshInterval: 20 * time.Millisecond,
	}

	on := true
	testutil.FailErr(t, "PutGlobal on", store.PutGlobal(settings.PricingUserOverlay{
		CostTrackingEnabled: &on,
		Sources: []settings.PricingSourcePref{
			{ID: "models-dev", Enabled: false},
			{ID: "litellm", Enabled: true},
			{ID: "ai-pricing-fyi", Enabled: false},
		},
	}))
	testutil.FailErr(t, "SyncFromStore", host.SyncFromStore(context.Background()))
	waitPricingSettled(t, host)
	if status := pricingSourceStatus(host, "litellm"); status != string(pricing.StatusError) {
		t.Fatalf("first fetch status = %q, want error", status)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	host.StartAutoRefresh(ctx)

	for pricingSourceStatus(host, "litellm") != string(pricing.StatusOK) {
		if t.Context().Err() != nil {
			t.Fatalf("litellm never recovered; status = %q", pricingSourceStatus(host, "litellm"))
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestPricingHostApplySettingsDoesNotWaitForFetch(t *testing.T) {
	store, err := settings.NewPricingStoreAt(filepath.Join(t.TempDir(), "pricing.yaml"))
	testutil.FailErr(t, "NewPricingStoreAt", err)
	cfg, err := pricing.LoadSourcesConfig()
	testutil.FailErr(t, "LoadSourcesConfig", err)
	good, err := os.ReadFile(filepath.Join(configlayout.FindModuleRoot(), "internal", "pricing", "testdata", "litellm", "model_prices.json"))
	testutil.FailErr(t, "read litellm fixture", err)

	fetcher := &gatedFetcher{release: make(chan struct{}), body: good}
	tracker := costtest.NewTracker(t, cost.NoopPricer{})
	host := &settings.PricingHost{
		Store: store, Catalog: cfg, CacheDir: t.TempDir(),
		Tracker: tracker, GetBytes: fetcher.Get,
		ModelFeed: newHostFeed(t), Kinds: stubKinds{},
	}
	var settled atomic.Int32
	host.SetOnRefreshSettled(func() { settled.Add(1) })

	on := true
	done := make(chan error, 1)
	go func() {
		done <- host.ApplySettings(t.Context(), func(settings.PricingEffective) settings.PricingUserOverlay {
			return settings.PricingUserOverlay{
				CostTrackingEnabled: &on,
				Sources: []settings.PricingSourcePref{
					{ID: "models-dev", Enabled: false},
					{ID: "litellm", Enabled: true},
					{ID: "ai-pricing-fyi", Enabled: false},
				},
			}
		})
	}()
	select {
	case err := <-done:
		testutil.FailErr(t, "ApplySettings", err)
	case <-t.Context().Done():
		close(fetcher.release)
		t.Fatal("ApplySettings waited on the feed fetch")
	}

	meta := pricingSourceMeta(host, "litellm")
	if !meta.Refreshing || !meta.Enabled {
		t.Fatalf("litellm meta while fetch blocked = %+v, want enabled and refreshing", meta)
	}
	if settled.Load() != 0 {
		t.Fatalf("settled callback ran before the fetch finished")
	}

	close(fetcher.release)
	waitPricingSettled(t, host)
	if status := pricingSourceStatus(host, "litellm"); status != string(pricing.StatusOK) {
		t.Fatalf("litellm status after fetch = %q, want ok", status)
	}
	if settled.Load() != 1 {
		t.Fatalf("settled callback count = %d, want 1", settled.Load())
	}
	est, err := tracker.Estimate(t.Context(), "openai-1", "gpt-4.1", cost.TokenUsage{PromptTokens: 1000, CompletionTokens: 1000})
	testutil.FailErr(t, "Estimate", err)
	if est.Unpriced || est.PricingSource != "litellm" {
		t.Fatalf("estimate after background fetch = %+v, want priced by litellm", est)
	}
}

// gatedFetcher holds every request until release closes.
type gatedFetcher struct {
	release chan struct{}
	body    []byte
}

func (g *gatedFetcher) Get(ctx context.Context, _ string) ([]byte, error) {
	select {
	case <-g.release:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	return g.body, nil
}

func waitPricingSettled(t *testing.T, host *settings.PricingHost) {
	t.Helper()
	for {
		busy := false
		for _, m := range host.AvailableSources() {
			busy = busy || m.Refreshing
		}
		if !busy {
			return
		}
		if t.Context().Err() != nil {
			t.Fatal("pricing fetches never settled")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func pricingSourceMeta(host *settings.PricingHost, id string) wire.PricingSourceMeta {
	for _, m := range host.AvailableSources() {
		if m.ID == id {
			return m
		}
	}
	return wire.PricingSourceMeta{}
}

func pricingSourceStatus(host *settings.PricingHost, id string) string {
	for _, m := range host.AvailableSources() {
		if m.ID == id {
			return string(m.Status)
		}
	}
	return ""
}

// flakyFetcher repeats its final response.
type flakyFetcher struct {
	mu     sync.Mutex
	bodies [][]byte
	calls  int
}

func (f *flakyFetcher) Get(context.Context, string) ([]byte, error) {
	f.mu.Lock()
	idx := f.calls
	if idx >= len(f.bodies) {
		idx = len(f.bodies) - 1
	}
	body := f.bodies[idx]
	f.calls++
	f.mu.Unlock()
	return body, nil
}

// heldHostFeed answers Document only once released, whatever its context says.
type heldHostFeed struct {
	*modelfeed.Feed
	release chan struct{}
}

func (h *heldHostFeed) Document(ctx context.Context) (*modelfeed.Document, error) {
	<-h.release
	return h.Feed.Document(ctx)
}

func TestPricingHostCloseStopsWaitingWithItsContext(t *testing.T) {
	store, err := settings.NewPricingStoreAt(filepath.Join(t.TempDir(), "pricing.yaml"))
	testutil.FailErr(t, "NewPricingStoreAt", err)
	cfg, err := pricing.LoadSourcesConfig()
	testutil.FailErr(t, "LoadSourcesConfig", err)
	feed := &heldHostFeed{Feed: newHostFeed(t), release: make(chan struct{})}
	host := &settings.PricingHost{
		Store: store, Catalog: cfg, CacheDir: t.TempDir(),
		Tracker:   costtest.NewTracker(t, cost.NoopPricer{}),
		GetBytes:  (&countingFetcher{}).Get,
		ModelFeed: feed, Kinds: stubKinds{},
	}
	// The default selection fetches models-dev, which the held feed never answers.
	testutil.FailErr(t, "SyncFromStore", host.SyncFromStore(t.Context()))
	if meta := pricingSourceMeta(host, "models-dev"); !meta.Refreshing {
		t.Fatalf("models-dev meta = %+v, want refreshing", meta)
	}

	ended, cancel := context.WithCancel(t.Context())
	cancel()
	if err := host.Close(ended); !errors.Is(err, context.Canceled) {
		t.Fatalf("Close with an ended context = %v, want context.Canceled", err)
	}
	if meta := pricingSourceMeta(host, "models-dev"); !meta.Refreshing {
		t.Fatalf("models-dev meta after an unfinished close = %+v, want still refreshing", meta)
	}

	close(feed.release)
	testutil.FailErr(t, "Close after the fetch settled", host.Close(t.Context()))
	if meta := pricingSourceMeta(host, "models-dev"); meta.Refreshing {
		t.Fatalf("models-dev meta after close = %+v, want settled", meta)
	}
}

func TestPricingHostCloseWaitsForInFlightRefreshAndRefusesAfterClose(t *testing.T) {
	store, err := settings.NewPricingStoreAt(filepath.Join(t.TempDir(), "pricing.yaml"))
	testutil.FailErr(t, "NewPricingStoreAt", err)
	cfg, err := pricing.LoadSourcesConfig()
	testutil.FailErr(t, "LoadSourcesConfig", err)

	started := make(chan struct{})
	release := make(chan struct{})
	var fetches atomic.Int32
	host := &settings.PricingHost{
		Store:    store,
		Catalog:  cfg,
		CacheDir: t.TempDir(),
		Tracker:  costtest.NewTracker(t, cost.NoopPricer{}),
		GetBytes: func(ctx context.Context, _ string) ([]byte, error) {
			if fetches.Add(1) == 1 {
				close(started)
				<-release
			}
			return nil, ctx.Err()
		},
		ModelFeed: newHostFeed(t),
		Kinds:     stubKinds{},
	}

	on := true
	testutil.FailErr(t, "PutGlobal", store.PutGlobal(settings.PricingUserOverlay{
		CostTrackingEnabled: &on,
		Sources: []settings.PricingSourcePref{
			{ID: "models-dev", Enabled: false},
			{ID: "litellm", Enabled: true},
			{ID: "ai-pricing-fyi", Enabled: false},
		},
	}))

	refreshDone := make(chan error, 1)
	go func() {
		_, rerr := host.RefreshSource(t.Context(), "litellm")
		refreshDone <- rerr
	}()
	<-started

	shortCtx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	if err := host.Close(shortCtx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Close with in-flight manual RefreshSource = %v, want context.DeadlineExceeded", err)
	}

	close(release)
	<-refreshDone
	testutil.FailErr(t, "Close after manual refresh finished", host.Close(t.Context()))

	callsBefore := fetches.Load()
	if _, err := host.RefreshSource(t.Context(), "litellm"); err == nil {
		t.Fatal("RefreshSource after Close succeeded, want error")
	}
	if fetches.Load() != callsBefore {
		t.Fatalf("RefreshSource after Close invoked fetcher (%d -> %d)", callsBefore, fetches.Load())
	}
}
