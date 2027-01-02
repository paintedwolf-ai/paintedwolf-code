package toolprofiles

import (
	"context"
	"fmt"

	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/toolcontract"
)

// CommandEffects delegates to the executor's profile boundary, retaining its
// invocation snapshot and worker overlays rather than inventing another map.
func (p *ProfilePolicyEngine) CommandEffects(ctx context.Context, profileID string) (toolcontract.CommandEffects, error) {
	if p == nil {
		return 0, fmt.Errorf("command profile policy required")
	}
	source, ok := p.boundary.(interface {
		CommandEffects(context.Context, string) (toolcontract.CommandEffects, error)
	})
	if !ok {
		return 0, fmt.Errorf("profile boundary has no command effect contract")
	}
	return source.CommandEffects(ctx, profileID)
}

// ProfileRecordsReach delegates to the executor's profile boundary to compute
// the effective records reach for profileID.
func (p *ProfilePolicyEngine) ProfileRecordsReach(
	ctx context.Context,
	sessionID string,
	profileID string,
	topology recordrelations.Topology,
) (recordrelations.Reach, bool) {
	if p == nil {
		return recordrelations.Reach{}, false
	}
	source, ok := p.boundary.(interface {
		ProfileRecordsReach(context.Context, string, string, recordrelations.Topology) (recordrelations.Reach, bool)
	})
	if !ok {
		return recordrelations.Reach{}, false
	}
	return source.ProfileRecordsReach(ctx, sessionID, profileID, topology)
}

// PinnedRecordsReach delegates to the boundary's pinned snapshot reach; it
// describes what a turn is shown and grants nothing.
func (p *ProfilePolicyEngine) PinnedRecordsReach(
	ctx context.Context,
	sessionID string,
	profileID string,
	topology recordrelations.Topology,
) (recordrelations.Reach, bool) {
	if p == nil {
		return recordrelations.Reach{}, false
	}
	source, ok := p.boundary.(interface {
		PinnedRecordsReach(context.Context, string, string, recordrelations.Topology) (recordrelations.Reach, bool)
	})
	if !ok {
		return recordrelations.Reach{}, false
	}
	return source.PinnedRecordsReach(ctx, sessionID, profileID, topology)
}

// FreezeCommandProfile captures the same complete effective profile for effect
// declarations and operation visibility, including session worker overlays.
func (p *ProfilePolicyEngine) FreezeCommandProfile(ctx context.Context, profileID string) (context.Context, toolcontract.CommandEffects, error) {
	if p == nil {
		return ctx, 0, fmt.Errorf("command profile policy required")
	}
	snapshots, ok := p.boundary.(interface {
		WithToolProfileSnapshot(context.Context, string) (context.Context, error)
	})
	if !ok {
		return ctx, 0, fmt.Errorf("command profile snapshot boundary required")
	}
	frozen, err := snapshots.WithToolProfileSnapshot(ctx, profileID)
	if err != nil {
		return ctx, 0, err
	}
	effects, err := p.CommandEffects(frozen, profileID)
	return frozen, effects, err
}

// EffectsHeldByPosture are the profile's command effects that the session's
// posture withholds.
func (p *ProfilePolicyEngine) EffectsHeldByPosture(ctx context.Context, profileID string) toolcontract.CommandEffects {
	if p == nil {
		return 0
	}
	source, ok := p.boundary.(interface {
		EffectsHeldByPosture(context.Context, string) toolcontract.CommandEffects
	})
	if !ok {
		return 0
	}
	return source.EffectsHeldByPosture(ctx, profileID)
}

// EffectsHeldByAskMode are the profile's command effects that Ask mode
// withholds after posture restriction.
func (p *ProfilePolicyEngine) EffectsHeldByAskMode(ctx context.Context, profileID string) toolcontract.CommandEffects {
	if p == nil {
		return 0
	}
	source, ok := p.boundary.(interface {
		EffectsHeldByAskMode(context.Context, string) toolcontract.CommandEffects
	})
	if !ok {
		return 0
	}
	return source.EffectsHeldByAskMode(ctx, profileID)
}

// CommandOperationAllowed retains host and profile exclusions for a native
// binding while its standalone structured schema may be absent.
func (p *ProfilePolicyEngine) CommandOperationAllowed(ctx context.Context, profileID, identity, command string) (bool, error) {
	if p == nil {
		return false, fmt.Errorf("command profile policy required")
	}
	if denied, _ := p.runtimeDenied(identity); denied {
		return false, nil
	}
	if command != "" {
		if ids, err := toolcontract.CommandPolicyIdentities(command); err == nil {
			for candidate := range ids.All {
				if denied, _ := p.runtimeDenied(candidate); denied {
					return false, nil
				}
			}
		}
	}
	boundary, ok := p.boundary.(interface {
		CommandOperationAllowed(context.Context, string, string, string) (bool, error)
	})
	if !ok {
		return false, fmt.Errorf("native operation profile boundary required")
	}
	return boundary.CommandOperationAllowed(ctx, profileID, identity, command)
}

// ExplicitToolDenied reports whether runtime or profile policy explicitly
// denies toolName, honoring legacy restrictions during command conversion.
func (p *ProfilePolicyEngine) ExplicitToolDenied(ctx context.Context, profileID, toolName string) (bool, error) {
	if p == nil {
		return false, fmt.Errorf("command profile policy required")
	}
	if denied, _ := p.runtimeDenied(toolName); denied {
		return true, nil
	}
	boundary, ok := p.boundary.(interface {
		ExplicitToolDenied(context.Context, string, string) (bool, error)
	})
	if !ok {
		return false, fmt.Errorf("explicit tool denial boundary required")
	}
	return boundary.ExplicitToolDenied(ctx, profileID, toolName)
}
