package nativegen

import (
	"errors"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/inference"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/modelstore"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestOversizedRequestStopsBeforeGPUAdmission(t *testing.T) {
	p, r := fixtureProvider(t)
	t.Setenv("PW_NATIVEGEN_FORBID_LOAD", "1")
	req := modelcall.CompletionRequest{Messages: []api.Message{{Role: api.MessageRoleUser, Content: "Question"}}, MaxTokens: 62}
	if _, err := p.Stream(t.Context(), req); !errors.Is(err, ErrContextCapacityExceeded) {
		t.Fatalf("oversized stream: %v", err)
	}
	if r.loaded != nil || r.generation != 0 || r.config.HostMemory.Snapshot().ReservedBytes != 0 {
		t.Fatal("preflight retained a runner or memory")
	}
}

func TestSameRevisionExpandsWindowWhenHeadroomReturns(t *testing.T) {
	p, r := fixtureProvider(t)
	t.Setenv("PW_NATIVEGEN_CONTEXT_PLAN", "1")
	r.config.ContextLimit = 32768
	r.config.DeviceMemory, _ = inference.NewMemoryBudget(1 << 30)
	// Initially only 4,096 cache positions fit. Then another client releases its reservation.
	other, err := r.config.DeviceMemory.Reserve((1024 - 192 - 64) << 20)
	testutil.FailErr(t, "reserve competing memory", err)
	testutil.FailErr(t, "warm small window", r.Warm(t.Context(), DefaultModelID))
	if r.ContextWindow() != 4096 {
		t.Fatalf("initial window = %d", r.ContextWindow())
	}
	other.Release()
	req := modelcall.CompletionRequest{Messages: []api.Message{{Role: api.MessageRoleUser, Content: "Question"}}, MaxTokens: 4096}
	if _, err := p.Complete(t.Context(), req); err != nil {
		t.Fatalf("expand warm window: %v", err)
	}
	if r.generation != 2 || r.ContextWindow() < 4099 {
		t.Fatalf("generation=%d window=%d", r.generation, r.ContextWindow())
	}
}

func TestUserCanRetryMemoryTimeoutWithoutChangingSelection(t *testing.T) {
	_, r := fixtureProviderBackend(t, "mlx")
	selection, err := r.config.ModelStore.Selection()
	testutil.FailErr(t, "read selection", err)
	if err := r.waitForLiveMemory(t.Context(), selection, &liveLoadError{required: 1}, time.Now(), nil); !errors.Is(err, ErrMemoryPressureTimeout) || errors.Is(err, inference.ErrCapacity) {
		t.Fatalf("expired wait = %v", err)
	}
	current, err := r.config.ModelStore.Selection()
	testutil.FailErr(t, "read selection after timeout", err)
	if !sameSelection(selection, current) {
		t.Fatal("timed-out wait changed the selection")
	}
}

func TestGrowthChargesOnlyRemainingDeviceAllocations(t *testing.T) {
	_, r := fixtureProviderBackend(t, "mlx")
	var available uint64 = liveLoadHeadroomBytes + 45
	r.config.SystemMemory = func() (inference.LiveMemory, error) { return inference.LiveMemory{AvailableBytes: available}, nil }
	plan := resourcePlan{KVCapacityBytes: 60, WorkspaceBytes: 20, AllocatorCacheBytes: 10, DeviceReservationBytes: 200}
	obs := memoryObservation{KVBytes: 25, AllocatedDeviceBytes: 155}
	testutil.FailErr(t, "fit the incremental allocation", r.checkGrowth(plan, obs, nil))
	available--
	if err := r.checkGrowth(plan, obs, nil); !errors.Is(err, inference.ErrCapacity) {
		t.Fatalf("accepted the oversized allocation: %v", err)
	}
}

func TestMeasuredWarningAdmissionRemainsRevisionAndWindowBound(t *testing.T) {
	p, r := fixtureProviderBackend(t, "mlx")
	req := modelcall.CompletionRequest{Messages: []api.Message{{Role: api.MessageRoleUser, Content: "Question"}}, MaxTokens: 2}
	r.config.ContextLimit = 8192
	active, err := r.config.ModelStore.Active()
	testutil.FailErr(t, "read test artifact", err)
	artifact, err := runtimeArtifactID(active[DefaultModelID+"/mlx"])
	testutil.FailErr(t, "identify test artifact", err)
	const peak = 1 << 30
	const margin = 2 << 30
	r.memoryEnvelopes = []memoryEnvelope{{Artifact: artifact, PrefillChunk: r.config.PrefillChunk, MaxContext: 4096, PeakBytes: peak, MarginBytes: margin, ColdWarningQualified: true}}
	if r.warningFor(artifact, 4097) != nil || r.warningFor("different revision", 5) != nil {
		t.Fatal("warning envelope escaped its calibrated domain")
	}
	pressure := inference.PressureWarning
	available := uint64(peak + margin)
	r.config.SystemMemory = func() (inference.LiveMemory, error) {
		return inference.LiveMemory{AvailableBytes: available, Pressure: pressure}, nil
	}
	result, err := p.Complete(t.Context(), req)
	testutil.FailErr(t, "complete foreground generation under calibrated warning", err)
	if result.Content != "4" || r.ContextWindow() != 4096 {
		t.Fatalf("warning admission: %q, window=%d", result.Content, r.ContextWindow())
	}
	available--
	if _, _, err := r.loadBudget(&r.memoryEnvelopes[0], 0); !errors.Is(err, inference.ErrCapacity) {
		t.Fatalf("accepted cold warning load below margin: %v", err)
	}
	available = 8 << 30
	pressure = inference.PressureCritical
	if _, _, err := r.loadBudget(&r.memoryEnvelopes[0], 0); !errors.Is(err, inference.ErrCapacity) {
		t.Fatalf("critical load: %v", err)
	}
}

func TestResidentWarningEnvelopeRequiresObservedAllocation(t *testing.T) {
	_, r := fixtureProviderBackend(t, "mlx")
	warning := &memoryEnvelope{PeakBytes: 2 << 30, MarginBytes: 1 << 30}
	available := uint64(4 << 30)
	r.config.SystemMemory = func() (inference.LiveMemory, error) {
		return inference.LiveMemory{AvailableBytes: available, Pressure: inference.PressureWarning}, nil
	}
	if _, _, err := r.loadBudget(warning, 0); !errors.Is(err, inference.ErrCapacity) {
		t.Fatalf("cold load under resident-only warning envelope: %v", err)
	}
	available = 2 << 30
	_, _, err := r.loadBudget(warning, 1<<30)
	testutil.FailErr(t, "fit measured peak after subtracting resident bytes", err)
	available--
	if _, _, err := r.loadBudget(warning, 1<<30); !errors.Is(err, inference.ErrCapacity) {
		t.Fatalf("accepted resident warning growth below margin: %v", err)
	}
}

func TestWindowFitsActualRequestAndDefersUncalibratedWarningSize(t *testing.T) {
	_, r := fixtureProvider(t)
	r.config.ContextLimit = 65536
	window, err := r.loadWindow(12993+16384, nil, false)
	testutil.FailErr(t, "fit the measured request", err)
	if window != 29440 {
		t.Fatalf("rounded context=%d", window)
	}
	_, err = r.loadWindow(29440, &memoryEnvelope{MaxContext: 16384}, true)
	var transient *liveLoadError
	if !errors.As(err, &transient) || errors.Is(err, ErrContextCapacityExceeded) {
		t.Fatalf("warning-only ceiling became permanent: %v", err)
	}
	if _, err = r.loadWindow(65537, nil, false); !errors.Is(err, ErrContextCapacityExceeded) {
		t.Fatalf("outside supported window: %v", err)
	}
}

func TestWaitingForegroundRejectsReplacementDuringSustainedPressure(t *testing.T) {
	p, r := fixtureProviderBackend(t, "mlx")
	r.config.SystemMemory = func() (inference.LiveMemory, error) {
		return inference.LiveMemory{AvailableBytes: 3 << 30, Pressure: inference.PressureCritical}, nil
	}
	req := modelcall.CompletionRequest{Messages: []api.Message{{Role: api.MessageRoleUser, Content: "Question"}}, MaxTokens: 2}
	done := make(chan error, 1)
	go func() {
		_, err := p.Complete(t.Context(), req)
		done <- err
	}()
	testutil.WaitFor(t, "defer the original selection", func() bool {
		return r.Readiness().State == "insufficient_memory"
	})
	active, err := r.config.ModelStore.Active()
	testutil.FailErr(t, "read installed model", err)
	replacement := active[DefaultModelID+"/mlx"]
	replacement.Revision = "replacement"
	testutil.FailErr(t, "activate replacement", r.config.ModelStore.Activate(modelstore.SignedManifest{Manifest: replacement, Signature: "fixture"}))
	if err := <-done; !errors.Is(err, ErrSelectionChanged) {
		t.Fatalf("superseded foreground request = %v", err)
	}
	current, err := r.config.ModelStore.Selection()
	testutil.FailErr(t, "read replacement", err)
	if r.loaded != nil || current.Revision != replacement.Revision {
		t.Fatalf("superseded request reloaded or changed selection: %+v", current)
	}
}

func TestPrefillReleasesModelAndResumesOnceBeforeSampling(t *testing.T) {
	for _, recover := range []bool{true, false} {
		t.Run(fmt.Sprint("recovers=", recover), func(t *testing.T) {
			p, r := fixtureProviderBackend(t, "mlx")
			device, err := r.config.Devices.Bind(r.config.PhysicalDevice)
			testutil.FailErr(t, "bind device", err)
			refusals := 0
			r.config.SystemMemory = func() (inference.LiveMemory, error) {
				pressure := inference.PressureNormal
				if active := device.Snapshot().Active; active != nil && active.Step == "advance" && (refusals == 0 || !recover) {
					refusals++
					pressure = inference.PressureCritical
				}
				return inference.LiveMemory{AvailableBytes: 3 << 30, Pressure: pressure}, nil
			}
			req := modelcall.CompletionRequest{Messages: []api.Message{{Role: api.MessageRoleUser, Content: "Question"}}, MaxTokens: 2}
			result, err := p.Complete(t.Context(), req)
			if r.generation != 2 {
				t.Fatalf("expected precisely two admitted generations, got %d", r.generation)
			}
			if recover {
				testutil.FailErr(t, "resume the original prefill", err)
				if result.Content != "4" {
					t.Fatalf("replayed response: %q", result.Content)
				}
			} else if !errors.Is(err, inference.ErrCapacity) || r.Readiness().State != "insufficient_memory" || r.loaded != nil {
				t.Fatalf("repeated failure left a resident or stale readiness: %v, %+v", err, r.Readiness())
			}
		})
	}
}

func TestColdRendererWaitsForCPUHeadroomAndMeasuresDuringWarning(t *testing.T) {
	p, r := fixtureProviderBackend(t, "mlx")
	var available atomic.Uint64
	available.Store(liveLoadHeadroomBytes + startupHostBytes - 1)
	r.config.SystemMemory = func() (inference.LiveMemory, error) {
		return inference.LiveMemory{AvailableBytes: available.Load(), Pressure: inference.PressureWarning}, nil
	}
	req := modelcall.CompletionRequest{Messages: []api.Message{{Role: api.MessageRoleUser, Content: "Question"}}, MaxTokens: 2}
	result := make(chan modelcall.RequestBudget, 1)
	go func() { result <- p.RequestBudget(t.Context(), req) }()
	testutil.WaitFor(t, "defer the CPU renderer", func() bool { return r.Readiness().State == "insufficient_memory" })
	_, release, err := r.acquire(t.Context())
	testutil.FailErr(t, "acquire runtime gate during CPU wait", err)
	if r.config.HostMemory.Snapshot().ReservedBytes != 0 || r.loaded != nil {
		t.Fatal("waiting renderer retained resources")
	}
	release()
	available.Add(1)
	budget := <-result
	if budget.Err != nil || !budget.Exact || budget.Input != 3 || r.generation != 0 || r.Readiness().State != "idle" {
		t.Fatalf("cold CPU measurement under a persistent warning: %+v, runtime=%+v", budget, r.Readiness())
	}
}

func TestColdRendererWaitsThroughCriticalWithEnoughReclaimableBytes(t *testing.T) {
	p, r := fixtureProviderBackend(t, "mlx")
	var critical atomic.Bool
	critical.Store(true)
	r.config.SystemMemory = func() (inference.LiveMemory, error) {
		return inference.LiveMemory{AvailableBytes: 4 << 30, Pressure: testPressure(critical.Load())}, nil
	}
	req := modelcall.CompletionRequest{Messages: []api.Message{{Role: api.MessageRoleUser, Content: "Question"}}, MaxTokens: r.config.ContextLimit}
	done := make(chan error, 1)
	go func() {
		_, err := p.Complete(t.Context(), req)
		done <- err
	}()
	testutil.WaitFor(t, "defer the CPU allocation during critical pressure", func() bool {
		return r.Readiness().State == "insufficient_memory"
	})
	_, release, err := r.acquire(t.Context())
	testutil.FailErr(t, "take the gate while the renderer waits", err)
	if r.prepared != nil || r.loaded != nil || r.generation != 0 || r.config.HostMemory.Snapshot().ReservedBytes != 0 {
		t.Fatal("critical pressure allowed the cold renderer to measure or reserve memory")
	}
	release()
	critical.Store(false)
	if err := <-done; !errors.Is(err, ErrContextCapacityExceeded) || r.generation != 0 {
		t.Fatalf("oversized request after pressure cleared: %v, generation %d", err, r.generation)
	}
}
