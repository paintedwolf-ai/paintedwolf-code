package hitl

import (
	"fmt"
	"slices"

	"github.com/lycaon/lycaon/internal/gate"
	"github.com/lycaon/lycaon/pkg/api"
)

// ElevatedEffectsForAction captures boundary facts before exact action identities
// are reduced to digests. It describes authority, never whether it was used.
func ElevatedEffectsForAction(action ProposedAction) []api.ElevatedAccessEffect {
	var effects []api.ElevatedAccessEffect
	if action.Execution.Contained.DirectIP || action.Execution.Contained.Egress == ContainedEgressDirectIP {
		effects = append(effects, api.ElevatedAccessEffectDirectNetwork)
	}
	if action.Execution.Contained.HostExecution {
		effects = append(effects, api.ElevatedAccessEffectHostExecution)
	}
	if action.Execution.Contained.ProcessControl || action.Execution.ProcessAccess == gate.ProcessAccessSignal {
		effects = append(effects, api.ElevatedAccessEffectProcessControl)
	}
	if action.Execution.Contained.CredentialStore {
		effects = append(effects, api.ElevatedAccessEffectCredentialStore)
	}
	if action.Execution.Contained.SocketCount > 0 || len(action.Sockets.SocketGrants) > 0 {
		effects = append(effects, api.ElevatedAccessEffectLocalService)
	}
	return effects
}

// ElevatedGrantEffects is shared by the composer and Saved approvals inventory.
func ElevatedGrantEffects(grant ApprovalGrant) []api.ElevatedAccessEffect {
	effects := slices.Clone(grant.ElevatedEffects)
	if spec, ok := ApprovalGrantCategorySpecFor(grant.Predicate.Category); ok && spec.ElevatedEffect != "" {
		effects = append(effects, spec.ElevatedEffect)
	}
	if grant.Predicate.Category == ApprovalGrantCategoryExecutionCapability {
		if spec, ok := ExecutionCapabilitySpecFor(grant.Predicate.Pattern); ok && spec.ElevatedEffect != "" {
			effects = append(effects, spec.ElevatedEffect)
		}
	}
	slices.Sort(effects)
	return slices.Compact(effects)
}

// ValidateElevatedEffects rejects unknown persisted boundary descriptors.
func ValidateElevatedEffects(effects []api.ElevatedAccessEffect) error {
	for _, effect := range effects {
		switch effect {
		case api.ElevatedAccessEffectDirectNetwork, api.ElevatedAccessEffectHostExecution, api.ElevatedAccessEffectProcessControl, api.ElevatedAccessEffectCredentialStore, api.ElevatedAccessEffectLocalService:
		default:
			return fmt.Errorf("unknown elevated effect %q", effect)
		}
	}
	return nil
}
