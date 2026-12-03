package nativegen

import (
	"testing"

	"github.com/lycaon/lycaon/internal/inference"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestOversizedResidentReloadRetainsQualifiedRoomForNextCall(t *testing.T) {
	p, r := fixtureProviderBackend(t, "mlx")
	r.config.ContextLimit = 8192
	active, err := r.config.ModelStore.Active()
	testutil.FailErr(t, "read active manifest", err)
	id, err := runtimeArtifactID(active[DefaultModelID+"/mlx"])
	testutil.FailErr(t, "identify model", err)
	r.memoryEnvelopes = []memoryEnvelope{{Artifact: id, PrefillChunk: r.config.PrefillChunk, MaxContext: 4096, PeakBytes: 256 << 20, MarginBytes: 1 << 30}}
	device, err := r.config.Devices.Bind(r.config.PhysicalDevice)
	testutil.FailErr(t, "bind device", err)
	refused := 0
	r.config.SystemMemory = func() (inference.LiveMemory, error) {
		level := inference.PressureNormal
		if a := device.Snapshot().Active; a != nil && a.Step == "begin" && r.ContextWindow() > 4096 {
			refused++
			level = inference.PressureWarning
		}
		return inference.LiveMemory{AvailableBytes: 3 << 30, Pressure: level}, nil
	}
	testutil.FailErr(t, "load resident before submission", r.ensureLoaded(t.Context(), DefaultModelID))
	if got := r.ContextWindow(); got != 8192 {
		t.Fatalf("starting window=%d", got)
	}
	req := modelcall.CompletionRequest{Messages: []api.Message{{Role: api.MessageRoleUser, Content: "Question"}}, MaxTokens: 300}
	_, err = p.Complete(t.Context(), req)
	testutil.FailErr(t, "answer after qualified reload", err)
	if refused != 2 || r.ContextWindow() != 4096 || r.generation != 2 {
		t.Fatalf("warning checks %d, window %d, loads %d", refused, r.ContextWindow(), r.generation)
	}
	req.Messages = append(req.Messages, api.Message{Role: api.MessageRoleAssistant, Content: "4"}, api.Message{Role: api.MessageRoleUser, Content: "A different question"})
	req.MaxTokens = 560
	_, err = p.Complete(t.Context(), req)
	testutil.FailErr(t, "dispatch later request", err)
	if r.generation != 2 {
		t.Fatalf("follow-up reloaded model: generation %d", r.generation)
	}
}

func TestWindowRetryRequiresAnOversizedWarningResidentAndHeadroom(t *testing.T) {
	available := uint64(200)
	cap := &liveLoadError{pressure: "warning", available: &available, required: 100}
	warning := &memoryEnvelope{MaxContext: 4096}
	req := windowRequest{minimum: 300, reuseLimit: 4096}
	for _, tc := range []struct {
		name     string
		current  windowAttempt
		resident int
		warning  *memoryEnvelope
		cap      *liveLoadError
		want     windowAttempt
	}{
		{"eligible", initialWindow, 8192, warning, cap, qualifiedReload},
		{"no warning row", initialWindow, 8192, nil, cap, exactReload},
		{"inside warning row", initialWindow, 4096, warning, cap, exactReload},
		{"no byte headroom", initialWindow, 8192, warning, &liveLoadError{pressure: "warning", available: &available, required: 201}, exactReload},
		{"missing observation", initialWindow, 8192, warning, &liveLoadError{pressure: "warning"}, exactReload},
		{"critical", initialWindow, 8192, warning, &liveLoadError{pressure: "critical", available: &available}, exactReload},
		{"already retried", qualifiedReload, 8192, warning, cap, exactReload},
		{"exact minimum", exactReload, 8192, warning, cap, exactReload},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := requestAdmission{windowAttempt: tc.current}
			if got := a.nextWindowAttempt(req, 512, tc.resident, tc.warning, tc.cap); got != tc.want {
				t.Fatalf("retry %d, want %d", got, tc.want)
			}
		})
	}
}
