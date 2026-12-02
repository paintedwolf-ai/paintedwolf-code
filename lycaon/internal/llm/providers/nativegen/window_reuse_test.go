package nativegen

import (
	"testing"

	"github.com/lycaon/lycaon/internal/inference"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestCalibratedReuseBandYieldsToMinimumAtInspectAndAtLoad(t *testing.T) {
	for _, phase := range []string{"reuse", "inspect", "load"} {
		t.Run(phase, func(t *testing.T) {
			p, r := fixtureProviderBackend(t, "mlx")
			t.Setenv("PW_NATIVEGEN_CONTEXT_PLAN", "1")
			r.config.ContextLimit = 32768
			r.config.HostMemory, _ = inference.NewMemoryBudget(2 << 30)
			active, err := r.config.ModelStore.Active()
			testutil.FailErr(t, "read revision", err)
			id, err := runtimeArtifactID(active[DefaultModelID+"/mlx"])
			testutil.FailErr(t, "identify revision", err)
			r.memoryEnvelopes = []memoryEnvelope{{Artifact: id, PrefillChunk: r.config.PrefillChunk, MaxContext: 32768}}
			if r.warningFor(id, 512) != nil {
				t.Fatal("normal-pressure measurements authorized warning admission")
			}
			device, err := r.config.Devices.Bind(r.config.PhysicalDevice)
			testutil.FailErr(t, "bind device", err)
			const exactWindow = 512
			const tight = liveLoadHeadroomBytes + (768+192)<<20 + exactWindow*(16<<10)
			r.config.SystemMemory = func() (inference.LiveMemory, error) {
				bytes := uint64(3 << 30)
				active := device.Snapshot().Active
				if phase == "inspect" || (phase == "load" && active != nil && active.Step == "load") {
					bytes = tight
				}
				return inference.LiveMemory{AvailableBytes: bytes}, nil
			}
			req := modelcall.CompletionRequest{Messages: []api.Message{{Role: api.MessageRoleUser, Content: "Question"}}, MaxTokens: 300}
			_, err = p.Complete(t.Context(), req)
			testutil.FailErr(t, "complete first turn", err)
			if phase != "reuse" {
				if r.ContextWindow() != exactWindow {
					t.Fatalf("fallback window=%d", r.ContextWindow())
				}
				return
			}
			req.MaxTokens = 560 // crosses a 256-token boundary and fits the retained 4K window.
			_, err = p.Complete(t.Context(), req)
			testutil.FailErr(t, "complete follow-up", err)
			if r.ContextWindow() != 4096 || r.generation != 1 {
				t.Fatalf("window=%d, generations=%d", r.ContextWindow(), r.generation)
			}
		})
	}
}

func TestTransientWarningAfterLoadKeepsWeightsWithoutAllocating(t *testing.T) {
	p, r := fixtureProviderBackend(t, "mlx")
	device, err := r.config.Devices.Bind(r.config.PhysicalDevice)
	testutil.FailErr(t, "bind device", err)
	begins := 0
	r.config.SystemMemory = func() (inference.LiveMemory, error) {
		pressure := inference.PressureNormal
		if active := device.Snapshot().Active; active != nil && active.Step == "begin" {
			begins++
			if begins == 1 {
				pressure = inference.PressureWarning
			}
		}
		return inference.LiveMemory{AvailableBytes: 3 << 30, Pressure: pressure}, nil
	}
	req := modelcall.CompletionRequest{Messages: []api.Message{{Role: api.MessageRoleUser, Content: "Question"}}, MaxTokens: 2}
	res, err := p.Complete(t.Context(), req)
	testutil.FailErr(t, "resume after the first warning sample clears", err)
	if res.Content != "4" || r.generation != 1 || begins != 2 {
		t.Fatalf("reply=%q, generations=%d, begin checks=%d", res.Content, r.generation, begins)
	}
}

func TestResidentWarningTurnUsesTheLoadedRevision(t *testing.T) {
	p, r := fixtureProviderBackend(t, "mlx")
	active, err := r.config.ModelStore.Active()
	testutil.FailErr(t, "read selected artifact", err)
	id, err := runtimeArtifactID(active[DefaultModelID+"/mlx"])
	testutil.FailErr(t, "identify selected artifact", err)
	r.memoryEnvelopes = []memoryEnvelope{{Artifact: id, PrefillChunk: r.config.PrefillChunk,
		MaxContext: 4096, PeakBytes: 256 << 20, MarginBytes: 1 << 30}}
	pressure := inference.PressureNormal
	r.config.SystemMemory = func() (inference.LiveMemory, error) {
		return inference.LiveMemory{AvailableBytes: 3 << 30, Pressure: pressure}, nil
	}
	req := modelcall.CompletionRequest{Messages: []api.Message{{Role: api.MessageRoleUser, Content: "Question"}}, MaxTokens: 2}
	_, err = p.Complete(t.Context(), req)
	testutil.FailErr(t, "load under normal pressure", err)
	r.loaded.process.memory = memoryObservation{AllocatedDeviceBytes: 128 << 20}
	pressure = inference.PressureWarning
	req.Messages = append(req.Messages, api.Message{Role: api.MessageRoleAssistant, Content: "4"}, api.Message{Role: api.MessageRoleUser, Content: "Repeat"})
	result, err := p.Complete(t.Context(), req)
	testutil.FailErr(t, "answer follow-up under warning", err)
	if result.Content != "4" || r.generation != 1 {
		t.Fatalf("follow-up=%q, generations=%d", result.Content, r.generation)
	}
}
