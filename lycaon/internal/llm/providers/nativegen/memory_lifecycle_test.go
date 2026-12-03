package nativegen

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"

	"github.com/lycaon/lycaon/internal/inference"
	"github.com/lycaon/lycaon/internal/llm/failure"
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
						return inference.LiveMemory{Pressure: inference.PressureCritical}, nil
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
			entries, err := runtime.DiscoverModels(t.Context())
			testutil.FailErr(t, "discover the admitted MLX model", err)
			if len(entries) != 1 || entries[0].ContextLength != 32768 || entries[0].ContextLengthSource != "native-configured-limit" {
				t.Fatalf("catalog lost the admitted MLX context: %+v", entries)
			}
		})
	}
}

func TestDeferredLoadWaitsWithoutAProcessAndResumesOnHeadroom(t *testing.T) {
	_, runtime := fixtureProviderBackend(t, "mlx")
	pressure := true
	runtime.config.SystemMemory = func() (inference.LiveMemory, error) {
		return inference.LiveMemory{AvailableBytes: 3 << 30, Pressure: testPressure(pressure)}, nil
	}
	testutil.FailErr(t, "request model under pressure", runtime.WarmSelected(t.Context()))
	if got := runtime.Readiness(); got.State != "insufficient_memory" || got.Action != "none" {
		t.Fatalf("waiting state = %+v", got)
	}
	runtime.checkModelMemory(t.Context())
	if runtime.loaded != nil || runtime.config.HostMemory.Snapshot().ReservedBytes != 0 {
		t.Fatal("waiting retained a model or its memory reservation")
	}
	if entries, err := runtime.DiscoverModels(t.Context()); err != nil || len(entries) != 1 || entries[0].ID != DefaultModelID || runtime.loaded != nil || runtime.deferred == nil {
		t.Fatalf("discovery changed the waiting model: %v, %v", entries, err)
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
		return inference.LiveMemory{AvailableBytes: 3 << 30, Pressure: testPressure(pressure)}, nil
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
		return inference.LiveMemory{AvailableBytes: 3 << 30, Pressure: testPressure(pressure)}, nil
	}
	testutil.FailErr(t, "queue model load", runtime.WarmSelected(t.Context()))
	testutil.FailErr(t, "cancel queued model load", runtime.CancelModelWork(t.Context()))
	pressure = false
	runtime.checkModelMemory(t.Context())
	entries, err := runtime.DiscoverModels(t.Context())
	if err != nil || len(entries) != 1 || entries[0].ID != DefaultModelID || runtime.loaded != nil || runtime.deferred != nil {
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

func TestForegroundDispatchWaitsForLiveMemory(t *testing.T) {
	provider, runtime := fixtureProviderBackend(t, "mlx")
	var pressure atomic.Bool
	runtime.config.SystemMemory = func() (inference.LiveMemory, error) {
		return inference.LiveMemory{AvailableBytes: 3 << 30, Pressure: testPressure(pressure.Load())}, nil
	}
	req := modelcall.CompletionRequest{Messages: []api.Message{{Role: api.MessageRoleUser, Content: "Question"}}, MaxTokens: 2}
	budget := provider.RequestBudget(t.Context(), req)
	if budget.Err != nil || !budget.Exact || runtime.loaded != nil {
		t.Fatalf("CPU budget before pressure: %+v", budget)
	}
	pressure.Store(true)
	cached := provider.RequestBudget(t.Context(), req)
	if cached.Err != nil || !cached.Exact || cached.Input != budget.Input {
		t.Fatalf("cached budget during critical pressure: %+v", cached)
	}
	result := make(chan error, 1)
	go func() { _, err := provider.Complete(t.Context(), req); result <- err }()
	testutil.WaitFor(t, "foreground sees memory pressure", func() bool {
		return runtime.Readiness().State == "insufficient_memory"
	})
	_, release, err := runtime.acquire(t.Context())
	testutil.FailErr(t, "acquire while foreground is waiting", err)
	if runtime.loaded != nil || runtime.config.HostMemory.Snapshot().ReservedBytes != 0 {
		t.Fatal("waiting foreground retained model memory")
	}
	release()
	select {
	case budget := <-result:
		t.Fatalf("returned before memory was available: %+v", budget)
	default:
	}
	pressure.Store(false)
	select {
	case err := <-result:
		testutil.FailErr(t, "resume waiting dispatch", err)
	case <-t.Context().Done():
		t.Fatal("foreground did not resume after pressure cleared")
	}
}

func TestForegroundStreamMemoryWaitIsCancelableAndBackgroundYields(t *testing.T) {
	provider, runtime := fixtureProviderBackend(t, "mlx")
	runtime.config.SystemMemory = func() (inference.LiveMemory, error) {
		return inference.LiveMemory{AvailableBytes: 3 << 30, Pressure: inference.PressureCritical}, nil
	}
	req := modelcall.CompletionRequest{Messages: []api.Message{{Role: api.MessageRoleUser, Content: "Question"}}, MaxTokens: 2}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	result := make(chan error, 1)
	go func() {
		_, err := provider.Stream(ctx, req)
		result <- err
	}()
	testutil.WaitFor(t, "foreground stream sees memory pressure", func() bool {
		return runtime.Readiness().State == "insufficient_memory"
	})
	cancel()
	if err := <-result; !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled foreground stream: %v", err)
	}
	req.Urgency = modelcall.UrgencyBackground
	if _, err := provider.Stream(t.Context(), req); !errors.Is(err, inference.ErrCapacity) {
		t.Fatalf("background work did not yield: %+v", err)
	}
}

func testPressure(high bool) inference.MemoryPressure {
	if high {
		return inference.PressureCritical
	}
	return inference.PressureNormal
}

func TestForegroundResumesAfterPressureArrivesAtBegin(t *testing.T) {
	provider, runtime := fixtureProviderBackend(t, "mlx")
	device, err := runtime.config.Devices.Bind(runtime.config.PhysicalDevice)
	testutil.FailErr(t, "bind device", err)
	var begins atomic.Uint32
	runtime.config.SystemMemory = func() (inference.LiveMemory, error) {
		underPressure := false
		if active := device.Snapshot().Active; active != nil && active.Step == "begin" {
			underPressure = begins.Add(1) == 1
		}
		return inference.LiveMemory{AvailableBytes: 3 << 30, Pressure: testPressure(underPressure)}, nil
	}
	req := modelcall.CompletionRequest{Messages: []api.Message{{Role: api.MessageRoleUser, Content: "Question"}}, MaxTokens: 2}
	result, err := provider.Complete(t.Context(), req)
	testutil.FailErr(t, "resume the original request", err)
	if begins.Load() != 2 || runtime.generation != 2 || result.Content != "4" {
		t.Fatalf("unexpected retry: begins=%d generations=%d result=%q", begins.Load(), runtime.generation, result.Content)
	}
}

func TestForegroundResumesAfterAnotherRuntimeReleasesItsReservation(t *testing.T) {
	provider, runtime := fixtureProviderBackend(t, "mlx")
	runtime.config.SystemMemory = func() (inference.LiveMemory, error) { return inference.LiveMemory{AvailableBytes: 3 << 30}, nil }
	other, err := runtime.config.DeviceMemory.Reserve(900 << 20)
	testutil.FailErr(t, "reserve competing device memory", err)
	defer other.Release()
	req := modelcall.CompletionRequest{Messages: []api.Message{{Role: api.MessageRoleUser, Content: "Question"}}, MaxTokens: 2}
	result := make(chan error, 1)
	go func() {
		_, err := provider.Complete(t.Context(), req)
		result <- err
	}()
	testutil.WaitFor(t, "wait on the app reservation", func() bool {
		return runtime.Readiness().State == "insufficient_memory"
	})
	other.Release()
	testutil.FailErr(t, "complete after the competing runtime releases memory", <-result)
}

func TestForegroundResamplesAnUnavailableProbeOutsideTheGate(t *testing.T) {
	provider, runtime := fixtureProviderBackend(t, "mlx")
	var samples atomic.Uint32
	runtime.config.SystemMemory = func() (inference.LiveMemory, error) {
		if samples.Add(1) <= 2 {
			return inference.LiveMemory{}, errors.ErrUnsupported
		}
		return inference.LiveMemory{AvailableBytes: 3 << 30}, nil
	}
	req := modelcall.CompletionRequest{Messages: []api.Message{{Role: api.MessageRoleUser, Content: "Question"}}, MaxTokens: 2}
	result, err := provider.Complete(t.Context(), req)
	testutil.FailErr(t, "complete after the next healthy sample", err)
	if result.Content != "4" {
		t.Fatalf("resumed reply %q", result.Content)
	}
}

func TestForegroundRecoversStartupMemoryTakenAfterPromptMeasurement(t *testing.T) {
	provider, runtime := fixtureProviderBackend(t, "mlx")
	var competitor *inference.Reservation
	released := false
	runtime.config.SystemMemory = func() (inference.LiveMemory, error) {
		switch runtime.Readiness().State {
		case "loading":
			if competitor == nil {
				host := runtime.config.HostMemory.Snapshot()
				var err error
				competitor, err = runtime.config.HostMemory.Reserve(host.CapacityBytes - host.ReservedBytes)
				if err != nil {
					return inference.LiveMemory{}, err
				}
			}
		case "insufficient_memory":
			if competitor != nil {
				competitor.Release()
				released = true
			}
		}
		return inference.LiveMemory{AvailableBytes: 3 << 30}, nil
	}
	req := modelcall.CompletionRequest{Messages: []api.Message{{Role: api.MessageRoleUser, Content: "Question"}}, MaxTokens: 2}
	result, err := provider.Complete(t.Context(), req)
	testutil.FailErr(t, "resume the original measured turn after startup memory clears", err)
	if !released || result.Content != "4" {
		t.Fatalf("released=%v, reply=%q", released, result.Content)
	}
}

func TestForegroundTurnSeparatesIdleWarningSamples(t *testing.T) {
	provider, r := fixtureProviderBackend(t, "mlx")
	var pressure atomic.Uint32
	r.config.SystemMemory = func() (inference.LiveMemory, error) {
		return inference.LiveMemory{AvailableBytes: 3 << 30, Pressure: inference.MemoryPressure(pressure.Load())}, nil
	}
	testutil.FailErr(t, "load selected model", r.Warm(t.Context(), DefaultModelID))
	pressure.Store(uint32(inference.PressureWarning))
	r.checkModelMemory(t.Context())
	pressure.Store(uint32(inference.PressureNormal))
	stream, err := provider.Stream(t.Context(), modelcall.CompletionRequest{
		Model: DefaultModelID, MaxTokens: 2, Messages: []api.Message{{Role: api.MessageRoleUser, Content: "Question"}},
	})
	testutil.FailErr(t, "start foreground generation", err)
	result, _, err := modelcall.CollectStream(stream)
	testutil.FailErr(t, "finish foreground generation", err)
	if result.Content != "4" {
		t.Fatalf("unexpected foreground result %q", result.Content)
	}
	// The terminal chunk arrives before the foreground lease is released.
	if _, open := <-stream; open {
		t.Fatal("foreground stream emitted a chunk after completion")
	}
	pressure.Store(uint32(inference.PressureWarning))
	r.checkModelMemory(t.Context())
	if r.loaded == nil || r.pressureSamples != 1 {
		t.Fatalf("first idle warning after foreground: loaded=%v, samples=%d", r.loaded != nil, r.pressureSamples)
	}
	_, err = r.DiscoverModels(t.Context())
	testutil.FailErr(t, "read the catalog between probes", err)
	r.checkModelMemory(t.Context())
	if r.loaded != nil || r.Readiness().State != "idle" {
		t.Fatal("two consecutive idle warnings did not release the model")
	}
}

func TestNativeAdvanceReportsExhaustedForegroundAdmission(t *testing.T) {
	provider, rt := fixtureProviderBackend(t, "mlx")
	device, err := rt.config.Devices.Bind(rt.config.PhysicalDevice)
	testutil.FailErr(t, "device", err)
	var advances atomic.Uint32
	rt.config.SystemMemory = func() (inference.LiveMemory, error) {
		active := device.Snapshot().Active
		high := active != nil && active.Step == "advance"
		if high {
			advances.Add(1)
		}
		return inference.LiveMemory{AvailableBytes: 3 << 30, Pressure: testPressure(high)}, nil
	}
	req := modelcall.CompletionRequest{Messages: []api.Message{{Role: api.MessageRoleUser, Content: "Question"}}, MaxTokens: 2, Debug: modelcall.RequestDebug{CallID: "native-pressure"}}
	_, err = provider.Complete(t.Context(), req)
	var terminal *failure.LocalAdmissionExhaustedError
	if !errors.As(err, &terminal) || terminal.CallID != req.Debug.CallID || !errors.Is(err, inference.ErrCapacity) || advances.Load() != 2 {
		t.Fatalf("err=%v advances=%d", err, advances.Load())
	}
}
