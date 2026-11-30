package session

import (
	"context"

	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/isolation"
)

type preparedPathReviews []*hitl.PreparedApproval

func (reviews *preparedPathReviews) prepare(ctx context.Context, req sandboxAskRequest) (sandboxAskResolution, error) {
	key := "sandbox:" + req.AskFamily + ":" + req.Key
	declined, err := req.Checkpoints.ApprovalReviewSuppressed(ctx, req.InvokingSessionID, key)
	if err != nil {
		return sandboxAskResolution{}, err
	}
	if declined {
		return sandboxAskResolution{Answered: true, Denied: true, DenialCause: isolation.PathDenialPriorUserDeclined}, nil
	}
	card, err := req.BuildCard()
	if err == nil {
		*reviews = append(*reviews, &hitl.PreparedApproval{Request: req.checkpoint(card)})
	}
	return sandboxAskResolution{}, err
}
