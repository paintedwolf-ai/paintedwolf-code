package toolexecution

import (
	"cmp"
	"context"

	"github.com/lycaon/lycaon/internal/capabilityrequest"
	"github.com/lycaon/lycaon/internal/commandsurface"
	"github.com/lycaon/lycaon/internal/egressgate"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
)

// SetLoopbackConnectGate wires pre-spawn local connection review.
func (e *Capabilities) SetLoopbackConnectGate(gate tools.LoopbackConnectGate) {
	if e != nil {
		e.loopbackConnectGate = gate
	}
}

func (e *Capabilities) preflightLoopbackConnectCapability(
	ctx context.Context,
	tool string,
	args map[string]any,
	tc tools.ToolContext,
) (*tools.LoopbackConnectResult, error) {
	if !tc.Invocation.Contract.Supports(toolcontract.CapabilityLoopbackConnect) {
		return nil, nil
	}
	capReq, reject := capabilityrequest.ParseCapabilityRequest(args)
	if reject != nil {
		return nil, e.Rejections.rejectBeforeInvoke(ctx, tool, tc.Identity.Agent, args, reject)
	}
	if capReq == nil || capReq.LoopbackConnect == nil {
		return nil, nil
	}
	return e.reviewLoopbackPorts(ctx, tool, args, tc, capReq.LoopbackConnect.Ports, tool, commandsurface.PrimaryCommandLine(args, nil))
}

// ReviewHTTPPort applies native local-service review when a running guest
// prepares its request. The returned context grants only the reviewed port.
func (e *Capabilities) ReviewHTTPPort(ctx context.Context, tc tools.ToolContext, args map[string]any, port uint16) (tools.ToolContext, error) {
	cardTool := cmp.Or(tc.Invocation.EntryTool, tc.Invocation.ToolName)
	line := "Python HTTP request"
	if attribution := egressgate.From(ctx); attribution != nil {
		cardTool = cmp.Or(attribution.Command.ToolName, cardTool)
		line = attribution.Command.CommandLine
	}
	// Reached request arguments belong to the native HTTP policy contract.
	// The approval card identifies the tool the person actually invoked.
	result, err := e.reviewLoopbackPorts(ctx, "http_request", args, tc, []uint16{port}, cardTool, line)
	if err != nil {
		return tc, err
	}
	tc.Local.OwnedLoopbackPorts = nil
	tc.Local.LoopbackConnectPorts = nil
	tc.Local.LoopbackConnectGranted = !result.RequiresOwnedListener
	if result.RequiresOwnedListener {
		tc.Local.OwnedLoopbackPorts = []uint16{port}
	} else {
		tc.Local.LoopbackConnectPorts = []uint16{port}
	}
	return tc, nil
}

func (e *Capabilities) reviewLoopbackPorts(ctx context.Context, tool string, args map[string]any, tc tools.ToolContext, ports []uint16, cardTool, line string) (*tools.LoopbackConnectResult, error) {
	if tc.Effects.Secrets.LocalConnectionsCovered(ports) {
		return &tools.LoopbackConnectResult{Authorized: true, Ports: ports}, nil
	}
	// Direct IP already carries local outbound authority.
	if tc.Direct.DirectIPRequested {
		return &tools.LoopbackConnectResult{Authorized: true}, nil
	}
	if tc.Local.LoopbackConnectGranted && axisPortsCovered(tc.Local.LoopbackConnectPorts, ports) {
		return &tools.LoopbackConnectResult{Authorized: true, Ports: spawnPortNarrowing(tc.Local.LoopbackConnectPorts, ports)}, nil
	}
	if e.loopbackConnectGate == nil {
		return nil, e.Rejections.rejectBeforeInvoke(ctx, tool, tc.Identity.Agent, args, &toolrejection.ToolReject{
			Code: policycode.SandboxApprovalUnavailable,
			Data: map[string]any{"reason": "loopback-connect approval is not configured"},
		})
	}
	permission, prepareErr := e.Secrets.prepareSecretPermission(ctx, tool, args, tc)
	if prepareErr != nil {
		return nil, prepareErr
	}
	result, err := tc.Local.PortReviews.Await(ctx, e.loopbackConnectGate, tools.LoopbackConnectAsk{
		SecretPermission: permission,
		SessionID:        tc.Identity.SessionID, ParentSessionID: tc.Identity.ParentSessionID,
		ProjectID: tc.Identity.ProjectID, ToolCallID: tc.Identity.ToolCallID,
		ProjectDir: tc.ActiveRootPath(), ToolName: cardTool,
		Command: line, Ports: ports,
		DeniedLoopbackPorts: deniedLoopbackPorts(tc),
	})
	if err != nil {
		return nil, e.Approvals.rejectApprovalErr(ctx, tool, tc.Identity.Agent, args, err)
	}
	if result.Denied {
		return nil, e.Rejections.rejectBeforeInvoke(ctx, tool, tc.Identity.Agent, args,
			approvalRefusalReject(policycode.SandboxLoopbackConnectDenied, result.DenialCause, result.ApprovalResolvedBy, result.UserGuidance))
	}
	if !result.Authorized {
		return nil, e.Rejections.rejectBeforeInvoke(ctx, tool, tc.Identity.Agent, args, &toolrejection.ToolReject{
			Code: policycode.SandboxApprovalUnavailable,
			Data: map[string]any{"reason": policycode.ApprovalExpired.String()},
		})
	}
	if result.SecretApproved {
		approveCapabilitySecretPermission(ctx, tc, permission)
	}
	result.Ports = spawnPortNarrowing(result.Ports, ports)
	return &result, nil
}

func deniedLoopbackPorts(tc tools.ToolContext) []uint16 {
	if tc.Source.WorkerViewBoundary == nil {
		return nil
	}
	return tc.Source.WorkerViewBoundary().DeniedLoopbackPorts
}
