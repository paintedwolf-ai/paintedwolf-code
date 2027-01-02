package toolexecution

import (
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/identitykey"
	"github.com/lycaon/lycaon/pkg/api"
)

// UserGuidanceKey is the agent-public reject-data key read by policy templates.

// AttachUserGuidance sets the human's direction on a structured reject.
// Empty direction attaches nothing.

// capabilityDenialKey names one invocation's effect. Every part is required:
// the caller supplies the effect's action identity, never a substitute.
func capabilityDenialKey(sessionID, toolCallID, actionID string) (identitykey.Key, error) {
	return identitykey.Of(sessionID, toolCallID, actionID)
}

// rememberCapabilityDenial carries a checkpoint refusal across callbacks without an error return.
func (e *Rejections) rememberCapabilityDenial(sessionID, toolCallID, actionID string, final *hitl.CheckpointResponse) {
	if e == nil || final == nil || final.Status != api.CheckpointStatusRejected {
		return
	}
	key, err := capabilityDenialKey(sessionID, toolCallID, actionID)
	if err != nil {
		return
	}
	e.capabilityDenials.Store(key, struct{}{})
}

// takeCapabilityDenial consumes the refusal for this invocation; checkpoint results carry its guidance.
func (e *Rejections) takeCapabilityDenial(sessionID, toolCallID, actionID string) bool {
	if e == nil {
		return false
	}
	key, err := capabilityDenialKey(sessionID, toolCallID, actionID)
	if err != nil {
		return false
	}
	_, ok := e.capabilityDenials.LoadAndDelete(key)
	return ok
}
