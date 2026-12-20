package llm

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/lycaon/lycaon/internal/llm/compaction"
	"github.com/lycaon/lycaon/internal/llm/credentials/credentialstest"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/llm/modelinfo"
	"github.com/lycaon/lycaon/internal/llm/providerprofile"
	"github.com/lycaon/lycaon/internal/llm/providers/openaicompat"
	"github.com/lycaon/lycaon/internal/modelfeed"
	"github.com/lycaon/lycaon/internal/testutil"
)

const feedOnlyModel = "feed-only-model"

// feedOnlyRegistry discovers ids without lengths, so only the feed knows the window.
func feedOnlyRegistry(t *testing.T, feedWindow int, localModels string) (*Registry, *atomic.Int32) {
	t.Helper()
	hits := &atomic.Int32{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		_ = json.NewEncoder(w).Encode(map[string]any{"data": []map[string]string{{"id": feedOnlyModel}}})
	}))
	t.Cleanup(server.Close)
	catalog := mustCatalogCloneShipToLocal(t, "providers:\n  - id: hosted\n    kind: openai\n    base_url: "+server.URL+"/v1\n    api_key_env: \"\"\n    models: "+localModels+"\n"+MinimalShipHTTPRetryYAML)
	creds := credentialstest.Open(t, filepath.Join(t.TempDir(), "credential-vault.age"))
	testutil.FailErr(t, "set key", creds.Set("hosted", "test-key"))
	reg, err := fixtureRegistry(t, catalog, creds, nil)
	testutil.FailErr(t, "build registry", err)
	t.Cleanup(func() { testutil.FailErr(t, "close discovery", reg.discovery.Close(context.Background())) })
	raw, err := json.Marshal(map[string]any{"openai": map[string]any{"id": "openai", "models": map[string]any{feedOnlyModel: map[string]any{
		"id": feedOnlyModel, "tool_call": true, "modalities": map[string]any{"output": []string{"text"}}, "limit": map[string]int{"context": feedWindow},
	}}}})
	testutil.FailErr(t, "encode feed", err)
	feed, err := modelfeed.New(modelfeed.Options{
		CacheDir: filepath.Join(t.TempDir(), "modelfeed"),
		GetBytes: func(context.Context, string) ([]byte, error) { return raw, nil },
	})
	testutil.FailErr(t, "feed", err)
	_, err = feed.Refresh(t.Context())
	testutil.FailErr(t, "refresh feed", err)
	reg.SetModelFeed(t.Context(), feed)
	return reg, hits
}

func TestContextLengthReadsTheWindowTheRequestBudgetUses(t *testing.T) {
	for _, tc := range []struct {
		name         string
		local        string
		feed, window int
	}{
		{name: "small feed window", local: "[]", feed: 32768, window: 32768},
		{name: "large feed window", local: "[]", feed: 1_048_572, window: 1_048_572},
		{name: "configured limit lowers the feed", local: "[{id: " + feedOnlyModel + ", context_length: 16384}]", feed: 32768, window: 16384},
		{name: "configured limit cannot expand the feed", local: "[{id: " + feedOnlyModel + ", context_length: 65536}]", feed: 32768, window: 32768},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reg, hits := feedOnlyRegistry(t, tc.feed, tc.local)
			reg.RefreshDiscovery("hosted")
			before := hits.Load()
			if got := reg.ContextLength("hosted", feedOnlyModel); got != tc.window {
				t.Fatalf("ContextLength = %d, want %d", got, tc.window)
			}
			if got := hits.Load(); got != before {
				t.Fatalf("ContextLength made %d discovery calls", got-before)
			}
			req := modelcall.CompletionRequest{Model: feedOnlyModel}
			if got := reg.RequestBudget(t.Context(), "hosted", req).Window; got != tc.window {
				t.Fatalf("RequestBudget window = %d, want %d", got, tc.window)
			}
		})
	}
}

func TestContextLengthKeepsItsSourcesWithoutAPublishedRow(t *testing.T) {
	reg, _ := feedOnlyRegistry(t, 32768, "[]")
	if got := reg.ContextLength("hosted", "unlisted"); got != 0 {
		t.Fatalf("unknown model = %d, want 0", got)
	}
	if got := reg.ContextLength("absent", feedOnlyModel); got != 0 {
		t.Fatalf("unknown provider = %d, want 0", got)
	}
	r := &Registry{}
	r.snapshot.Store(&providerRegistrySnapshot{
		providers: map[string]modelcall.Provider{"bare": &loggingProvider{inner: stubProviderWithoutCatalog{}}},
		entries:   map[string]CatalogEntry{"bare": {Kind: "ollama", Models: []modelinfo.Entry{{ID: "m", ContextLength: 8192}}}},
	})
	if got := r.ContextLength("bare", "m"); got != 8192 {
		t.Fatalf("configured limit = %d, want 8192", got)
	}
}

