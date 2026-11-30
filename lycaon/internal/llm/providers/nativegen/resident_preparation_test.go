package nativegen

import (
	"context"
	"sync/atomic"
	"testing"

	"github.com/lycaon/lycaon/internal/inference"
	"github.com/lycaon/lycaon/internal/modelstore"
	"github.com/lycaon/lycaon/internal/testutil"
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
