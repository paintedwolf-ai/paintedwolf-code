package nativegen

import (
	"context"
	"sync/atomic"
	"testing"

	"github.com/lycaon/lycaon/internal/inference"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/modelstore"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestOnlyPendingMatchingLocalPreparationDefersIdleWarningEviction(t *testing.T) {
	for _, end := range []string{"released", "canceled", "remapped", "replacement", "critical", "insufficient"} {
		t.Run(end, func(t *testing.T) {
			_, r := fixtureProviderBackend(t, "mlx")
			manifest, err := r.config.ModelStore.Active()
			testutil.FailErr(t, "read signed revision", err)
			selected := manifest[DefaultModelID+"/mlx"]
			id, err := runtimeArtifactID(selected)
			testutil.FailErr(t, "identify signed revision", err)
			r.memoryEnvelopes = []memoryEnvelope{{Artifact: id, PrefillChunk: r.config.PrefillChunk, MaxContext: 4096, PeakBytes: 256 << 20, MarginBytes: 1 << 30}}
			var pressure atomic.Uint32
			var available atomic.Uint64
			available.Store(3 << 30)
			r.config.SystemMemory = func() (inference.LiveMemory, error) {
				return inference.LiveMemory{Pressure: inference.MemoryPressure(pressure.Load()), AvailableBytes: available.Load()}, nil
			}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			var routed atomic.Bool
			routed.Store(true)
			current := func(context.Context) bool { return routed.Load() }
			if hold := r.RetainForPreparation(ctx, DefaultModelID, current); hold != nil || r.loaded != nil {
				t.Fatal("cold preparation acquired a resident hold")
			}
			testutil.FailErr(t, "warm model", r.Warm(ctx, DefaultModelID))
			r.loaded.process.memory = memoryObservation{AllocatedDeviceBytes: 128 << 20}
			if hold := r.RetainForPreparation(ctx, "other-model", current); hold != nil {
				t.Fatal("unselected tier acquired a hold")
			}
			release := r.RetainForPreparation(ctx, DefaultModelID, current)
			if release == nil {
				t.Fatal("did not retain selected resident")
			}
			defer release()
			pressure.Store(uint32(inference.PressureWarning))
			for range 2 {
				r.checkModelMemory(t.Context())
			}
			if r.loaded == nil {
				t.Fatal("evicted during a fitting local preparation")
			}
			switch end {
			case "released":
				release()
			case "canceled":
				cancel()
			case "remapped":
				routed.Store(false)
			case "replacement":
				selected.Revision = "replacement"
				testutil.FailErr(t, "replace active revision", r.config.ModelStore.Activate(modelstore.SignedManifest{Manifest: selected, Signature: "fixture"}))
			case "critical":
				pressure.Store(uint32(inference.PressureCritical))
			case "insufficient":
				available.Store(liveLoadHeadroomBytes + 1)
			}
			for range 2 {
				r.checkModelMemory(t.Context())
			}
			if r.loaded != nil {
				t.Fatal("invalid or completed preparation prevented idle eviction")
			}
		})
	}
}

func TestResidentPreparationHandsOffAfterFittingToNativeGeneration(t *testing.T) {
	p, r := fixtureProviderBackend(t, "mlx")
	manifests, err := r.config.ModelStore.Active()
	testutil.FailErr(t, "load manifest", err)
	id, err := runtimeArtifactID(manifests[DefaultModelID+"/mlx"])
	testutil.FailErr(t, "identify manifest", err)
	r.memoryEnvelopes = []memoryEnvelope{{Artifact: id, PrefillChunk: r.config.PrefillChunk, MaxContext: 4096, PeakBytes: 256 << 20, MarginBytes: 1 << 30}}
	var pressure atomic.Uint32
	r.config.SystemMemory = func() (inference.LiveMemory, error) {
		return inference.LiveMemory{Pressure: inference.MemoryPressure(pressure.Load()), AvailableBytes: 3 << 30}, nil
	}
	testutil.FailErr(t, "warm model", r.Warm(t.Context(), DefaultModelID))
	initial := r.loaded
	initial.process.memory = memoryObservation{AllocatedDeviceBytes: 128 << 20}
	release := r.RetainForPreparation(t.Context(), DefaultModelID, func(context.Context) bool { return true })
	if release == nil {
		t.Fatal("no resident hold")
	}
	ctx := modelcall.WithResidentPreparation(t.Context(), release)
	defer modelcall.ReleaseResidentPreparation(ctx)
	pressure.Store(uint32(inference.PressureWarning))
	check := func(stage string) {
		t.Helper()
		for range 2 {
			r.checkModelMemory(ctx)
		}
		if r.loaded != initial || !modelcall.HasResidentPreparation(ctx) {
			t.Fatalf("lost preparation during %s", stage)
		}
	}
	check("opening decision")
	check("tool projection")
	req := modelcall.CompletionRequest{Messages: []api.Message{{Role: api.MessageRoleUser, Content: "two plus two?"}}, MaxTokens: 8}
	budget := p.RequestBudget(ctx, req)
	testutil.FailErr(t, "fit the projected request", budget.Err)
	check("after exact measurement")
	check("destination screening")
	stream, err := p.Stream(ctx, req)
	testutil.FailErr(t, "dispatch with same resident", err)
	result, _, err := modelcall.CollectStream(stream)
	testutil.FailErr(t, "collect complete answer", err)
	// The terminal chunk precedes the worker's release of the native gate.
	for range stream {
	}
	if result.Content != "4" || r.loaded != initial || modelcall.HasResidentPreparation(ctx) {
		t.Fatalf("native handoff: %q, same resident=%v, pending=%v", result.Content, r.loaded == initial, modelcall.HasResidentPreparation(ctx))
	}
	for range 2 {
		r.checkModelMemory(ctx)
	}
	if r.loaded != nil {
		t.Fatal("completed turn retained an idle model")
	}
}