type stubProviderWithoutCatalog struct{ modelcall.Provider }

func TestFeedOnlyWindowReachesLiveBudgetAndSummaryBudget(t *testing.T) {
	reg, _ := feedOnlyRegistry(t, 32768, "[]")
	policy := ModelPolicy{Coordinator: ModelRef{ProviderID: "hosted", Model: feedOnlyModel}, Lite: ModelRef{ProviderID: "hosted", Model: feedOnlyModel}}
	window, source := ResolveTrueWindow(policy, reg, modelinfo.DefaultModelContextWindows(), compaction.DefaultCompactionConfig())
	if window != 32768 || source != WindowResolveModelEntry {
		t.Fatalf("true window = %d from %q", window, source)
	}
	store, err := NewPolicyStoreAt(filepath.Join(t.TempDir(), "policy.yaml"))
	testutil.FailErr(t, "policy store", err)
	testutil.FailErr(t, "put policy", store.PutGlobal(policy))
	summarizer := &RegistrySummarizer{Registry: reg, Policy: store}
	got := summarizer.SummaryBudget(t.Context())
	if want := (compaction.SummaryBudget{Input: 22016, Output: 1536}); got != want {
		t.Fatalf("summary budget = %+v, want %+v", got, want)
	}
}

func TestContextLengthRuntimeRegisteredProviderParityWithRequestBudget(t *testing.T) {
	t.Run("missing catalog entry uses registered provider published window and matches RequestBudget", func(t *testing.T) {
		p := openaicompat.New("runtime-only", "http://127.0.0.1:0", "fixture-key", []modelinfo.Entry{
			{ID: "gpt-5.4", ContextLength: 32768},
		})
		t.Cleanup(p.CloseIdleConnections)
		reg := newTestRegistry()
		testutil.FailErr(t, "register runtime-only", reg.Register(p))

		if got := reg.ContextLength("runtime-only", "gpt-5.4"); got != 32768 {
			t.Fatalf("ContextLength(runtime-only, gpt-5.4) = %d, want 32768", got)
		}
		budget := reg.RequestBudget(t.Context(), "runtime-only", modelcall.CompletionRequest{Model: "gpt-5.4"})
		if budget.Err != nil || budget.Window != 32768 {
			t.Fatalf("RequestBudget = (window=%d err=%v), want (32768, nil)", budget.Window, budget.Err)
		}
	})

	t.Run("unknown model and unregistered provider fail closed to 0", func(t *testing.T) {
		p := openaicompat.New("runtime-only", "http://127.0.0.1:0", "fixture-key", []modelinfo.Entry{
			{ID: "gpt-5.4", ContextLength: 32768},
		})
		t.Cleanup(p.CloseIdleConnections)
		reg := newTestRegistry()
		testutil.FailErr(t, "register runtime-only", reg.Register(p))

		if entry, ok := ContextEntry(reg, "runtime-only", "unknown-model"); ok || entry.ContextLength != 0 {
			t.Fatalf("ContextEntry(unknown-model) = (%+v, %v), want (zero, false)", entry, ok)
		}
		if got := reg.ContextLength("runtime-only", "unknown-model"); got != 0 {
			t.Fatalf("ContextLength(unknown-model) = %d, want 0", got)
		}
		if got := reg.RequestBudget(t.Context(), "runtime-only", modelcall.CompletionRequest{Model: "unknown-model"}).Window; got != 0 {
			t.Fatalf("RequestBudget(unknown-model).Window = %d, want 0", got)
		}
		if got := reg.ContextLength("absent-provider", "gpt-5.4"); got != 0 {
			t.Fatalf("ContextLength(absent-provider) = %d, want 0", got)
		}
	})

	t.Run("configured lower catalog cap takes precedence over larger provider window", func(t *testing.T) {
		p := openaicompat.New("capped", "http://127.0.0.1:0", "fixture-key", []modelinfo.Entry{
			{ID: "gpt-5.4", ContextLength: 65536},
		})
		t.Cleanup(p.CloseIdleConnections)
		reg := newTestRegistry()
		reg.snapshot.Store(newProviderRegistrySnapshot(providerRegistrySnapshotInput{
			Providers: map[string]modelcall.Provider{"capped": p},
			Entries: map[string]CatalogEntry{
				"capped": {
					ID:     "capped",
					Kind:   "openai",
					Models: []modelinfo.Entry{{ID: "gpt-5.4", ContextLength: 16384}},
				},
			},
		}))
		if got := reg.ContextLength("capped", "gpt-5.4"); got != 16384 {
			t.Fatalf("configured lower catalog cap = %d, want 16384", got)
		}
		budget := reg.RequestBudget(t.Context(), "capped", modelcall.CompletionRequest{Model: "gpt-5.4"})
		if budget.Err != nil || budget.Window != 16384 {
			t.Fatalf("RequestBudget(capped) = (window=%d err=%v), want (16384, nil)", budget.Window, budget.Err)
		}
	})
}

