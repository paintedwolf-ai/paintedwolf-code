package approvalstate

import (
	"errors"
	"strings"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/settings"
)

func (r *SandboxPathGrantRuntime) controlPlaneStore() hitl.CapabilityGrantStore {
	r.pathGrantsMu.Lock()
	defer r.pathGrantsMu.Unlock()
	if r.grantStore == nil {
		r.grantStore = settings.NewMemoryCapabilityGrantStore()
	}
	return r.grantStore
}

// SetGrantStore connects control-plane one-use grants to the gate's unified store.
func (r *SandboxPathGrantRuntime) SetGrantStore(store hitl.CapabilityGrantStore) {
	if r == nil || store == nil {
		return
	}
	r.pathGrantsMu.Lock()
	defer r.pathGrantsMu.Unlock()
	r.grantStore = store
}

// InstallControlPlaneAccess records the chosen current-action review as a scope=once grant.
func (r *SandboxPathGrantRuntime) InstallControlPlaneAccess(
	identity confine.ControlPlaneInvocation,
	binding confine.ControlPlaneAccessBinding,
	digest, checkpoint string,
) (bool, error) {
	if r == nil || strings.TrimSpace(digest) == "" || strings.TrimSpace(checkpoint) == "" {
		return false, errors.New("control-plane review is incomplete")
	}
	delta := hitl.ControlPlaneOnceGrantDelta(identity, digest, binding)
	grant := *delta.Grant
	grant.OwnerOperationID = strings.TrimSpace(checkpoint)
	return r.controlPlaneStore().ApplyGrant(grant)
}

// ControlPlaneAccess retrieves the originating permit without resetting its use.
func (r *SandboxPathGrantRuntime) ControlPlaneAccess(
	identity confine.ControlPlaneInvocation, binding confine.ControlPlaneAccessBinding, digest string,
) *confine.ControlPlanePermit {
	if r == nil {
		return nil
	}
	return r.controlPlaneStore().ControlPlanePermit(identity, binding, digest)
}

// RevokeControlPlaneAccess rolls back only the permit installed by this checkpoint.
func (r *SandboxPathGrantRuntime) RevokeControlPlaneAccess(identity confine.ControlPlaneInvocation, digest, checkpoint string) {
	if r == nil {
		return
	}
	key, err := hitl.ControlPlaneOncePermitKey(identity, digest)
	if err != nil {
		return
	}
	id := hitl.OnceGrantID(hitl.ApprovalGrantCategoryControlPlane, key)
	_, _ = r.controlPlaneStore().RevokeGrantInstalledBy(id, strings.TrimSpace(checkpoint))
}
