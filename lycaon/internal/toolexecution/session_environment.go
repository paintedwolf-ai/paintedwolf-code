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
		capability, _ := toolcontract.CapabilityForRequestField(field)
		standing := capabilitygrants.Standing{Field: field, State: capabilitygrants.StateRequestable, Scope: live[field]}
		if held&capability != 0 {
			standing.Scope = capabilitygrants.WiderScope(hitl.ApprovalGrantScopeOnce, standing.Scope)
		}
		if standing.Scope != "" {
			standing.State = capabilitygrants.StateGranted
		}
		if !routeSupports(routes, capability) || standing.Scope == "" && !slices.Contains(offered, field) {
			standing.State, standing.Scope = capabilitygrants.StateUnsupported, ""
			out = append(out, standing)
			continue
		}
		verdict, err := e.executionVerdict(ctx, tc, capability)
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
func (e *ProcessAuthority) executionVerdict(ctx context.Context, tc tools.ToolContext, capability toolcontract.Capability) (*hitl.ApprovalResult, error) {
	tc.Execution.ProcessControl = capability == toolcontract.CapabilityProcessControl
	tc.Execution.CredentialStore = capability == toolcontract.CapabilityCredentialStore
	tc.Execution.HostExecution = capability == toolcontract.CapabilityHostExecution
	if !tc.Execution.ProcessControl && !tc.Execution.CredentialStore && !tc.Execution.HostExecution {
		return nil, nil
	}
	return e.Approvals.evaluatePreSpawn(ctx, e.executionCapabilityAction(ctx, "command", map[string]any{}, tc))
}

// callCapabilities gathers the capabilities this call's own boundary carries.
func callCapabilities(tc tools.ToolContext, req confine.Request) toolcontract.Capability {
	var held toolcontract.Capability
	carry := func(present bool, capability toolcontract.Capability) {
		if present {
			held |= capability
		}
	}
	carry(len(tc.Host.HostResources) > 0, toolcontract.CapabilityHostResource)
	carry(len(req.SocketGrants) > 0, toolcontract.CapabilitySocket)
	carry(req.ProcessControl || tc.ObservesHostProcesses(), toolcontract.CapabilityProcessControl)
	carry(req.CredentialStore, toolcontract.CapabilityCredentialStore)
	carry(req.HostExecution, toolcontract.CapabilityHostExecution)
	carry(req.Egress == confine.EgressDirectIP, toolcontract.CapabilityDirectIP)
	carry(req.LocalListen, toolcontract.CapabilityLocalListen)
	carry(req.LoopbackConnect, toolcontract.CapabilityLoopbackConnect)
	carry(len(req.GrantedWriteRoots)+len(req.GrantedWriteFiles) > 0, toolcontract.CapabilityWriteRoot)
	carry(len(req.GrantedReadRoots)+len(req.GrantedReadFiles) > 0, toolcontract.CapabilityReadPath)
	return held
}

// routeSupports reports whether this platform's boundary can carry a capability.
// Only host execution runs without one.
func routeSupports(routes confine.RouteSupport, capability toolcontract.Capability) bool {
	switch capability {
	case toolcontract.CapabilityHostExecution:
		return true
	case toolcontract.CapabilitySocket:
		return routes.UnixSocketGrants
	case toolcontract.CapabilityDirectIP:
		return routes.DirectIP
	default:
		return routes.ProcessSandbox
	}
}