func TestContextFactsSurviveObservationMiddlewareWithoutInferringLocalityFromNames(t *testing.T) {
	for _, id := range []string{"custom-runtime", "ollama-hosted", "openai-compatible-company"} {
		for _, local := range []bool{false, true} {
			for _, logged := range []bool{false, true} {
				model := modelinfo.Entry{ID: "model", ContextLength: 16000}
				adapter := openaicompat.New(id, "http://fixture.invalid/v1", "", []modelinfo.Entry{model})
				profile := providerprofile.OpenAIVendor()
				if local {
					profile = providerprofile.LocalInference(profile)
				}
				adapter = adapter.WithProfile(profile)
				var provider modelcall.Provider = adapter
				if logged {
					provider = &loggingProvider{inner: provider}
				}
				registry := &Registry{}
				registry.snapshot.Store(newProviderRegistrySnapshot(providerRegistrySnapshotInput{
					Providers: map[string]modelcall.Provider{id: provider},
					Entries:   map[string]CatalogEntry{id: {ID: id, Kind: "openai", Models: []modelinfo.Entry{model}}},
				}))
				if got := isLocalProvider(id, registry); got != local {
					t.Fatalf("provider ID or middleware changed locality: id=%s logged=%t local=%t got=%t", id, logged, local, got)
				}
				adapter.RecordContextWindow("model", 4000, "structured-overflow", true)
				entry, ok := ContextEntry(registry, id, "model")
				if !ok || entry.ContextLength != 4000 || entry.ContextLengthSource != "structured-overflow" {
					t.Fatalf("observation middleware hid the serving window: logged=%t entry=%+v", logged, entry)
				}
			}
		}
	}
	if isLocalProvider("ollama-arbitrary-id", nil) {
		t.Fatal("a name alone established provider locality")
	}
}

func TestContextMetadataUsesObservedFactsWithoutProbingOrCrossingAdapterIdentity(t *testing.T) {
	for _, logged := range []bool{false, true} {
		var requests atomic.Uint32
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
			requests.Add(1)
			w.Header().Set("Content-Type", "application/json")
			if request.URL.Path == "/v1/models" {
				_, _ = w.Write([]byte(`{"data":[{"id":"model","max_model_len":8192}]}`))
				return
			}
			http.NotFound(w, request)
		}))
		t.Cleanup(server.Close)
		adapter := openaicompat.New("runtime", server.URL+"/v1", "", []modelinfo.Entry{{ID: "model"}}).
			WithProfile(providerprofile.LocalInference(providerprofile.OpenAI()))
		registry := &Registry{}
		publish := func(adapter *openaicompat.Provider, model modelinfo.Entry) {
			var provider modelcall.Provider = adapter
			if logged {
				provider = &loggingProvider{inner: provider}
			}
			registry.snapshot.Store(newProviderRegistrySnapshot(providerRegistrySnapshotInput{
				Providers: map[string]modelcall.Provider{"runtime": provider},
				Entries:   map[string]CatalogEntry{"runtime": {ID: "runtime", Kind: "openai-compatible", Models: []modelinfo.Entry{model}}},
			}))
		}
		publish(adapter, modelinfo.Entry{ID: "model"})
		if window := registry.ContextLength("runtime", "model"); window != 0 || requests.Load() != 0 {
			t.Fatalf("metadata lookup started work or invented a window: window=%d requests=%d", window, requests.Load())
		}
		if window := adapter.ContextLength("runtime", "model"); window != 0 || requests.Load() != 0 {
			t.Fatal("direct adapter metadata performed HTTP discovery")
		}
		canceled, cancel := context.WithCancel(t.Context())
		cancel()
		if window := adapter.ContextLimit(canceled, "model"); window != 0 {
			t.Fatal("canceled discovery invented a serving window")
		}
		if window := adapter.ContextLimit(t.Context(), "model"); window != 8192 {
			t.Fatalf("request preparation did not discover the serving window: %d", window)
		}
		observed := requests.Load()
		for range 3 {
			if window := registry.ContextLength("runtime", "model"); window != 8192 || requests.Load() != observed {
				t.Fatalf("cached metadata lookup changed its work bound: window=%d requests=%d", window, requests.Load())
			}
		}
		replacement := openaicompat.New("runtime", server.URL+"/replacement/v1", "", []modelinfo.Entry{{ID: "model", ContextLength: 32000}})
		publish(replacement, modelinfo.Entry{ID: "model", ContextLength: 32000})
		adapter.RecordContextWindow("model", 2048, "structured-overflow", true)
		if window := registry.ContextLength("runtime", "model"); window != 32000 {
			t.Fatalf("old in-flight adapter changed the replacement's context: %d", window)
		}
		server.Close()
	}
}
