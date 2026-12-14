package hitl

import (
	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/pathgrant"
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

// coverageAxis is the typed authority axis required by an action-set target.
type coverageAxis string

const (
	axisAction            coverageAxis = "action"
	axisSocket            coverageAxis = "socket"
	axisDirectIP          coverageAxis = "direct_ip"
	axisLocalPort         coverageAxis = "local_port"
	axisLocalListen       coverageAxis = "local_listen"
	axisLoopbackConnect   coverageAxis = "loopback_connect"
	axisSecret            coverageAxis = "secret"
	axisWritePath         coverageAxis = "write_path"
	axisReadPath          coverageAxis = "read_path"
	axisControlPlaneRead  coverageAxis = "control_plane_read"
	axisControlPlaneWrite coverageAxis = "control_plane_write"
)

type approvalTargetSpec struct {
	Kind api.ApprovalTargetKind
	Axis coverageAxis
}

// approvalTargetRegistry is the single ordered source of truth mapping every
// declared api.ApprovalTargetKind to its required authority coverage axis.
var approvalTargetRegistry = []approvalTargetSpec{
	{Kind: api.ApprovalTargetKindAction, Axis: axisAction},
	{Kind: api.ApprovalTargetKindActionSet, Axis: axisAction},
	{Kind: api.ApprovalTargetKindTool, Axis: axisAction},
	{Kind: api.ApprovalTargetKindHostResource, Axis: axisAction},
	{Kind: api.ApprovalTargetKindDestination, Axis: axisAction},
	{Kind: api.ApprovalTargetKindPackage, Axis: axisAction},
	{Kind: api.ApprovalTargetKindSocket, Axis: axisSocket},
	{Kind: api.ApprovalTargetKindDirectIP, Axis: axisDirectIP},
	{Kind: api.ApprovalTargetKindLocalPort, Axis: axisLocalPort},
	{Kind: api.ApprovalTargetKindLocalListen, Axis: axisLocalListen},
	{Kind: api.ApprovalTargetKindLoopbackConnect, Axis: axisLoopbackConnect},
	{Kind: api.ApprovalTargetKindSecret, Axis: axisSecret},
	{Kind: api.ApprovalTargetKindSecretRecipient, Axis: axisSecret},
	{Kind: api.ApprovalTargetKindWriteRoot, Axis: axisWritePath},
	{Kind: api.ApprovalTargetKindCredentialFile, Axis: axisWritePath},
	{Kind: api.ApprovalTargetKindKeyMaterial, Axis: axisWritePath},
	{Kind: api.ApprovalTargetKindReadPath, Axis: axisReadPath},
	{Kind: api.ApprovalTargetKindPath, Axis: axisWritePath},
	{Kind: api.ApprovalTargetKindControlPlaneRead, Axis: axisControlPlaneRead},
	{Kind: api.ApprovalTargetKindControlPlaneWrite, Axis: axisControlPlaneWrite},
	{Kind: api.ApprovalTargetKindHostExecution, Axis: axisAction},
	{Kind: api.ApprovalTargetKindProcessControl, Axis: axisAction},
	{Kind: api.ApprovalTargetKindCredentialStore, Axis: axisAction},
	{Kind: api.ApprovalTargetKindProcess, Axis: axisAction},
	{Kind: api.ApprovalTargetKindProcessInventory, Axis: axisAction},
}

var approvalTargetIndex = buildApprovalTargetIndex()

func buildApprovalTargetIndex() map[api.ApprovalTargetKind]coverageAxis {
	idx := make(map[api.ApprovalTargetKind]coverageAxis, len(approvalTargetRegistry))
	for _, spec := range approvalTargetRegistry {
		idx[spec.Kind] = spec.Axis
	}
	return idx
}

// AllApprovalTargetKinds returns every declared approval target kind in registry order.
func AllApprovalTargetKinds() []api.ApprovalTargetKind {
	out := make([]api.ApprovalTargetKind, len(approvalTargetRegistry))
	for i, spec := range approvalTargetRegistry {
		out[i] = spec.Kind
	}
	return out
}

func requiredCoverageAxis(target ApprovalTarget) (coverageAxis, bool) {
	if target.Kind == api.ApprovalTargetKindPath {
		if access, _ := target.Details["access"].(string); access == string(pathgrant.AccessRead) {
			return axisReadPath, true
		}
		return axisWritePath, true
	}
	axis, ok := approvalTargetIndex[target.Kind]
	return axis, ok
}

func controlPlaneCoverageAxis(access confine.FilesystemAccess) (coverageAxis, bool) {
	switch access {
	case confine.AccessRead:
		return axisControlPlaneRead, true
	case confine.AccessWrite:
		return axisControlPlaneWrite, true
	default:
		return "", false
	}
}
