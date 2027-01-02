package toolexecution

import (
	"context"
	"fmt"

	"github.com/lycaon/lycaon/internal/toolcontract"
)

// FreezeCommandProfile delegates to the same profile boundary used by normal
// tool approval. Freezing declarations never suppresses a reached approval.
func (p *ApprovalPolicyEngine) FreezeCommandProfile(ctx context.Context, profileID string) (context.Context, toolcontract.CommandEffects, error) {
	if p == nil || p.profile == nil {
		return ctx, 0, fmt.Errorf("command profile policy required")
	}
	return p.profile.FreezeCommandProfile(ctx, profileID)
}

// EffectsHeldByPosture delegates to the profile boundary.
func (p *ApprovalPolicyEngine) EffectsHeldByPosture(ctx context.Context, profileID string) toolcontract.CommandEffects {
	if p == nil {
		return 0
	}
	return p.profile.EffectsHeldByPosture(ctx, profileID)
}

// EffectsHeldByAskMode delegates to the profile boundary.
func (p *ApprovalPolicyEngine) EffectsHeldByAskMode(ctx context.Context, profileID string) toolcontract.CommandEffects {
	if p == nil {
		return 0
	}
	return p.profile.EffectsHeldByAskMode(ctx, profileID)
}

// CommandOperationAllowed preserves native binding exclusions without consulting
// the retired standalone schema surface.
func (p *ApprovalPolicyEngine) CommandOperationAllowed(ctx context.Context, profileID, identity, command string) (bool, error) {
	if p == nil || p.profile == nil {
		return false, fmt.Errorf("command profile policy required")
	}
	return p.profile.CommandOperationAllowed(ctx, profileID, identity, command)
}

// ExplicitToolDenied reports whether the profile explicitly denies toolName.
func (p *ApprovalPolicyEngine) ExplicitToolDenied(ctx context.Context, profileID, toolName string) (bool, error) {
	if p == nil || p.profile == nil {
		return false, fmt.Errorf("command profile policy required")
	}
	return p.profile.ExplicitToolDenied(ctx, profileID, toolName)
}
