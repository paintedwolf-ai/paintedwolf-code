package session

import (
	"context"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/isolation"
	"github.com/lycaon/lycaon/internal/session/approvalstate"
)

type preparedPathReview struct {
	approval          *hitl.PreparedApproval
	gate              approvalstate.AskGate
	invokingSessionID string
	key               approvalstate.AskKey
	refusal           confine.SandboxRefusal
}

type preparedPathReviews []preparedPathReview

func (reviews preparedPathReviews) approvals() []*hitl.PreparedApproval {
	out := make([]*hitl.PreparedApproval, 0, len(reviews))
	for _, review := range reviews {
		out = append(out, review.approval)
	}
	return out
}

// openCard returns the open card that asks about the path already, or "".
func (r preparedPathReview) openCard(ctx context.Context, checkpoints hitl.CheckpointManager) string {
	if r.gate == nil || !r.key.SharesCard() {
		return ""
	}
	if begin, existing := beginSandboxAsk(ctx, r.gate, checkpoints, r.invokingSessionID, r.key, ""); begin == approvalstate.SandboxAskJoin {
		return existing
	}
	return ""
}

func (reviews *preparedPathReviews) prepare(ctx context.Context, req sandboxAskRequest) (sandboxAskResolution, error) {
	if !req.Key.Valid() {
		return sandboxAskResolution{}, approvalstate.ErrInvalidAskKey
	}
	key := req.Key.ReviewKey(req.AskFamily)
	declined, err := req.Checkpoints.ApprovalReviewSuppressed(ctx, req.InvokingSessionID, key)
	if err != nil {
		return sandboxAskResolution{}, err
	}
	if declined {
		return sandboxAskResolution{Answered: true, Denied: true, DenialCause: isolation.PathDenialPriorUserDeclined}, nil
	}
	card, err := req.BuildCard()
	if err == nil {
		*reviews = append(*reviews, preparedPathReview{
			approval:          &hitl.PreparedApproval{Request: req.checkpoint(card)},
			gate:              req.Gate,
			invokingSessionID: req.InvokingSessionID,
			key:               req.Key,
		})
	}
	return sandboxAskResolution{}, err
}
