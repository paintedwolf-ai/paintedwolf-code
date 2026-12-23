package invariants_test

import (
	"testing"

	"github.com/lycaon/lycaon/internal/coordinator/surface"
	"github.com/lycaon/lycaon/internal/spawn"
	"github.com/lycaon/lycaon/internal/toolcontract"
)

func TestCloseoutSurfaces(t *testing.T) {
	for _, id := range []string{toolcontract.SurfaceImplementInvestigate, spawn.SurfaceImplementSynthesis} {
		t.Run(id, func(t *testing.T) {
			if !surface.SurfaceDeliversReport(id) {
				t.Errorf("%s is not a closeout surface", id)
			}
			if _, err := surface.CompileToolPlan(surface.TurnProfile{SurfaceID: id}, 1); err != nil {
				t.Errorf("compile closeout surface %s: %v", id, err)
			}
		})
	}
}
