package assembly

import (
	"context"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/coordinator/surface"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/pkg/api"
)

func cloneImplementSessionState(state surface.ImplementSessionState) surface.ImplementSessionState {
	state.PendingOverlayIDs = slices.Clone(state.PendingOverlayIDs)
	state.PendingOverlayPaths = slices.Clone(state.PendingOverlayPaths)
	return state
}

// seedState initializes the per-build reading from an incoming frame.
func (e *promptSurface) seedState(state *surface.ImplementSessionState) {
	if e == nil || state == nil {
		return
	}
	e.state = cloneImplementSessionState(*state)
	e.stateLoaded = true
}

// sessionState returns the per-build session state reading, taking it lazily on
// first use through deps.ImplementSessionState.
func (e *promptSurface) sessionState(ctx context.Context, sess *api.Session) surface.ImplementSessionState {
	if e == nil {
		return surface.ImplementSessionState{}
	}
	if e.stateLoaded {
		return cloneImplementSessionState(e.state)
	}
	if e.deps.ImplementSessionState != nil && sess != nil {
		e.state = cloneImplementSessionState(e.deps.ImplementSessionState(ctx, sess))
	}
	e.stateLoaded = true
	return cloneImplementSessionState(e.state)
}

// invalidateState drops the memoised session state reading and profile so the
// next use observes state written during assembly.
func (e *promptSurface) invalidateState() {
	if e == nil {
		return
	}
	e.state = surface.ImplementSessionState{}
	e.stateLoaded = false
	e.profile = surface.TurnProfile{}
	e.profileKey = coordinatorProfileKey{}
	e.profileValid = false
}

// stampCurrentState copies the loaded reading onto frame when one is held.
func (e *promptSurface) stampCurrentState(frame *inject.CoordinatorTurnFrame) {
	if e == nil || frame == nil || !e.stateLoaded {
		return
	}
	s := cloneImplementSessionState(e.state)
	frame.SessionState = &s
}

// stampSessionState ensures a reading is held and stamps a copy onto frame.
func (e *promptSurface) stampSessionState(ctx context.Context, sess *api.Session, frame *inject.CoordinatorTurnFrame) {
	if e == nil || frame == nil {
		return
	}
	s := e.sessionState(ctx, sess)
	frame.SessionState = &s
}

// coordinatorProfile returns the memoised profile and the state used to select it.
func (e *promptSurface) coordinatorProfile(
	ctx context.Context,
	sess *api.Session,
	frame inject.CoordinatorTurnFrame,
	history []api.Message,
	turn *TurnAssemblyScratch,
) (surface.TurnProfile, surface.ImplementSessionState) {
	implState := e.sessionState(ctx, sess)
	surfaceID := ""
	if turn != nil {
		surfaceID = strings.TrimSpace(turn.SurfaceID)
	}
	key := coordinatorProfileKey{
		runID:     strings.TrimSpace(frame.RunContext.RunID),
		runPhase:  strings.TrimSpace(frame.RunContext.CurrentPhase),
		surfaceID: surfaceID,
	}
	if e != nil && e.profileValid && e.profileKey == key {
		return e.profile, implState
	}
	var profile surface.TurnProfile
	if surfaceID != "" {
		profile = surface.ResolveTurnProfileForSurface(surfaceID, frame.RunContext, sess)
	} else {
		profile = surface.ResolveTurnProfile(frame.RunContext, sess, history, implState)
	}
	if profile.SurfaceID == toolcontract.SurfaceImplementInvestigate && e != nil && e.deps.CompactNative != nil {
		profile.CompactNative = e.deps.CompactNative(ctx, sess)
	}
	if e != nil {
		e.profile = profile
		e.profileKey = key
		e.profileValid = true
	}
	return profile, implState
}
