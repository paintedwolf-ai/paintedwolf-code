package approvalstate

import (
	"errors"
	"strconv"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/identitykey"
)

type controlPlaneAccessSlot struct {
	checkpoint string
	binding    confine.ControlPlaneAccessBinding
	permit     *confine.ControlPlanePermit
}

func controlPlaneAccessKey(identity confine.ControlPlaneInvocation, digest string) (identitykey.Key, error) {
	key, err := identitykey.Of(identity.SessionID, identity.ToolCallID, digest)
	if err != nil {
		return "", err
	}
	return key.With(identity.ProjectID, identity.ExecutionID, strconv.FormatBool(identity.NativeRead)), nil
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
	key, err := controlPlaneAccessKey(identity, digest)
	if err != nil {
		return false, err
	}
	r.controlPlaneMu.Lock()
	defer r.controlPlaneMu.Unlock()
	if current, ok := r.controlPlaneAccess.Load(key.String()); ok {
		if current.checkpoint == checkpoint && current.binding == binding {
			return false, nil
		}
		return false, errors.New("another control-plane review already names this action")
	}
	permit, err := confine.NewControlPlanePermit(binding, identity)
	if err != nil {
		return false, err
	}
	for _, evicted := range r.controlPlaneAccess.Store(key.String(), controlPlaneAccessSlot{checkpoint: checkpoint, binding: binding, permit: permit}) {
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
	key, err := controlPlaneAccessKey(identity, digest)
	if err != nil {
		return nil
	}
	slot, ok := r.controlPlaneAccess.Load(key.String())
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
	key, err := controlPlaneAccessKey(identity, digest)
	if err != nil {
		return
	}
	r.controlPlaneMu.Lock()
	defer r.controlPlaneMu.Unlock()
	if slot, ok := r.controlPlaneAccess.Load(key.String()); ok && slot.checkpoint == checkpoint {
		slot.permit.Revoke()
		r.controlPlaneAccess.Delete(key.String())
	}
}
