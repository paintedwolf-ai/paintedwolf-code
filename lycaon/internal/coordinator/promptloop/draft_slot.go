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
	return l.closeCoordinatorDraftSlot(ctx, sessionID, st, st.draftSlotID)
}

// retireToolFreeDraftRecovery marks draft-recovery nudges bound to draftID as
// withdrawn once that draft commits as a tool-free final response, keeping the
// rows in the store for audit while excluding them from subsequent prompts.
func (l *turnNudges) retireToolFreeDraftRecovery(
	ctx context.Context,
	sessionID string,
	history []api.Message,
	draftID string,
) ([]api.Message, error) {
	draftID = strings.TrimSpace(draftID)
	if l == nil || draftID == "" || len(history) == 0 {
		return history, nil
	}
	for _, msg := range history {
		if msg.ID == draftID && len(msg.ToolCalls) > 0 {
			return history, nil
		}
	}
	for i := range history {
		if api.DraftRecoveryTarget(history[i]) != draftID || history[i].DraftStatus == api.DraftStatusWithdrawn {
			continue
		}
		if err := l.withdrawHostRow(ctx, sessionID, &history[i]); err != nil {
			return nil, err
		}
	}
	return history, nil
}
