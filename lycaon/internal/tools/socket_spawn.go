package tools

import (
	"context"
	"slices"

	"github.com/lycaon/lycaon/internal/capabilitygrants"
	"github.com/lycaon/lycaon/internal/capabilityrequest"
	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/pathgrant"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/socketref"
	"github.com/lycaon/lycaon/internal/toolrejection"
)

// FinalizeSocketGrantsForSpawn consumes validated current-call permits.
func FinalizeSocketGrantsForSpawn(ctx context.Context, tctx ToolContext) ([]confine.SocketGrant, *toolrejection.ToolReject) {
	rt := tctx.Socket.SocketCapabilityRuntime
	grants := tctx.Socket.SocketGrants
	if len(grants) == 0 {
		return nil, nil
	}
	overlayByPair := socketOverlays(tctx)
	out := make([]confine.SocketGrant, 0, len(grants))
	for _, g := range grants {
		g = capabilitygrants.NormalizeToolSocketGrant(g)
		if err := confine.RevalidateSocketGrant(g); err != nil {
			return nil, capabilityrequest.SocketResolveReject(err)
		}
		if err := socketref.RetainForInvocation(ctx, g.Binding); err != nil {
			return nil, capabilityrequest.SocketResolveReject(&confine.SocketResolveError{Code: confine.SocketResolveChanged, Path: g.ApprovedPath, Err: err})
		}
		if _, overlay := overlayByPair[capabilitygrants.SocketGrantPairKey(g)]; !overlay {
			if rt == nil {
				return nil, &toolrejection.ToolReject{Code: policycode.SandboxSocketPermitRequired, Data: map[string]any{
					"path":   g.ApprovedPath,
					"reason": "missing current-call socket permit",
				}}
			}
			ok, err := rt.ConsumePermit(tctx.PermitIdentity(), tctx.Socket.SocketActionDigest, g)
			if err != nil {
				return nil, &toolrejection.ToolReject{Code: policycode.SandboxSocketPermitRequired, Data: map[string]any{
					"path":   g.ApprovedPath,
					"reason": err.Error(),
				}}
			}
			if !ok {
				return nil, &toolrejection.ToolReject{Code: policycode.SandboxSocketPermitRequired, Data: map[string]any{
					"path":   g.ApprovedPath,
					"reason": "missing current-call socket permit",
				}}
			}
		}
		out = append(out, g)
	}
	return out, nil
}

// ClaimDeclaredSocket finalizes the reviewed authority for the socket a tool's
// declared socket argument names and records it as applied. The caller dials
// the returned grant's retained binding, never either pathname.
func ClaimDeclaredSocket(ctx context.Context, tctx ToolContext, raw string) (confine.SocketGrant, *toolrejection.ToolReject) {
	requested := SocketArgPath(tctx, raw)
	grant, found := reviewedSocketForPath(tctx.Socket.SocketGrants, requested)
	if !found {
		return confine.SocketGrant{}, &toolrejection.ToolReject{Code: policycode.SandboxSocketPermitRequired, Data: map[string]any{
			"path": requested, "reason": "no reviewed socket authority for this call",
		}}
	}
	if grant.Binding.Mode() != socketref.RetainedObject {
		return confine.SocketGrant{}, &toolrejection.ToolReject{Code: policycode.SandboxSocketPathChanged, Data: map[string]any{"path": requested, "state": "retained_reference_required"}}
	}
	finalized, reject := FinalizeSocketGrantsForSpawn(ctx, tctx)
	if reject != nil {
		return confine.SocketGrant{}, reject
	}
	// Permit consumption may change which socket an alias selects.
	selected, ok := reviewedSocketForPath(finalized, requested)
	if !ok || capabilitygrants.SocketGrantPairKey(selected) != capabilitygrants.SocketGrantPairKey(grant) {
		return confine.SocketGrant{}, capabilityrequest.SocketResolveReject(&confine.SocketResolveError{Code: confine.SocketResolveChanged, Path: requested})
	}
	if err := confine.RevalidateSocketGrant(selected); err != nil {
		return confine.SocketGrant{}, capabilityrequest.SocketResolveReject(err)
	}
	recordSocketCapabilityApplied(ctx, tctx, []confine.SocketGrant{selected})
	return selected, nil
}

func reviewedSocketForPath(grants []confine.SocketGrant, requested string) (confine.SocketGrant, bool) {
	resolved := fspath.CanonicalPath(requested)
	for _, raw := range grants {
		grant := capabilitygrants.NormalizeToolSocketGrant(raw)
		if grant.ApprovedPath == requested || (resolved != "" && grant.ResolvedPath == resolved) {
			return grant, true
		}
	}
	return confine.SocketGrant{}, false
}

// ConfineRequestForSpawn finalizes the gate-reviewed confinement.
func ConfineRequestForSpawn(ctx context.Context, tctx ToolContext, overlayWriteRoots []string) (confine.Request, *toolrejection.ToolReject) {
	// Admission freezes reusable grants; extra roots belong to host-managed outputs.
	roots := append(append([]string(nil), tctx.Files.GrantedWriteRoots...), overlayWriteRoots...)
	req := hitl.ActionConfineRequest(ActionConfineInputsForContext(tctx, UniqueRoots(roots)))
	if reject := ValidateAttachedRootsForAction(req.Roots); reject != nil {
		return confine.Request{}, reject
	}
	if reject := ValidateGrantedRootsForAction(req.GrantedWriteRoots, req.SessionScratchRoot); reject != nil {
		return confine.Request{}, reject
	}
	grants, reject := FinalizeSocketGrantsForSpawn(ctx, tctx)
	if reject != nil {
		return confine.Request{}, reject
	}
	req.SocketGrants = grants
	if tctx.Direct.DirectIPRequested {
		if reject := FinalizeDirectIPForSpawn(tctx); reject != nil {
			return confine.Request{}, reject
		}
	}
	// Host-managed output folders belong to the launch and were never asked about.
	for _, root := range overlayWriteRoots {
		tctx.Files.AnsweredPaths = append(slices.Clone(tctx.Files.AnsweredPaths), pathgrant.Path{Path: root, Access: pathgrant.AccessWrite, Tree: true})
	}
	if reject := finalizeExecutionCapability(tctx, req); reject != nil {
		return confine.Request{}, reject
	}
	recordSocketCapabilityApplied(ctx, tctx, grants)
	return req, nil
}
