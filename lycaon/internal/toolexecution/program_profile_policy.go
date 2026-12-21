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

// CommandOperationAllowed preserves native binding exclusions without consulting
// the retired standalone schema surface.
func (p *ApprovalPolicyEngine) CommandOperationAllowed(ctx context.Context, profileID, identity, command string) (bool, error) {
	if p == nil || p.profile == nil {
		return false, fmt.Errorf("command profile policy required")
	}
	return p.profile.CommandOperationAllowed(ctx, profileID, identity, command)
}

// RecordRelationAllowed delegates record relation read authority to the same
// profile boundary used for command operation admission.
func (p *ApprovalPolicyEngine) RecordRelationAllowed(ctx context.Context, profileID, relation string) (bool, error) {
	if p == nil || p.profile == nil {
		return false, fmt.Errorf("command profile policy required")
	}
	return p.profile.RecordRelationAllowed(ctx, profileID, relation)
}
