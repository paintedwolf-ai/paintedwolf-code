package nativegen

import (
	"errors"
	"testing"

	"github.com/lycaon/lycaon/internal/inference"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/modelstore"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestLiveMemoryChoosesSmallerContextAndRechecksUnderPermit(t *testing.T) {
	for _, pressureAtLoad := range []bool{false, true} {
		name := "smaller context"
		if pressureAtLoad {
			name = "pressure rises before allocation"
		}
		t.Run(name, func(t *testing.T) {
			_, runtime := fixtureProviderBackend(t, "mlx")
			t.Setenv("PW_NATIVEGEN_CONTEXT_PLAN", "1")
			runtime.config.ContextLimit = 32768
			runtime.config.HostMemory, _ = inference.NewMemoryBudget(2 << 30)
			device, err := runtime.config.Devices.Bind(runtime.config.PhysicalDevice)
			testutil.FailErr(t, "bind device", err)
			finalCheck := false
			runtime.config.SystemMemory = func() (inference.LiveMemory, error) {
				if active := device.Snapshot().Active; active != nil && active.Step == "load" {
					finalCheck = true
					if pressureAtLoad {
						return inference.LiveMemory{UnderPressure: true}, nil
					}
				}
				return inference.LiveMemory{AvailableBytes: liveLoadHeadroomBytes + (768+192)<<20 + 8192*(16<<10)}, nil
			}
			err = runtime.Warm(t.Context(), DefaultModelID)
			if !finalCheck {
				t.Fatal("did not recheck memory under the load permit")
			}
			if pressureAtLoad {
				if !errors.Is(err, inference.ErrCapacity) || runtime.loaded != nil {
					t.Fatalf("pressure during load = %v, loaded=%v", err, runtime.loaded != nil)
				}
				return
			}
			testutil.FailErr(t, "warm with a smaller context", err)
			if got := runtime.ContextWindow(); got != 8192 {
				t.Fatalf("admitted %d tokens, want 8192", got)
			}
		})
	}
}

func TestDeferredLoadWaitsWithoutAProcessAndResumesOnHeadroom(t *testing.T) {
	_, runtime := fixtureProviderBackend(t, "mlx")
	pressure := true
	runtime.config.SystemMemory = func() (inference.LiveMemory, error) {
		return inference.LiveMemory{AvailableBytes: 3 << 30, UnderPressure: pressure}, nil
	}
	testutil.FailErr(t, "request model under pressure", runtime.WarmSelected(t.Context()))
	if got := runtime.Readiness(); got.State != "insufficient_memory" || got.Action != "none" {
		t.Fatalf("waiting state = %+v", got)
	}
	runtime.checkModelMemory(t.Context())
	if runtime.loaded != nil || runtime.config.HostMemory.Snapshot().ReservedBytes != 0 {
		t.Fatal("waiting retained a model or its memory reservation")
	}
	if entries, err := runtime.DiscoverModels(t.Context()); err != nil || len(entries) != 0 {
		t.Fatalf("discovery tried to activate the waiting model: %v, %v", entries, err)
	}
	pressure = false
	runtime.checkModelMemory(t.Context())
	if got := runtime.Readiness(); got.State != "ready" || got.Revision != "fixture" || runtime.deferred != nil {
		t.Fatalf("resumed state = %+v", got)
	}
}

func TestSustainedPressureReleasesIdleModelAndReloadsOnDemand(t *testing.T) {
	provider, runtime := fixtureProviderBackend(t, "mlx")
	pressure := false
	runtime.config.SystemMemory = func() (inference.LiveMemory, error) {
		return inference.LiveMemory{AvailableBytes: 3 << 30, UnderPressure: pressure}, nil
	}
	testutil.FailErr(t, "warm before pressure", runtime.Warm(t.Context(), DefaultModelID))
	pressure = true
	_, release, err := runtime.acquire(t.Context())
	testutil.FailErr(t, "start foreground use", err)
	for range 2 {
		runtime.checkModelMemory(t.Context())
	}
	if runtime.loaded == nil {
		t.Fatal("pressure interrupted foreground use")
	}
	release()
	runtime.checkModelMemory(t.Context())
	if runtime.loaded == nil {
		t.Fatal("first pressure sample released the model")
	}
	runtime.checkModelMemory(t.Context())
	if runtime.loaded != nil || runtime.config.DeviceMemory.Snapshot().ReservedBytes != 0 {
		t.Fatal("sustained pressure did not release idle model memory")
	}
	selection, err := runtime.config.ModelStore.Selection()
	testutil.FailErr(t, "read model after yielding", err)
	if !sameSelection(selection, modelstore.Selection{Model: DefaultModelID, Device: "mlx", Revision: "fixture"}) {
		t.Fatalf("yield changed installed model: %+v", selection)
	}
	entries, err := runtime.DiscoverModels(t.Context())
	if err != nil || len(entries) != 1 || runtime.loaded != nil {
		t.Fatalf("catalog read reloaded the model: %v, %v", entries, err)
	}
	pressure = false
	reply, err := provider.Complete(t.Context(), modelcall.CompletionRequest{
		Model: DefaultModelID, Messages: []api.Message{{Role: api.MessageRoleUser, Content: "Compute."}}, MaxTokens: 2,
	})
	if err != nil || reply.Content != "4" || runtime.Readiness().State != "ready" {
		t.Fatalf("on-demand completion = %+v, %v", reply, err)
	}
}

func TestCancelWaitingModelPreservesInstallationAndPreventsAutomaticLoad(t *testing.T) {
	_, runtime := fixtureProviderBackend(t, "mlx")
	pressure := true
	runtime.config.SystemMemory = func() (inference.LiveMemory, error) {
		return inference.LiveMemory{AvailableBytes: 3 << 30, UnderPressure: pressure}, nil
	}
	testutil.FailErr(t, "queue model load", runtime.WarmSelected(t.Context()))
	testutil.FailErr(t, "cancel queued model load", runtime.CancelModelWork(t.Context()))
	pressure = false
	runtime.checkModelMemory(t.Context())
	entries, err := runtime.DiscoverModels(t.Context())
	if err != nil || len(entries) != 0 || runtime.loaded != nil || runtime.deferred != nil {
		t.Fatalf("canceled model restarted: %v, %v", entries, err)
	}
	selection, err := runtime.config.ModelStore.Selection()
	testutil.FailErr(t, "read installed model", err)
	if selection.Model != DefaultModelID || selection.Revision != "fixture" {
		t.Fatalf("cancel changed model selection: %+v", selection)
	}
	testutil.FailErr(t, "request model again", runtime.WarmSelected(t.Context()))
	if got := runtime.Readiness(); got.State != "ready" {
		t.Fatalf("explicit retry = %+v", got)
	}
}
