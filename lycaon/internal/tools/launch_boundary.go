package tools

import (
	"context"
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
	turn     questionTurn
	mu       sync.Mutex
	boundary confine.Request
}

func newReviewedLaunch(boundary confine.Request) *reviewedLaunch {
	return &reviewedLaunch{turn: newQuestionTurn(), boundary: boundary}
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

// ReviewLaunch runs ask when req may reach more than the person has answered
// for. ask returns the boundary that the person allowed, which then holds for
// the other steps of the call. Steps that run together compare again after each
// other's answer. Nothing is asked for a call without an execution approval.
func (tc ToolContext) ReviewLaunch(ctx context.Context, req confine.Request, ask func([]hitl.LaunchChange) (confine.Request, error)) error {
	if !tc.HasExecutionApproval() {
		return nil
	}
	launch := tc.Execution.executionPermit.launch
	if len(launch.exceeds(req, tc.answeredPaths())) == 0 {
		return nil
	}
	release, err := launch.turn.take(ctx)
	if err != nil {
		return err
	}
	defer release()
	changes := launch.exceeds(req, tc.answeredPaths())
	if len(changes) == 0 {
		return nil
	}
	allowed, err := ask(changes)
	if err != nil {
		return err
	}
	launch.mu.Lock()
	defer launch.mu.Unlock()
	launch.boundary = allowed
	return nil
}
