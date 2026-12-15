package hitl

import (
	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/pkg/api"
)

// ApprovalTargetKindControlPlane returns the wire approval target kind for a
// control-plane filesystem access mode.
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
