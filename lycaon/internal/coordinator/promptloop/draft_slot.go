package promptloop

import (
	"context"
	"fmt"
	"strings"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/coordinator/guard"
	"github.com/lycaon/lycaon/pkg/api"
)

// streamsOnDraftRail identifies turns whose provisional row is a live draft
// while it streams: every turn outside a worker, whatever its tool profile.
func streamsOnDraftRail(sess *api.Session) bool {
	return sess != nil && !sess.IsWorkerChild()
}

// coordinatorDraftSlotEligible identifies turns that keep guard retries on one
// draft rail row.
func coordinatorDraftSlotEligible(sess *api.Session, profileID string) bool {
	return streamsOnDraftRail(sess) && guard.IsCoordinatorProfile(profileID)
}

// ensureCoordinatorDraftSlot keeps guard retries on one draft rail.
func (st *promptLoopTurnState) ensureCoordinatorDraftSlot() string {
	if st == nil {
		return ""
	}
	if st.draftSlotID == "" {
		st.draftSlotID = uuid.NewString()
		st.draftSlotAppended = false
		st.draftSlotOrd = 0
		st.draftSlotSeq = 0
	}
	return st.draftSlotID
}

// closeCoordinatorDraftSlot closes only the matching committed draft.
func (st *promptLoopTurnState) closeCoordinatorDraftSlot(messageID string) {
	if st == nil || st.draftSlotID == "" {
		return
	}
	if strings.TrimSpace(messageID) != st.draftSlotID {
		return
	}
	st.draftSlotID = ""
	st.draftSlotAppended = false
	st.draftSlotOrd = 0
	st.draftSlotSeq = 0
}

// releaseOvertakenDraft withdraws the open draft once the next reply reads a
// row stored after it. The reply would take the draft's place and so change
// places with that row. A row bound to the draft is read before it.
func (l *turnNudges) releaseOvertakenDraft(ctx context.Context, sessionID string, st *promptLoopTurnState, history []api.Message) error {
	if st == nil || !st.draftSlotAppended {
		return nil
	}
	for _, msg := range api.DropDerivedMidTurnNotes(history) {
		if msg.Ord > st.draftSlotOrd && msg.ID != st.draftSlotID && api.IsPromptHistoryMessage(msg) &&
			api.DraftRecoveryTarget(msg) != st.draftSlotID {
			return l.withdrawCoordinatorDraft(ctx, sessionID, st, "")
		}
	}
	return nil
}

func (st *promptLoopTurnState) usesCoordinatorDraftSlot(assistantMessageID string) bool {
	if st == nil || st.draftSlotID == "" {
		return false
	}
	return strings.TrimSpace(assistantMessageID) == st.draftSlotID
}

func (l *turnNudges) draftVersionCount(ctx context.Context, sessionID, slotID string) (int, error) {
	if l == nil || l.Projection.Deps.CountDraftVersions == nil {
		return 0, nil
	}
	sidecar, err := l.Projection.Deps.CountDraftVersions(ctx, sessionID, slotID)
	if err != nil {
		return 0, err
	}
	return sidecar + 1, nil
}

func (l *turnNudges) stampDraftVersionCount(ctx context.Context, sessionID string, msg *api.Message) error {
	if l == nil || msg == nil || msg.ID == "" {
		return nil
	}
	count, err := l.draftVersionCount(ctx, sessionID, msg.ID)
	if err != nil {
		return err
	}
	msg.DraftVersionCount = count
	return nil
}

func (l *turnNudges) maybeWithdrawCoordinatorDraft(
	ctx context.Context,
	sess *api.Session,
	sessionID string,
	st *promptLoopTurnState,
) error {
	content := ""
	if st != nil {
		content = st.lastAssistantContent
	}
	return l.withdrawCoordinatorDraft(ctx, sessionID, st, content)
}

func (l *turnNudges) withdrawCoordinatorDraft(
	ctx context.Context,

	sessionID string,
	st *promptLoopTurnState,
	content string,
) error {
	if l == nil || st == nil || st.draftSlotID == "" || !st.draftSlotAppended {
		return nil
	}
	if l.Projection.Deps.UpdateMessage == nil {
		return fmt.Errorf("update message not configured")
	}
	patch := newProvisionalAssistantMessage(api.Message{
		ID:          st.draftSlotID,
		Content:     strings.TrimSpace(content),
		DraftStatus: api.DraftStatusWithdrawn,
	})
	patch.Visibility = api.MessageVisibilityTranscript
	patch.Kind = api.MessageKindDraft
	if err := l.stampDraftVersionCount(ctx, sessionID, &patch); err != nil {
		return err
	}
	if err := l.Projection.Deps.UpdateMessage(ctx, sessionID, st.draftSlotID, patch); err != nil {
		return err
	}
	st.closeCoordinatorDraftSlot(st.draftSlotID)
	return nil
}
