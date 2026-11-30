//go:build darwin && arm64

package nativegen

import (
	"errors"
	"testing"

	"github.com/lycaon/lycaon/internal/inference"
)

func TestProductionResidentWarningEnvelope(t *testing.T) {
	const artifact = "080e17f977edb9396c50df9462e2519000dd324be0ae55b4d026f51c791d86e3"
	for _, tc := range []struct {
		name, machine, build, artifact string
		ram                            uint64
		chunk, window                  int
		match                          bool
	}{
		{"boundary", "Mac14,12", "26B123", artifact, 16 << 30, 128, 28672, true},
		{"larger window", "Mac14,12", "26B123", artifact, 16 << 30, 128, 28673, false},
		{"other model", "Mac14,12", "26B123", "trained-model-revision", 16 << 30, 128, 28672, false},
		{"other machine", "Mac14,13", "26B123", artifact, 16 << 30, 128, 28672, false},
		{"other build", "Mac14,12", "26B124", artifact, 16 << 30, 128, 28672, false},
		{"other memory", "Mac14,12", "26B123", artifact, 32 << 30, 128, 28672, false},
		{"other prefill chunk", "Mac14,12", "26B123", artifact, 16 << 30, 256, 28672, false},
		{"normal-only M1", "MacBookPro18,3", "24G720", artifact, 32 << 30, 128, 28672, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pressure := inference.PressureWarning
			r := Runtime{
				config:          RuntimeConfig{Backend: "mlx", UnifiedMemory: true, PhysicalBytes: tc.ram, PrefillChunk: tc.chunk},
				memoryEnvelopes: measuredHostEnvelopes(tc.machine, tc.build, tc.ram),
			}
			r.config.SystemMemory = func() (inference.LiveMemory, error) {
				return inference.LiveMemory{AvailableBytes: 10 << 30, Pressure: pressure}, nil
			}
			row := r.warningFor(tc.artifact, tc.window)
			if (row != nil) != tc.match {
				t.Fatalf("unexpected warning row: %+v", row)
			}
			if _, _, err := r.loadBudget(row, 0); !errors.Is(err, inference.ErrCapacity) {
				t.Fatalf("cold warning admission: %v", err)
			}
			if _, _, err := r.loadBudget(row, 7<<30); (err == nil) != tc.match {
				t.Fatalf("resident warning admission: %v", err)
			}
			pressure = inference.PressureCritical
			if _, _, err := r.loadBudget(row, 7<<30); !errors.Is(err, inference.ErrCapacity) {
				t.Fatalf("critical resident admission: %v", err)
			}
		})
	}
}
