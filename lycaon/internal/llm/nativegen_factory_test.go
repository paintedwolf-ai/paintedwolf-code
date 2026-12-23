package llm

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/llm/modelinfo"
	"github.com/lycaon/lycaon/internal/llm/providerprofile"
	nativegenprovider "github.com/lycaon/lycaon/internal/llm/providers/nativegen"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestNativegenFactoryRequiresHostRuntimeForExecution(t *testing.T) {
	entry := CatalogEntry{ID: "nativegen", Kind: "nativegen", Models: []modelinfo.Entry{nativegenprovider.DefaultModelEntry()}}
	provider, err := driverFactories.Build(context.Background(), entry.Kind, providerBuild{entry: entry})
	testutil.FailErr(t, "driverFactories.Build failed", err)
	local, ok := provider.(*nativegenprovider.Provider)
	if !ok {
		t.Fatalf("provider = %T", provider)
	}
	if _, err := local.Stream(context.Background(), modelcall.CompletionRequest{Messages: []api.Message{{Role: api.MessageRoleUser, Content: "Hello"}}}); err == nil {
		t.Fatal("started without a host runtime")
	}
}

func TestNativegenRegistryRebuildRetainsHostRuntime(t *testing.T) {
	runtime := nativegenprovider.NewRuntime(nativegenprovider.RuntimeConfig{})
	if err := runtime.Close(); err != nil {
		t.Fatalf("close runtime: %v", err)
	}
	entry := CatalogEntry{ID: "nativegen", Kind: "nativegen", Models: []modelinfo.Entry{nativegenprovider.DefaultModelEntry()}}
	registry, err := fixtureRegistry(t, mustTestProviderCatalog(t, entry), nil, &nativegenprovider.Availability{Runtime: runtime, Initial: nativegenprovider.Readiness{State: "unavailable"}})
	if err != nil {
		t.Fatalf("create registry: %v", err)
	}
	t.Cleanup(func() { _ = registry.discovery.Close(context.Background()) })
	request := modelcall.CompletionRequest{Messages: []api.Message{{Role: api.MessageRoleUser, Content: "Hello"}}}
	for revision := range 2 {
		if status := registry.LocalGenerationStatus(); status.State != "stopped" {
			t.Fatalf("startup facts replaced live runtime status: %+v", status)
		}
		provider := registry.snapshot.Load().providers[entry.ID]
		if provider == nil {
			t.Fatalf("revision %d omitted local provider", revision)
		}
		if _, err := provider.Stream(t.Context(), request); !errors.Is(err, context.Canceled) {
			t.Fatalf("revision %d replaced the closed host runtime: %v", revision, err)
		}
		if err := registry.Reload(t.Context()); err != nil {
			t.Fatalf("reload registry: %v", err)
		}
	}
}

func TestNativegenStartupFailureSurvivesCatalogReload(t *testing.T) {
	entry := CatalogEntry{ID: "nativegen", Kind: "nativegen", Models: []modelinfo.Entry{nativegenprovider.DefaultModelEntry()}}
	initial := nativegenprovider.Readiness{State: "insufficient_memory", Action: "none", Detail: "capacity unavailable"}
	registry, err := fixtureRegistry(t, mustTestProviderCatalog(t, entry), nil, &nativegenprovider.Availability{Initial: initial})
	if err != nil {
		t.Fatalf("create registry: %v", err)
	}
	t.Cleanup(func() { _ = registry.discovery.Close(context.Background()) })
	for range 2 {
		status := registry.LocalGenerationStatus()
		if status.State != api.LocalRuntimeState(initial.State) || status.RecoveryAction != string(initial.Action) || status.Detail != initial.Detail {
			t.Fatalf("startup facts lost: %+v", status)
		}
		if err := registry.RepairLocalGeneration(t.Context(), entry.ID); err == nil {
			t.Fatal("repair accepted without an allocated runtime")
		}
		if err := registry.Reload(t.Context()); err != nil {
			t.Fatalf("reload registry: %v", err)
		}
	}
}

func TestNativeDiscoveryNeverUsesHTTPFallback(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer server.Close()
	profile := providerprofile.Profile{Discovery: providerprofile.DiscoveryNativeGeneration}
	core := &registryCore{discoveryClient: server.Client()}
	if entries, err := core.fetchProviderModels(t.Context(), profile, server.URL, ""); len(entries) != 0 || err == nil {
		t.Fatalf("absent runtime discovery: %+v, %v", entries, err)
	}
	core.localRuntime = nativegenprovider.NewRuntime(nativegenprovider.RuntimeConfig{})
	if err := core.localRuntime.Close(); err != nil {
		t.Fatalf("close runtime: %v", err)
	}
	if entries, err := core.fetchProviderModels(t.Context(), profile, server.URL, ""); len(entries) != 0 || !errors.Is(err, context.Canceled) {
		t.Fatalf("closed runtime discovery: %+v, %v", entries, err)
	}
	if entries, err := fetchDiscoveredModels(t.Context(), server.Client(), profile, server.URL, ""); len(entries) != 0 || err == nil {
		t.Fatalf("network path accepted native discovery: %+v, %v", entries, err)
	}
	if calls.Load() != 0 {
		t.Fatal("native discovery contacted an HTTP endpoint")
	}
}

func TestOnlyTheHostRuntimeListingLasts(t *testing.T) {
	if !lastingDiscovery(discoveryCacheKey(IncludedProviderID, providerprofile.Profile{Discovery: providerprofile.DiscoveryNativeGeneration}, "", "")) {
		t.Fatal("the host runtime listing expires")
	}
	if lastingDiscovery(discoveryCacheKey("remote", providerprofile.OpenAI(), "https://example.invalid/v1", "key")) {
		t.Fatal("a remote listing lasts")
	}
}
