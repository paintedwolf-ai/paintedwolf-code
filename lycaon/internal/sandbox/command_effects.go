package sandbox

import (
	"context"
	"fmt"

	"github.com/lycaon/lycaon/internal/toolcontract"
)

// ProfileCommandEffects returns the command effects declared for profileID in profiles.
func ProfileCommandEffects(profiles []ToolProfile, profileID string) (toolcontract.CommandEffects, error) {
	if profileID == "" {
		return 0, fmt.Errorf("explicit command profile required")
	}
	for _, p := range profiles {
		if p.ID == profileID {
			return p.CommandEffects, nil
		}
	}
	return 0, fmt.Errorf("unknown tool profile %q", profileID)
}

// CommandEffects reads the same effective profile snapshot as tool and path
// checks. An absent declaration admits no program operation.
func (b *Boundary) CommandEffects(ctx context.Context, profileID string) (toolcontract.CommandEffects, error) {
	if b == nil || profileID == "" {
		return 0, fmt.Errorf("explicit command profile required")
	}
	profile, ok := b.lookupProfile(ctx, profileID)
	if !ok {
		return 0, fmt.Errorf("unknown tool profile %q", profileID)
	}
	return ProfileCommandEffects([]ToolProfile{profile}, profileID)
}

// EffectsHeldByPosture are the profile's command effects that the session's
// posture withholds.
func (b *Boundary) EffectsHeldByPosture(ctx context.Context, profileID string) toolcontract.CommandEffects {
	if b == nil {
		return 0
	}
	profile, _ := b.lookupProfile(ctx, profileID)
	return profile.HeldByPosture
}

// EffectsHeldByAskMode are the profile's command effects that Ask mode
// withholds after posture restriction.
func (b *Boundary) EffectsHeldByAskMode(ctx context.Context, profileID string) toolcontract.CommandEffects {
	if b == nil {
		return 0
	}
	profile, _ := b.lookupProfile(ctx, profileID)
	return profile.HeldByAskMode
}

// CommandOperationAllowed preserves explicit profile denies across both retained
// operation identities and public command forms without requiring JSON schemas.
func (b *Boundary) CommandOperationAllowed(ctx context.Context, profileID, identity, command string) (bool, error) {
	profile, ok := b.lookupProfile(ctx, profileID)
	if !ok {
		return false, fmt.Errorf("unknown tool profile %q", profileID)
	}
	if profile.ToolDenied(identity) {
		return false, nil
	}
	identities, err := toolcontract.CommandPolicyIdentities(command)
	if err != nil {
		return false, err
	}
	for candidate := range identities.All {
		if profile.ToolDenied(candidate) {
			return false, nil
		}
	}
	return true, nil
}

// ExplicitToolDenied reports whether the active profile explicitly denies
// toolName (independent of allowlist omissions for retired schemas).
func (b *Boundary) ExplicitToolDenied(ctx context.Context, profileID, toolName string) (bool, error) {
	if b == nil || profileID == "" {
		return false, fmt.Errorf("explicit command profile required")
	}
	profile, ok := b.lookupProfile(ctx, profileID)
	if !ok {
		return false, fmt.Errorf("unknown tool profile %q", profileID)
	}
	return profile.ToolDenied(toolName), nil
}
