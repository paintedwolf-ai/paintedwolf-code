package tools

import (
	"slices"
	"strings"
	"sync"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/pathgrant"
)

// reviewedLaunch is the boundary a person has answered for. A call and its
// steps share it, so an answer about a wider one holds for the steps that
// follow.
type reviewedLaunch struct {
	mu       sync.Mutex
	boundary confine.Request
}

// exceeds returns what launch may reach beyond the answers: nothing for the
// reviewed boundary, for less, and for paths that a person has granted.
func (r *reviewedLaunch) exceeds(launch confine.Request, answered []pathgrant.Path) []hitl.LaunchChange {
	r.mu.Lock()
	reviewed := r.boundary
	r.mu.Unlock()
	if ExecutionBoundaryDigest(reviewed) == ExecutionBoundaryDigest(launch) {
		return nil
	}
	var out []hitl.LaunchChange
	if ExecutionBoundaryDigest(unlistedBoundary(reviewed)) != ExecutionBoundaryDigest(unlistedBoundary(launch)) {
		out = append(out, hitl.LaunchChange{Kind: hitl.LaunchOther})
	}
	if launch.HostExecution {
		// The answer covers a program without a sandbox, which nothing below limits.
		return out
	}
	paths := func(kind hitl.LaunchChangeKind, launched, before []string, access pathgrant.Access, tree bool) {
		for _, path := range launched {
			if !slices.Contains(before, path) && !granted(answered, path, access, tree) {
				out = append(out, hitl.LaunchChange{Kind: kind, Path: path})
			}
		}
	}
	protected := func(kind hitl.LaunchChangeKind, launched, before []confine.ProtectedPathGrant, access pathgrant.Access) {
		for _, grant := range launched {
			if !slices.Contains(before, grant) && !granted(answered, grant.ApprovedPath, access, grant.Subtree) {
				out = append(out, hitl.LaunchChange{Kind: kind, Path: grant.ApprovedPath})
			}
		}
	}
	paths(hitl.LaunchReaches, launch.Roots, reviewed.Roots, "", true)
	paths(hitl.LaunchWrites, launch.GrantedWriteRoots, reviewed.GrantedWriteRoots, pathgrant.AccessWrite, true)
	paths(hitl.LaunchWrites, launch.GrantedWriteFiles, reviewed.GrantedWriteFiles, pathgrant.AccessWrite, false)
	protected(hitl.LaunchWrites, launch.ProtectedWriteGrants, reviewed.ProtectedWriteGrants, pathgrant.AccessWrite)
	protected(hitl.LaunchWrites, launch.PolicyWriteGrants, reviewed.PolicyWriteGrants, "")
	paths(hitl.LaunchReads, launch.GrantedReadRoots, reviewed.GrantedReadRoots, pathgrant.AccessRead, true)
	paths(hitl.LaunchReads, launch.GrantedReadFiles, reviewed.GrantedReadFiles, pathgrant.AccessRead, false)
	paths(hitl.LaunchReads, launch.ReadRoots, reviewed.ReadRoots, pathgrant.AccessRead, true)
	protected(hitl.LaunchReads, launch.ProtectedReadGrants, reviewed.ProtectedReadGrants, pathgrant.AccessRead)
	paths(hitl.LaunchReads, reviewed.ReadDenyPaths, launch.ReadDenyPaths, pathgrant.AccessRead, true)
	if reviewed.ReadOnlyProject && !launch.ReadOnlyProject {
		out = append(out, hitl.LaunchChange{Kind: hitl.LaunchWritesProject})
	}
	for _, socket := range launch.SocketGrants {
		if !slices.Contains(reviewed.SocketGrants, socket) {
			out = append(out, hitl.LaunchChange{Kind: hitl.LaunchReaches, Path: socket.ApprovedPath})
		}
	}
	if widerPorts(launch.LocalListen, launch.LocalListenPorts, reviewed.LocalListen, reviewed.LocalListenPorts) ||
		widerPorts(launch.LoopbackConnect, launch.LoopbackConnectPorts, reviewed.LoopbackConnect, reviewed.LoopbackConnectPorts) ||
		launch.Egress != reviewed.Egress || launch.SocksProxyEnv != reviewed.SocksProxyEnv ||
		!slices.Equal(executionBoundarySet(launch.DirectIPDeclared), executionBoundarySet(reviewed.DirectIPDeclared)) {
		out = append(out, hitl.LaunchChange{Kind: hitl.LaunchNetwork})
	}
	return uniqueCompactSlice(nil, out)
}

// unlistedBoundary keeps what exceeds does not compare by itself.
func unlistedBoundary(req confine.Request) confine.Request {
	return confine.Request{
		OwnRootsOnly: req.OwnRootsOnly, ProcessControl: req.ProcessControl, CredentialStore: req.CredentialStore,
		HostExecution: req.HostExecution, ProjectID: req.ProjectID, SessionScratchRoot: req.SessionScratchRoot,
		SessionOutputRoot: req.SessionOutputRoot, HostServices: req.HostServices,
	}
}

func granted(answered []pathgrant.Path, path string, access pathgrant.Access, tree bool) bool {
	return access.Valid() && strings.TrimSpace(path) != "" && slices.ContainsFunc(answered, func(grant pathgrant.Path) bool {
		return (grant.Tree || !tree) && pathgrant.Covers(grant, path, access)
	})
}

// widerPorts reports whether ports are open that were not reviewed. No port
// list means every port.
func widerPorts(on bool, ports []uint16, reviewedOn bool, reviewed []uint16) bool {
	if !on {
		return false
	}
	if !reviewedOn {
		return true
	}
	if len(reviewed) == 0 {
		return false
	}
	return len(ports) == 0 || slices.ContainsFunc(ports, func(port uint16) bool { return !slices.Contains(reviewed, port) })
}

// answeredPaths are the paths that a person has granted for this launch.
func (tc ToolContext) answeredPaths() []pathgrant.Path {
	return append(slices.Clone(tc.Files.AnsweredPaths), tc.Files.ApprovedFileAccess...)
}

// LaunchChanges returns what req may reach beyond what the person has answered
// for this call. It is empty for a call without an execution approval.
func (tc ToolContext) LaunchChanges(req confine.Request) []hitl.LaunchChange {
	if !tc.HasExecutionApproval() {
		return nil
	}
	return tc.Execution.executionPermit.launch.exceeds(req, tc.answeredPaths())
}

// AcceptLaunch records that a person has answered for req. It holds for the
// other steps of the call.
func (tc ToolContext) AcceptLaunch(req confine.Request) {
	if !tc.HasExecutionApproval() {
		return
	}
	launch := tc.Execution.executionPermit.launch
	launch.mu.Lock()
	defer launch.mu.Unlock()
	launch.boundary = req
}
