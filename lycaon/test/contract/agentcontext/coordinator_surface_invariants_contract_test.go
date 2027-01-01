package contract

import (
	"testing"

	"github.com/lycaon/lycaon/internal/progress"
)

// A surface whose work needs a plan can also write one.
func TestCoordinatorSurfaceInvariants_progressGatedSurfacesCanWriteThePlan(t *testing.T) {
	t.Parallel()
	for id, offered := range loadImplementSurfaces(t) {
		if progress.GatedWithoutPlan(offered) {
			t.Errorf("surface %s offers work that needs a plan and no command to write it", id)
		}
	}
}

func TestCoordinatorSurfaceInvariants_implementSurfacesSubsetOfCoordinatorProfile(t *testing.T) {
	t.Parallel()
	profile := loadCoordinatorProfileTools(t)
	surfaces := loadImplementSurfaces(t)
	// Every surface tool fits within the coordinator profile.
	for _, id := range []string{surfaceImplementRouting, surfaceImplementDispatch, surfaceImplementSynthesis, surfaceImplementOverlayPromote, surfaceImplementPark, "implement_investigate"} {
		for _, tool := range surfaces[id] {
			if !coordinatorProfileGrantsTool(profile, tool) {
				t.Fatalf("%s lists %q which is not enabled on coordinator profile", id, tool)
			}
		}
	}
}
