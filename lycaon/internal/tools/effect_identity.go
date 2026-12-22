package tools

import (
	"context"
	"path/filepath"
	"strings"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/hitl"
)

func (tc ToolContext) PermitIdentity() hitl.EffectPermitIdentity {
	identity := hitl.EffectPermitIdentity{SessionID: tc.Identity.SessionID, ToolCallID: tc.Identity.ToolCallID}
	if tc.Invocation.NativeOperation != nil {
		identity.ExecutionID = tc.Invocation.NativeOperation.Invocation().Identity.ExecutionID
	}
	return identity
}

// EffectActionID identifies the reached native child without replacing the
// actual initiating model call used by transcript/checkpoint correlation.
func (tc ToolContext) EffectActionID() string {
	if tc.Invocation.NativeOperation != nil {
		return tc.Invocation.NativeOperation.Invocation().Identity.ExecutionID
	}
	return tc.Identity.ToolCallID
}

// NativeControlPlaneReadIdentity is the exact stage allowed to open a file
// through the native literal reader after protected-file review.
func (tc ToolContext) NativeControlPlaneReadIdentity() confine.ControlPlaneInvocation {
	identity := confine.ControlPlaneInvocation{
		ProjectID: tc.Identity.ProjectID, SessionID: tc.Identity.SessionID, ToolCallID: tc.Identity.ToolCallID,
	}
	if tc.Invocation.NativeOperation != nil && SupportsNativeControlPlaneRead(tc.Invocation.NativeOperation.Command()) {
		identity.ExecutionID = tc.EffectActionID()
		identity.NativeRead = true
	}
	return identity
}

// SupportsNativeControlPlaneRead identifies native literal owners with a held
// exact-file descriptor path at the effect boundary.
func SupportsNativeControlPlaneRead(command string) bool {
	switch command {
	case "cat", "head", "tail", "nl":
		return true
	default:
		return false
	}
}

// ExactControlPlaneReadPath resolves an explicit native operand. Qualified
// spelling is rebound against the current attachment before the file opens.
func (tc ToolContext) ExactControlPlaneReadPath(ctx context.Context, operand string) string {
	if filepath.IsAbs(operand) && filepath.Clean(operand) == operand {
		if parent, ok := fspath.CanonicalPathOrMissing(filepath.Dir(operand)); ok {
			return filepath.Join(parent, filepath.Base(operand))
		}
		return operand
	}
	if tc.Files.ResolveProtectedAttachment == nil || !strings.HasPrefix(operand, "@") {
		return ""
	}
	path, err := tc.Files.ResolveProtectedAttachment(ctx, operand)
	if err != nil {
		return ""
	}
	return path
}
