package toolexecution

import (
	"context"
	"slices"
	"time"

	"github.com/lycaon/lycaon/internal/capabilitygrants"
	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/tools"
)

// SandboxRoots lists what the boundary a process of this call would get opens.
func (e *Boundary) SandboxRoots(ctx context.Context, tc tools.ToolContext) ([]confine.SandboxRoot, bool) {
	return confine.SandboxRoots(e.actionConfineRequest(ctx, tc))
}

// CapabilityStandings reports where the session stands on every
// capability_request field, by the policy that would answer a request.
// offered are the fields this agent's process tools accept.
func (e *ProcessAuthority) CapabilityStandings(ctx context.Context, tc tools.ToolContext, offered []string) ([]capabilitygrants.Standing, error) {
	e.Boundary.applySessionListenGrant(ctx, &tc)
	e.Boundary.applySessionLoopbackGrant(ctx, &tc)
	held := callCapabilities(tc, e.Boundary.actionConfineRequest(ctx, tc))
	var live map[string]hitl.ApprovalGrantScope
	if gate := e.Approvals.approvalGate; gate != nil {
		live = capabilitygrants.LiveScopes(gate.ListGrants(tc.ChatSessionID()), tc.Identity.ProjectID, time.Now())
	}
	routes := confine.SupportedRoutes()
	var out []capabilitygrants.Standing
	for _, field := range toolcontract.CapabilityRequestFields() {
		standing := capabilitygrants.Standing{Field: field, State: capabilitygrants.StateRequestable, Scope: live[field]}
		if held[field] {
			standing.Scope = capabilitygrants.WiderScope(hitl.ApprovalGrantScopeOnce, standing.Scope)
		}
		if standing.Scope != "" {
			standing.State = capabilitygrants.StateGranted
		}
		if !routeSupports(routes, field) || standing.Scope == "" && !slices.Contains(offered, field) {
			standing.State, standing.Scope = capabilitygrants.StateUnsupported, ""
			out = append(out, standing)
			continue
		}
		verdict, err := e.executionVerdict(ctx, tc, field)
		if err != nil {
			return nil, err
		}
		if verdict != nil {
			standing.AskRequired = new(verdict.Required())
			if verdict.Denied {
				standing.State, standing.Scope, standing.AskRequired = capabilitygrants.StateDenied, "", nil
			}
		}
		out = append(out, standing)
	}
	return out, nil
}

// executionVerdict is policy's answer to a command that requests one
// execution capability, or nil for a field whose answer needs a target.
func (e *ProcessAuthority) executionVerdict(ctx context.Context, tc tools.ToolContext, field string) (*hitl.ApprovalResult, error) {
	tc.Execution.ProcessControl = field == "process_control"
	tc.Execution.CredentialStore = field == "credential_store"
	tc.Execution.HostExecution = field == "host_execution"
	if !tc.Execution.ProcessControl && !tc.Execution.CredentialStore && !tc.Execution.HostExecution {
		return nil, nil
	}
	return e.Approvals.evaluatePreSpawn(ctx, e.executionCapabilityAction(ctx, "command", map[string]any{}, tc))
}

// callCapabilities names the fields this call's own boundary already carries.
func callCapabilities(tc tools.ToolContext, req confine.Request) map[string]bool {
	return map[string]bool{
		"host_resources":   len(tc.Host.HostResources) > 0,
		"socket_paths":     len(req.SocketGrants) > 0,
		"process_control":  req.ProcessControl || tc.ObservesHostProcesses(),
		"credential_store": req.CredentialStore,
		"host_execution":   req.HostExecution,
		"direct_ip":        req.Egress == confine.EgressDirectIP,
		"local_listen":     req.LocalListen,
		"loopback_connect": req.LoopbackConnect,
		"write_root":       len(req.GrantedWriteRoots)+len(req.GrantedWriteFiles) > 0,
		"read_path":        len(req.GrantedReadRoots)+len(req.GrantedReadFiles) > 0,
	}
}

// routeSupports reports whether this platform's boundary can carry a field.
// Only host execution runs without one.
func routeSupports(routes confine.RouteSupport, field string) bool {
	switch field {
	case "host_execution":
		return true
	case "socket_paths":
		return routes.UnixSocketGrants
	case "direct_ip":
		return routes.DirectIP
	default:
		return routes.ProcessSandbox
	}
}
