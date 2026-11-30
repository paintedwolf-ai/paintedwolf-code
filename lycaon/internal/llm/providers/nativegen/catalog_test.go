package nativegen

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/inference"
	"github.com/lycaon/lycaon/internal/llm/modelinfo"
	"github.com/lycaon/lycaon/internal/llm/providerprofile"
	"github.com/lycaon/lycaon/internal/modelstore"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestDiscoveryUsesAdmittedContextAndRetainsRuntime(t *testing.T) {
	provider, runtime := fixtureProvider(t)
	if provider.Profile().Discovery != providerprofile.DiscoveryNativeGeneration {
		t.Fatal("native provider selected network discovery")
	}
	cold, err := runtime.DiscoverModels(t.Context())
	testutil.FailErr(t, "discover cold revision", err)
	if len(cold) != 1 || cold[0].ContextLengthSource != "native-configured-limit" || runtime.generation != 0 {
		t.Fatalf("cold catalog changed runtime: %+v, generation=%d", cold, runtime.generation)
	}
	testutil.FailErr(t, "explicitly load selected model", runtime.WarmSelected(t.Context()))
	for range 2 {
		entries, err := runtime.DiscoverModels(t.Context())
		if err != nil {
			t.Fatalf("discover admitted model: %v", err)
		}
		if len(entries) != 1 || entries[0].ID != DefaultModelID || entries[0].ContextLength != 64 || entries[0].ContextLengthSource != "native-runtime" {
			t.Fatalf("discovery did not report admitted capacity: %+v", entries)
		}
		if !modelinfo.Supported(entries[0].EffectiveCapabilities().Tools) || runtime.generation != 1 {
			t.Fatal("discovery lost capabilities or reloaded the process")
		}
	}
	if err := runtime.Close(); err != nil {
		t.Fatalf("close runtime: %v", err)
	}
	if entries, err := runtime.DiscoverModels(t.Context()); len(entries) != 0 || !errors.Is(err, context.Canceled) {
		t.Fatalf("closed runtime advertised a model: %+v, %v", entries, err)
	}
}

func TestDiscoveryRequiresRuntimeAndSuccessfulAdmission(t *testing.T) {
	var absent *Runtime
	if entries, err := absent.DiscoverModels(t.Context()); len(entries) != 0 || err == nil {
		t.Fatalf("missing runtime advertised a model: %+v, %v", entries, err)
	}
	_, runtime := fixtureProvider(t)
	runtime.config.BinaryPath = ""
	if entries, err := runtime.DiscoverModels(t.Context()); len(entries) != 0 || err == nil {
		t.Fatalf("invalid runtime advertised a model: %+v, %v", entries, err)
	}
}

func TestMLXDiscoveryReadsInstalledModelWhileRuntimeIsBusy(t *testing.T) {
	_, runtime := fixtureProviderBackend(t, "mlx")
	runtime.config.SystemMemory = func() (inference.LiveMemory, error) {
		t.Error("catalog discovery attempted memory admission")
		return inference.LiveMemory{UnderPressure: true}, nil
	}
	runtime.catalogAdmission.Store(&catalogAdmission{
		selection: modelstore.Selection{Model: DefaultModelID, Device: "mlx", Revision: "old-revision"}, window: 32,
	})
	_, release, err := runtime.acquire(t.Context())
	testutil.FailErr(t, "occupy the runtime", err)
	defer release()
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	entries, err := runtime.DiscoverModels(ctx)
	testutil.FailErr(t, "read the installed catalog while the runtime is occupied", err)
	if len(entries) != 1 || entries[0].ID != DefaultModelID || entries[0].ContextLength != 64 ||
		entries[0].ContextLengthSource != "native-configured-limit" || runtime.generation != 0 {
		t.Fatalf("installed catalog = %+v, generation=%d", entries, runtime.generation)
	}
}

func TestProfileAdvertisesImplementedCacheAndThinkingControls(t *testing.T) {
	profile := New("nativegen", Options{}).Profile()
	if profile.Thinking != modelinfo.ThinkStyleNone || profile.ReasoningWire != providerprofile.ReasoningWireNone || profile.PromptCache.Mode != providerprofile.PromptCacheLocalKV {
		t.Fatalf("native execution profile: %+v", profile)
	}
	if !profile.UtilitySingleFlight {
		t.Fatal("native provider bypassed foreground/background admission")
	}
	entry := DefaultModelEntry()
	if entry.Thinking.State != "unsupported" || entry.Capabilities.Reasoning.State != modelinfo.CapabilityUnsupported {
		t.Fatal("native catalog advertised unsupported reasoning controls")
	}
}
