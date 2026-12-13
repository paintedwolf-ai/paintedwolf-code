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

// AllApprovalTargetKinds returns every declared approval target kind.
func AllApprovalTargetKinds() []ApprovalTargetKind {
	return []ApprovalTargetKind{
		ApprovalTargetAction,
		ApprovalTargetDestination,
		ApprovalTargetPackage,
		ApprovalTargetSocket,
		ApprovalTargetDirectIP,
		ApprovalTargetLocalPort,
		ApprovalTargetLocalListen,
		ApprovalTargetLoopbackConnect,
		ApprovalTargetSecret,
		ApprovalTargetWriteRoot,
		ApprovalTargetCredentialFile,
		ApprovalTargetKeyMaterial,
		ApprovalTargetReadPath,
		ApprovalTargetPath,
		ApprovalTargetControlPlaneRead,
		ApprovalTargetControlPlaneWrite,
		ApprovalTargetHostExecution,
		ApprovalTargetProcessControl,
		ApprovalTargetCredentialStore,
		ApprovalTargetProcess,
		ApprovalTargetProcessInventory,
	}
}

// ApprovalTargetKindControlPlane returns the typed target kind for a control-plane access mode.
func ApprovalTargetKindControlPlane(access confine.FilesystemAccess) ApprovalTargetKind {
	switch access {
	case confine.AccessRead:
		return ApprovalTargetControlPlaneRead
	case confine.AccessWrite:
		return ApprovalTargetControlPlaneWrite
	default:
		return ApprovalTargetKind("control_plane_" + string(access))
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

var approvalTargetAxes = map[ApprovalTargetKind]coverageAxis{
	ApprovalTargetAction:            axisAction,
	ApprovalTargetDestination:       axisAction,
	ApprovalTargetPackage:           axisAction,
	ApprovalTargetHostExecution:     axisAction,
	ApprovalTargetProcessControl:    axisAction,
	ApprovalTargetCredentialStore:   axisAction,
	ApprovalTargetProcess:           axisAction,
	ApprovalTargetProcessInventory:  axisAction,
	ApprovalTargetSocket:            axisSocket,
	ApprovalTargetDirectIP:          axisDirectIP,
	ApprovalTargetLocalPort:         axisLocalPort,
	ApprovalTargetLocalListen:       axisLocalListen,
	ApprovalTargetLoopbackConnect:   axisLoopbackConnect,
	ApprovalTargetSecret:            axisSecret,
	ApprovalTargetWriteRoot:         axisWritePath,
	ApprovalTargetCredentialFile:    axisWritePath,
	ApprovalTargetKeyMaterial:       axisWritePath,
	ApprovalTargetReadPath:          axisReadPath,
	ApprovalTargetControlPlaneRead:  axisControlPlaneRead,
	ApprovalTargetControlPlaneWrite: axisControlPlaneWrite,
}

func requiredCoverageAxis(target ApprovalTarget) coverageAxis {
	if target.Kind == ApprovalTargetPath {
		if access, _ := target.Details["access"].(string); access == string(pathgrant.AccessRead) {
			return axisReadPath
		}
		return axisWritePath
	}
	if axis, ok := approvalTargetAxes[target.Kind]; ok {
		return axis
	}
	return axisAction
}

func controlPlaneCoverageAxis(access confine.FilesystemAccess) coverageAxis {
	switch access {
	case confine.AccessRead:
		return axisControlPlaneRead
	case confine.AccessWrite:
		return axisControlPlaneWrite
	default:
		return coverageAxis("control_plane_" + string(access))
	}
}
