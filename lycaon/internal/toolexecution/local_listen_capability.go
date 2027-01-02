package toolexecution

import (
	"context"
	"strconv"
	"strings"

	"github.com/lycaon/lycaon/internal/capabilityrequest"
	"github.com/lycaon/lycaon/internal/hostprocess"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"

	"github.com/lycaon/lycaon/internal/commandsurface"

	"github.com/lycaon/lycaon/internal/toolcontract"
)

// SetLocalListenGate wires pre-spawn listener review.
func (e *Capabilities) SetLocalListenGate(gate tools.LocalListenGate) {
	if e != nil {
		e.localListenGate = gate
	}
}

// SetPortInventory wires the host listener reader used to check local_listen
// ports for pre-existing listeners. Nil uses hostprocess.New().
func (e *Capabilities) SetPortInventory(inv hostprocess.PortInventory) {
	if e != nil {
		e.portInventory = inv
	}
}

// noteLocalListenConflicts records a non-blocking notice on tc.Effects.Out when
// a call requesting local_listen names a port already held by another listener.
func (e *Capabilities) noteLocalListenConflicts(
	ctx context.Context,
	tc *tools.ToolContext,
	listen *tools.LocalListenResult,
	args map[string]any,
) {
	if tc == nil || tc.Effects.Out == nil || listen == nil || !listen.Authorized {
		return
	}
	ports := listen.Ports
	if len(ports) == 0 {
		if capReq, reject := capabilityrequest.ParseCapabilityRequest(args); reject == nil && capReq != nil && capReq.LocalListen != nil {
			ports = capReq.LocalListen.Ports
		}
	}
	if len(ports) == 0 {
		return
	}
	var inv hostprocess.PortInventory
	if e != nil {
		inv = e.portInventory
	}
	conflicts := hostprocess.CheckLocalListenPorts(ctx, inv, tc.Identity.SessionID, ports)
	if len(conflicts) == 0 {
		return
	}
	var foreignPorts, otherSessionPorts, unreadablePorts []string
	for _, c := range conflicts {
		p := strconv.Itoa(int(c.Port))
		switch c.HolderKind {
		case hostprocess.HolderForeignProcess:
			foreignPorts = append(foreignPorts, p)
		case hostprocess.HolderOtherSessionProcess:
			otherSessionPorts = append(otherSessionPorts, p)
		case hostprocess.HolderUnreadableProcess:
			unreadablePorts = append(unreadablePorts, p)
		}
	}
	details := map[string]any{}
	if len(foreignPorts) > 0 {
		details["foreign_ports"] = strings.Join(foreignPorts, ", ")
	}
	if len(otherSessionPorts) > 0 {
		details["other_session_ports"] = strings.Join(otherSessionPorts, ", ")
	}
	if len(unreadablePorts) > 0 {
		details["unreadable_ports"] = strings.Join(unreadablePorts, ", ")
	}
	tc.Effects.Out.WithLock(func(out *tools.ToolInvocationOut) {
		out.Facts = out.Facts.WithFeedback(policycode.LocalListenPortConflict, details, nil)
	})
}

// preflightLocalListenCapability resolves a listener field before spawn.
func (e *Capabilities) preflightLocalListenCapability(
	ctx context.Context,
	tool string,
	args map[string]any,
	tc tools.ToolContext,
) (*tools.LocalListenResult, error) {
	if !tc.Invocation.Contract.Supports(toolcontract.CapabilityLocalListen) {
		return nil, nil
	}
	capReq, reject := capabilityrequest.ParseCapabilityRequest(args)
	if reject != nil {
		return nil, e.Rejections.rejectBeforeInvoke(ctx, tool, tc.Identity.Agent, args, reject)
	}
	if capReq == nil || capReq.LocalListen == nil {
		return nil, nil
	}
	ports := append([]uint16(nil), capReq.LocalListen.Ports...)
	// Direct IP includes listener authority.
	if tc.Direct.DirectIPRequested {
		return &tools.LocalListenResult{Authorized: true, Ports: nil}, nil
	}
	if tc.Local.LocalListenGranted && axisPortsCovered(tc.Local.LocalListenPorts, ports) {
		return &tools.LocalListenResult{Authorized: true, Ports: spawnPortNarrowing(tc.Local.LocalListenPorts, ports)}, nil
	}
	if e.localListenGate == nil {
		return nil, e.Rejections.rejectBeforeInvoke(ctx, tool, tc.Identity.Agent, args, &toolrejection.ToolReject{
			Code: policycode.SandboxApprovalUnavailable,
			Data: map[string]any{"reason": "local-listen approval is not configured"},
		})
	}
	permission, prepareErr := e.Secrets.prepareSecretPermission(ctx, tool, args, tc)
	if prepareErr != nil {
		return nil, prepareErr
	}
	result, err := e.localListenGate.Await(ctx, tools.LocalListenAsk{
		SecretPermission: permission,
		SessionID:        tc.Identity.SessionID,
		ParentSessionID:  tc.Identity.ParentSessionID,
		ProjectID:        tc.Identity.ProjectID,
		ToolCallID:       tc.Identity.ToolCallID,
		ProjectDir:       tc.ActiveRootPath(),
		ToolName:         tool,
		Command:          commandsurface.PrimaryCommandLine(args, nil),
		Ports:            ports,
	})
	if err != nil {
		return nil, e.Approvals.rejectApprovalErr(ctx, tool, tc.Identity.Agent, args, err)
	}
	if result.Denied {
		return nil, e.Rejections.rejectBeforeInvoke(ctx, tool, tc.Identity.Agent, args,
			approvalRefusalReject(policycode.SandboxLocalListenDenied, result.DenialCause, result.ApprovalResolvedBy, result.UserGuidance))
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

// axisPortsCovered reports whether held ports reach every asked port.
// Empty held means any; an empty ask needs an unnarrowed hold.
func axisPortsCovered(held, asked []uint16) bool {
	if len(held) == 0 {
		return true
	}
	if len(asked) == 0 {
		return false
	}
	set := make(map[uint16]struct{}, len(held))
	for _, p := range held {
		set[p] = struct{}{}
	}
	for _, p := range asked {
		if _, ok := set[p]; !ok {
			return false
		}
	}
	return true
}
