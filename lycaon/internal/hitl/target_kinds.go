package hitl

import (
	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/pathgrant"
)

// ApprovalTargetKind classifies one member target inside an ApprovalSubject.
type ApprovalTargetKind string

const (
	ApprovalTargetAction            ApprovalTargetKind = "action"
	ApprovalTargetDestination       ApprovalTargetKind = "destination"
	ApprovalTargetPackage           ApprovalTargetKind = "package"
	ApprovalTargetSocket            ApprovalTargetKind = "socket"
	ApprovalTargetDirectIP          ApprovalTargetKind = "direct_ip"
	ApprovalTargetLocalPort         ApprovalTargetKind = "local_port"
	ApprovalTargetLocalListen       ApprovalTargetKind = "local_listen"
	ApprovalTargetLoopbackConnect   ApprovalTargetKind = "loopback_connect"
	ApprovalTargetSecret            ApprovalTargetKind = "secret"
	ApprovalTargetWriteRoot         ApprovalTargetKind = "write_root"
	ApprovalTargetCredentialFile    ApprovalTargetKind = "credential_file"
	ApprovalTargetKeyMaterial       ApprovalTargetKind = "key_material"
	ApprovalTargetReadPath          ApprovalTargetKind = "read_path"
	ApprovalTargetPath              ApprovalTargetKind = "path"
	ApprovalTargetControlPlaneRead  ApprovalTargetKind = "control_plane_read"
	ApprovalTargetControlPlaneWrite ApprovalTargetKind = "control_plane_write"
	ApprovalTargetHostExecution     ApprovalTargetKind = ApprovalTargetKind(ApprovalSubjectHostExecution)
	ApprovalTargetProcessControl    ApprovalTargetKind = ApprovalTargetKind(ApprovalSubjectProcessControl)
	ApprovalTargetCredentialStore   ApprovalTargetKind = ApprovalTargetKind(ApprovalSubjectCredentialStore)
	ApprovalTargetProcess           ApprovalTargetKind = "process"
	ApprovalTargetProcessInventory  ApprovalTargetKind = "process_inventory"
)

// ApprovalTargetKindControlPlane returns the typed target kind for a control-plane access mode.
// Unknown access modes are rejected rather than synthesized.
func ApprovalTargetKindControlPlane(access confine.FilesystemAccess) (ApprovalTargetKind, bool) {
	switch access {
	case confine.AccessRead:
		return ApprovalTargetControlPlaneRead, true
	case confine.AccessWrite:
		return ApprovalTargetControlPlaneWrite, true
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
	Kind ApprovalTargetKind
	Axis coverageAxis
}

// approvalTargetRegistry is the single ordered source of truth for approval target kinds.
var approvalTargetRegistry = []approvalTargetSpec{
	{Kind: ApprovalTargetAction, Axis: axisAction},
	{Kind: ApprovalTargetDestination, Axis: axisAction},
	{Kind: ApprovalTargetPackage, Axis: axisAction},
	{Kind: ApprovalTargetSocket, Axis: axisSocket},
	{Kind: ApprovalTargetDirectIP, Axis: axisDirectIP},
	{Kind: ApprovalTargetLocalPort, Axis: axisLocalPort},
	{Kind: ApprovalTargetLocalListen, Axis: axisLocalListen},
	{Kind: ApprovalTargetLoopbackConnect, Axis: axisLoopbackConnect},
	{Kind: ApprovalTargetSecret, Axis: axisSecret},
	{Kind: ApprovalTargetWriteRoot, Axis: axisWritePath},
	{Kind: ApprovalTargetCredentialFile, Axis: axisWritePath},
	{Kind: ApprovalTargetKeyMaterial, Axis: axisWritePath},
	{Kind: ApprovalTargetReadPath, Axis: axisReadPath},
	{Kind: ApprovalTargetPath, Axis: axisWritePath},
	{Kind: ApprovalTargetControlPlaneRead, Axis: axisControlPlaneRead},
	{Kind: ApprovalTargetControlPlaneWrite, Axis: axisControlPlaneWrite},
	{Kind: ApprovalTargetHostExecution, Axis: axisAction},
	{Kind: ApprovalTargetProcessControl, Axis: axisAction},
	{Kind: ApprovalTargetCredentialStore, Axis: axisAction},
	{Kind: ApprovalTargetProcess, Axis: axisAction},
	{Kind: ApprovalTargetProcessInventory, Axis: axisAction},
}

var approvalTargetIndex = buildApprovalTargetIndex()

func buildApprovalTargetIndex() map[ApprovalTargetKind]coverageAxis {
	idx := make(map[ApprovalTargetKind]coverageAxis, len(approvalTargetRegistry))
	for _, spec := range approvalTargetRegistry {
		idx[spec.Kind] = spec.Axis
	}
	return idx
}

// AllApprovalTargetKinds returns every declared approval target kind in registry order.
func AllApprovalTargetKinds() []ApprovalTargetKind {
	out := make([]ApprovalTargetKind, len(approvalTargetRegistry))
	for i, spec := range approvalTargetRegistry {
		out[i] = spec.Kind
	}
	return out
}

func requiredCoverageAxis(target ApprovalTarget) (coverageAxis, bool) {
	if target.Kind == ApprovalTargetPath {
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
