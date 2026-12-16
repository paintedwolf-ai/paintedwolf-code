package hitl

import (
	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/pkg/api"
)

// ApprovalTargetKindControlPlane returns the typed target kind for a control-plane access mode.
// Unknown access modes are rejected rather than synthesized.
func ApprovalTargetKindControlPlane(access confine.FilesystemAccess) (api.ApprovalTargetKind, bool) {
	switch access {
	case confine.AccessRead:
		return api.ApprovalTargetKindControlPlaneRead, true
	case confine.AccessWrite:
		return api.ApprovalTargetKindControlPlaneWrite, true
	default:
		return "", false
	}
}
