package hitl

import (
	"strings"

	"github.com/lycaon/lycaon/internal/identitykey"
)

// EffectPermitIdentity keeps one-action authority separate from reusable semantic
// grants. ExecutionID is empty only for retained structured invocations. It never
// replaces the actual initiating model ToolCallID.
type EffectPermitIdentity struct {
	SessionID   string `json:"session_id"`
	ToolCallID  string `json:"tool_call_id"`
	ExecutionID string `json:"execution_id,omitempty"`
}

// PermitBinding binds a scope=once grant to one exact invocation and its digests.
type PermitBinding struct {
	Identity          EffectPermitIdentity `json:"identity"`
	ActionDigest      string               `json:"action_digest"`
	RequestDigest     string               `json:"request_digest,omitempty"`
	ConfinementDigest string               `json:"confinement_digest,omitempty"`
}

// Valid reports whether the permit carries a valid invocation identity and action digest.
func (p PermitBinding) Valid() bool {
	return p.Identity.Valid() && strings.TrimSpace(p.ActionDigest) != ""
}

// Clone returns a heap copy of p, or nil when p is nil.
func (p *PermitBinding) Clone() *PermitBinding {
	if p == nil {
		return nil
	}
	cp := *p
	return &cp
}

func (i EffectPermitIdentity) Valid() bool {
	return strings.TrimSpace(i.SessionID) != "" && strings.TrimSpace(i.ToolCallID) != "" && strings.TrimSpace(i.ExecutionID) == i.ExecutionID &&
		!strings.ContainsAny(i.SessionID+i.ToolCallID+i.ExecutionID, "\x00\x01")
}

// Key is an ephemeral permit key, not the stable semantic GrantKey. Additional
// parts, such as the action digest, are principal parts too.
func (i EffectPermitIdentity) Key(parts ...string) (identitykey.Key, error) {
	key, err := identitykey.Of(append([]string{i.SessionID, i.ToolCallID}, parts...)...)
	if err != nil {
		return "", err
	}
	return key.With(i.ExecutionID), nil
}
