package nativegen

import (
	"errors"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/inference"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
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
	if err := r.waitForLiveMemory(t.Context(), selection, 1, time.Now()); !errors.Is(err, ErrMemoryPressureTimeout) || errors.Is(err, inference.ErrCapacity) {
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
	testutil.FailErr(t, "fit the incremental allocation", r.checkGrowth(plan, obs))
	available--
	if err := r.checkGrowth(plan, obs); !errors.Is(err, inference.ErrCapacity) {
		t.Fatalf("accepted the oversized allocation: %v", err)
	}
}
