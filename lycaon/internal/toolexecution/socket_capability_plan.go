package toolexecution

import (
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/tools"
)

// socketPermitDelta is the current-call authority that releases a held socket_set.
func socketPermitDelta(
	action hitl.ProposedAction,
	actionDigest string,
	tc tools.ToolContext,
	targets []hitl.ApprovalSocketTarget,
) hitl.ApprovalAuthorityDelta {
	return hitl.SocketOnceGrantDelta(action.ChatSession(), hitl.EffectPermitIdentity{
		SessionID:   action.Scope.SessionID,
		ToolCallID:  tc.Identity.ToolCallID,
		ExecutionID: tc.PermitIdentity().ExecutionID,
	}, actionDigest, targets)
}

func socketOnceOption(permit hitl.ApprovalAuthorityDelta) hitl.ApprovalOption {
	return hitl.ApprovalOption{
		ID: "approve_socket_set_once", Kind: hitl.ApprovalOptionCurrentAction, Rung: hitl.ApprovalRungOnce,
		Title: hitl.TitleAllowOnce, Coverage: "only these local services for this action",
		ExpiresWhen: hitl.ExpiresAfterThisAction, ReaskWhen: "a later action requests these services",
		DecisionAction: "approve",
		Authority:      []hitl.ApprovalAuthorityDelta{permit},
	}
}

// socketCapabilityOptions is the execution card: once, then every axis and
// absorbed lease composed with the current-call permit that continues the hold.
func socketCapabilityOptions(
	permit hitl.ApprovalAuthorityDelta,
	axisOffers, absorbed []hitl.ApprovalGrantOffer,
) []hitl.ApprovalOption {
	options := []hitl.ApprovalOption{socketOnceOption(permit)}
	for _, offer := range axisOffers {
		options = append(options, hitl.ContinuingLeaseOption(offer, permit))
	}
	for _, offer := range absorbed {
		options = append(options, hitl.ContinuingLeaseOption(offer, permit))
	}
	return options
}

// directIPPermitDelta is the direct network access of the reviewed call alone.
func directIPPermitDelta(action hitl.ProposedAction, lease hitl.DirectIPLease, tc tools.ToolContext) hitl.ApprovalAuthorityDelta {
	return hitl.DirectIPOnceGrantDelta(hitl.EffectPermitIdentity{
		SessionID:   action.Scope.SessionID,
		ToolCallID:  tc.Identity.ToolCallID,
		ExecutionID: tc.PermitIdentity().ExecutionID,
	}, lease)
}
