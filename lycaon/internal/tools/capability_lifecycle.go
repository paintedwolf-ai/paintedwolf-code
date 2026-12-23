package tools

import (
	"context"

	"github.com/lycaon/lycaon/internal/authzledger"
	"github.com/lycaon/lycaon/internal/capabilitygrants"
	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/hitl"
)

func socketOverlays(tctx ToolContext) map[string]confine.SocketScope {
	var chat []confine.SocketGrant
	if rt := tctx.Socket.SocketCapabilityRuntime; rt != nil {
		chat = rt.AppliedGrants(tctx.ChatSessionID())
	}
	return capabilitygrants.SocketOverlays(chat, tctx.Socket.DurableSocketGrants)
}

func appliedSockets(tctx ToolContext, grants []confine.SocketGrant) []authzledger.CapabilitySocket {
	if len(grants) == 0 {
		return nil
	}
	overlays := socketOverlays(tctx)
	sockets := make([]authzledger.CapabilitySocket, 0, len(grants))
	for _, g := range grants {
		scope, ok := overlays[capabilitygrants.SocketGrantPairKey(g)]
		if !ok {
			scope = confine.SocketScopeCurrentAction
		}
		sockets = append(sockets, authzledger.CapabilitySocket{ApprovedPath: g.ApprovedPath, ResolvedPath: g.ResolvedPath, Scope: scope.LedgerValue()})
	}
	return sockets
}

func recordSocketCapabilityApplied(ctx context.Context, tctx ToolContext, grants []confine.SocketGrant) {
	if tctx.Local.AuthzRecorder == nil || len(grants) == 0 {
		return
	}
	_ = tctx.Local.AuthzRecorder.AppendCapabilityRecord(ctx, authzledger.CapabilityRecord{
		SessionID:            tctx.Identity.SessionID,
		Action:               authzledger.ActionCapabilityApplied,
		Outcome:              authzledger.OutcomeAllowed,
		ResolvedBy:           authzledger.ResolvedByHuman,
		Tool:                 "command",
		AuthorizationSource:  tctx.Socket.SocketAuthorizationSource,
		Sockets:              appliedSockets(tctx, grants),
		Direct:               tctx.Direct.DirectIPRequested,
		DeclaredDestinations: append([]string(nil), tctx.Direct.DirectIPDeclared...),
	})
}

func EmitDirectIPLifecycle(tctx ToolContext, phase DirectIPLifecyclePhase) {
	if tctx.Direct.DirectIPLifecycle == nil || !tctx.Direct.DirectIPRequested {
		return
	}
	tctx.Direct.DirectIPLifecycle(DirectIPLifecycleEvent{
		Phase:                phase,
		SessionID:            tctx.Identity.SessionID,
		ToolCallID:           tctx.Identity.ToolCallID,
		ActionDigest:         tctx.Direct.DirectIPActionDigest,
		Visibility:           hitl.DirectIPVisibilityUnobserved,
		DeclaredDestinations: append([]string(nil), tctx.Direct.DirectIPDeclared...),
		Background:           tctx.Direct.DirectIPBackground,
	})
}
