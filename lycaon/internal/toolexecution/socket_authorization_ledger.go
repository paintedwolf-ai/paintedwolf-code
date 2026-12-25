package toolexecution

import (
	"context"
	"github.com/lycaon/lycaon/internal/tools"

	"github.com/lycaon/lycaon/internal/authzledger"
	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/hitl"
)

func (e *Capabilities) recordCapabilityRequested(ctx context.Context, tc tools.ToolContext, tool string, grants []confine.SocketGrant) {
	if e == nil || e.Approvals.authzRecorder == nil || len(grants) == 0 {
		return
	}
	sockets := make([]authzledger.CapabilitySocket, 0, len(grants))
	for _, g := range grants {
		sockets = append(sockets, authzledger.CapabilitySocket{
			ApprovedPath: g.ApprovedPath,
			ResolvedPath: g.ResolvedPath,
			Scope:        confine.SocketScopeCurrentAction.LedgerValue(),
		})
	}
	_ = e.Approvals.authzRecorder.AppendCapabilityRecord(ctx, authzledger.CapabilityRecord{
		SessionID: tc.Identity.SessionID,
		Action:    authzledger.ActionCapabilityRequested,
		Outcome:   authzledger.OutcomeAllowed,
		Tool:      tool,
		Sockets:   sockets,
	})
}

// recordComposedSocketDecisions records the person's decision on each socket a
// call's one card reviewed, as the socket's own card records it.
func (e *Capabilities) recordComposedSocketDecisions(ctx context.Context, tc tools.ToolContext, tool string, reviews []*hitl.PreparedApproval, allowed bool) {
	for _, review := range reviews {
		sock := hitl.PayloadAs[*hitl.SocketCapability](review.Request.Payload)
		if sock == nil {
			continue
		}
		for _, target := range sock.Targets {
			grant := confine.SocketGrant{ApprovedPath: target.ApprovedPath, ResolvedPath: target.ResolvedPath, Binding: target.Binding}
			e.recordCapabilityDecision(ctx, tc, tool, grant, allowed, authzledger.AuthorizationSourceHuman)
		}
	}
}

func (e *Capabilities) recordCapabilityDecision(ctx context.Context, tc tools.ToolContext, tool string, grant confine.SocketGrant, allowed bool, authSource string) {
	if e == nil || e.Approvals.authzRecorder == nil {
		return
	}
	action := authzledger.ActionCapabilityGranted
	outcome := authzledger.OutcomeAllowed
	if !allowed {
		action = authzledger.ActionCapabilityDenied
		outcome = authzledger.OutcomeDenied
	}
	resolvedBy := authzledger.ResolvedByHuman
	if authSource == authzledger.AuthorizationSourcePolicy || authSource == authzledger.AuthorizationSourceNeverAsk {
		resolvedBy = authzledger.ResolvedByPolicy
	}
	_ = e.Approvals.authzRecorder.AppendCapabilityRecord(ctx, authzledger.CapabilityRecord{
		SessionID:           tc.Identity.SessionID,
		Action:              action,
		Outcome:             outcome,
		ResolvedBy:          resolvedBy,
		Tool:                tool,
		AuthorizationSource: authSource,
		Sockets: []authzledger.CapabilitySocket{{
			ApprovedPath: grant.ApprovedPath,
			ResolvedPath: grant.ResolvedPath,
			Scope:        confine.SocketScopeCurrentAction.LedgerValue(),
		}},
	})
}

// EmitDirectIPLifecycle emits a typed unobserved lifecycle fact when a hook is wired.
