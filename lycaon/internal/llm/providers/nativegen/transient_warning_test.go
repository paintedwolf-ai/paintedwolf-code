package nativegen

import (
	"testing"

	"github.com/lycaon/lycaon/internal/inference"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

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
