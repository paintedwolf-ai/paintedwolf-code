package approvalstate

import (
	"errors"
	"strings"

	"github.com/lycaon/lycaon/internal/confine"
)

type controlPlaneReadSlot struct {
	checkpoint string
	binding    confine.ControlPlaneAccessBinding
	permit     *confine.ControlPlanePermit
}

func controlPlaneReadKey(identity confine.ControlPlaneInvocation, digest string) string {
	return strings.Join([]string{identity.ProjectID, identity.SessionID, identity.ToolCallID, identity.ExecutionID, digest}, "\x00")
}

// InstallControlPlaneRead records the chosen current-action review once.
func (r *SandboxPathGrantRuntime) InstallControlPlaneRead(
	identity confine.ControlPlaneInvocation,
	binding confine.ControlPlaneAccessBinding,
	digest, checkpoint string,
) (bool, error) {
	if r == nil || digest == "" || checkpoint == "" {
		return false, errors.New("control-plane read review is incomplete")
	}
	key := controlPlaneReadKey(identity, digest)
	r.controlPlaneMu.Lock()
	defer r.controlPlaneMu.Unlock()
	if current, ok := r.controlPlaneReads.Load(key); ok {
		if current.checkpoint == checkpoint && current.binding == binding {
			return false, nil
		}
		return false, errors.New("another control-plane review already names this action")
	}
	permit, err := confine.NewControlPlaneReadPermit(binding, identity)
	if err != nil {
		return false, err
	}
	for _, evicted := range r.controlPlaneReads.Store(key, controlPlaneReadSlot{checkpoint: checkpoint, binding: binding, permit: permit}) {
		evicted.permit.Revoke()
	}
	return true, nil
}

// ControlPlaneRead retrieves the originating permit without resetting its use.
func (r *SandboxPathGrantRuntime) ControlPlaneRead(
	identity confine.ControlPlaneInvocation, binding confine.ControlPlaneAccessBinding, digest string,
) *confine.ControlPlanePermit {
	if r == nil {
		return nil
	}
	slot, ok := r.controlPlaneReads.Load(controlPlaneReadKey(identity, digest))
	if !ok || slot.binding != binding {
		return nil
	}
	return slot.permit
}

// RevokeControlPlaneRead rolls back only the permit installed by this checkpoint.
func (r *SandboxPathGrantRuntime) RevokeControlPlaneRead(identity confine.ControlPlaneInvocation, digest, checkpoint string) {
	if r == nil {
		return
	}
	key := controlPlaneReadKey(identity, digest)
	r.controlPlaneMu.Lock()
	defer r.controlPlaneMu.Unlock()
	if slot, ok := r.controlPlaneReads.Load(key); ok && slot.checkpoint == checkpoint {
		slot.permit.Revoke()
		r.controlPlaneReads.Delete(key)
	}
}
