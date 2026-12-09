package toolexecution

import (
	"context"
	"errors"

	"github.com/lycaon/lycaon/internal/authzledger"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/session/approvalstate"
	"github.com/lycaon/lycaon/internal/toolapproval"
	"github.com/lycaon/lycaon/internal/tools"
)

func (e *Approvals) SetToolApprovalCoalesce(rt toolapproval.ToolApprovalCoalesce) {
	if e != nil {
		e.approvalCoalesce = rt
	}
}

// joinCoalescedCard joins the open card for this chat and grant key when one
// exists. An ask that names no chat session is refused before any card is
// minted. joined is false when the caller should mint its own card.
func (e *Approvals) joinCoalescedCard(ctx context.Context, in toolApprovalRaise, chat, grantKey, toolCallID string) (*hitl.CheckpointResponse, bool, error) {
	if e.approvalCoalesce == nil {
		return nil, false, nil
	}
	// A card that settled between Begin and the join answered only the
	// actions it held; the joiner drops the stale entry and reviews its own.
	for attempt := 0; attempt < 2; attempt++ {
		begin, existingID, err := e.approvalCoalesce.Begin(chat, grantKey)
		if err != nil {
			return nil, false, err
		}
		switch begin {
		case approvalstate.ToolApprovalCoalesceJoin:
			final, err := e.joinOpenCard(ctx, in, chat, grantKey, toolCallID, existingID)
			if !errors.Is(err, hitl.ErrCheckpointNotPending) {
				return final, true, err
			}
			e.approvalCoalesce.ClearPending(chat, grantKey)
			continue
		case approvalstate.ToolApprovalCoalesceMint:
		}
		break
	}
	return nil, false, nil
}

// joinOpenCard registers this call on the open card for its subject and waits
// for the answer; a card that already settled fails with ErrCheckpointNotPending.
func (e *Approvals) joinOpenCard(ctx context.Context, in toolApprovalRaise, chat, grantKey, toolCallID, checkpointID string) (*hitl.CheckpointResponse, error) {
	count := e.approvalCoalesce.NoteJoin(chat, grantKey, toolCallID)
	ids := e.approvalCoalesce.JoinedToolCallIDs(chat, grantKey)
	band, code := e.consequenceForToolApproval(in)
	if err := e.checkpointMgr.PatchPendingToolApprovalJoined(ctx, checkpointID, count, ids, string(band), string(code)); err != nil {
		return nil, err
	}
	e.recordAskSuppressed(ctx, in, authzledger.AskSuppressedCauseJoinedOpenCard)
	defer tools.HoldForApproval(in.Presence, checkpointID)()
	return hitl.WaitForCheckpoint(ctx, e.checkpointMgr, checkpointID)
}

func (e *Approvals) abortCoalescedMint(chat, grantKey string) {
	if e.approvalCoalesce != nil {
		e.approvalCoalesce.AbortMint(chat, grantKey)
	}
}

func (e *Approvals) registerCoalescedPending(chat, grantKey, checkpointID, toolCallID string) {
	if e.approvalCoalesce != nil {
		e.approvalCoalesce.RegisterPending(chat, grantKey, checkpointID, toolCallID)
	}
}
