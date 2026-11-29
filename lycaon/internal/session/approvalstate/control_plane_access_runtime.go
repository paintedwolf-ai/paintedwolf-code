package approvalstate

import (
	"errors"
	"strconv"
	"strings"

	"github.com/lycaon/lycaon/internal/confine"
)

type controlPlaneAccessSlot struct {
	checkpoint string
	binding    confine.ControlPlaneAccessBinding
	permit     *confine.ControlPlanePermit
}

func controlPlaneAccessKey(identity confine.ControlPlaneInvocation, digest string) string {
	return strings.Join([]string{identity.ProjectID, identity.SessionID, identity.ToolCallID, identity.ExecutionID, strconv.FormatBool(identity.NativeRead), digest}, "\x00")
}

// InstallControlPlaneAccess records the chosen current-action review once.
func (r *SandboxPathGrantRuntime) InstallControlPlaneAccess(
	identity confine.ControlPlaneInvocation,
	binding confine.ControlPlaneAccessBinding,
	digest, checkpoint string,
) (bool, error) {
	if r == nil || digest == "" || checkpoint == "" {
		return false, errors.New("control-plane review is incomplete")
	}
	key := controlPlaneAccessKey(identity, digest)
	r.controlPlaneMu.Lock()
	defer r.controlPlaneMu.Unlock()
	if current, ok := r.controlPlaneAccess.Load(key); ok {
		if current.checkpoint == checkpoint && current.binding == binding {
			return false, nil
		}
		return false, errors.New("another control-plane review already names this action")
	}
	permit, err := confine.NewControlPlanePermit(binding, identity)
	if err != nil {
		return false, err
	}
	for _, evicted := range r.controlPlaneAccess.Store(key, controlPlaneAccessSlot{checkpoint: checkpoint, binding: binding, permit: permit}) {
		evicted.permit.Revoke()
	}
	return true, nil
}

// ControlPlaneAccess retrieves the originating permit without resetting its use.
func (r *SandboxPathGrantRuntime) ControlPlaneAccess(
	identity confine.ControlPlaneInvocation, binding confine.ControlPlaneAccessBinding, digest string,
) *confine.ControlPlanePermit {
	if r == nil {
		return nil
	}
	slot, ok := r.controlPlaneAccess.Load(controlPlaneAccessKey(identity, digest))
	if !ok || slot.binding != binding {
		return nil
	}
	return slot.permit
}

// RevokeControlPlaneAccess rolls back only the permit installed by this checkpoint.
func (r *SandboxPathGrantRuntime) RevokeControlPlaneAccess(identity confine.ControlPlaneInvocation, digest, checkpoint string) {
	if r == nil {
		return
	}
	key := controlPlaneAccessKey(identity, digest)
	r.controlPlaneMu.Lock()
	defer r.controlPlaneMu.Unlock()
	if slot, ok := r.controlPlaneAccess.Load(key); ok && slot.checkpoint == checkpoint {
		slot.permit.Revoke()
		r.controlPlaneAccess.Delete(key)
	}
}
