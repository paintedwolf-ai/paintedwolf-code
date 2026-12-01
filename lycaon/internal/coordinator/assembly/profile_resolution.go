package assembly

import (
	"context"
	"strings"

	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/coordinator/surface"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/pkg/api"
)

// resolveCoordinatorProfile returns the profile and the state used to select it.
func (e *promptSurface) resolveCoordinatorProfile(
	ctx context.Context,
	sess *api.Session,
	frame inject.CoordinatorTurnFrame,
	history []api.Message,
	turn *TurnAssemblyScratch,
) (surface.TurnProfile, surface.ImplementSessionState) {
	implState := e.implementSessionState(ctx, sess)
	var profile surface.TurnProfile
	if turn != nil && strings.TrimSpace(turn.SurfaceID) != "" {
		profile = surface.ResolveTurnProfileForSurface(strings.TrimSpace(turn.SurfaceID), frame.RunContext, sess)
	} else {
		profile = surface.ResolveTurnProfile(frame.RunContext, sess, history, implState)
	}
	if profile.SurfaceID == toolcontract.SurfaceImplementInvestigate && e.deps.CompactNative != nil {
		profile.CompactNative = e.deps.CompactNative(ctx, sess)
	}
	return profile, implState
}
