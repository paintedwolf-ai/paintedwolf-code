package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/events"
	"github.com/lycaon/lycaon/internal/messageview"
	"github.com/lycaon/lycaon/internal/search"
	"github.com/lycaon/lycaon/internal/timelayout"
	"github.com/lycaon/lycaon/internal/visual"
	"github.com/lycaon/lycaon/pkg/api"
)

// AppendMessages appends messages to a session.
func (s *sqlTranscript) AppendMessages(ctx context.Context, id string, msgs ...api.Message) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	core := s.core
	unlock := core.lockMutation(id)
	defer unlock()
	if _, err := getSessionSQL(ctx, core, id); err != nil {
		return err
	}
	tx, err := core.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if err := appendMessagesTx(ctx, core, tx, id, msgs...); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	core.outbox.Notify()
	return nil
}

// AppendWorkerNotice appends one staged worker notice and binds it to notice
// in the same transaction, rolling back with ErrWorkerNoticeObsolete if the
// result is no longer pending.
func (s *sqlTranscript) AppendWorkerNotice(ctx context.Context, id string, msg api.Message, notice api.WorkerResultRef) (api.Message, error) {
	if err := ctx.Err(); err != nil {
		return api.Message{}, err
	}
	core := s.core
	unlock := core.lockMutation(id)
	defer unlock()
	if _, err := getSessionSQL(ctx, core, id); err != nil {
		return api.Message{}, err
	}
	tx, err := core.db.BeginTx(ctx, nil)
	if err != nil {
		return api.Message{}, err
	}
	defer func() { _ = tx.Rollback() }()
	rows := []api.Message{msg}
	if err := appendMessagesTx(ctx, core, tx, id, rows...); err != nil {
		return api.Message{}, err
	}
	affected, err := core.queries.WithTx(tx).RecordWorkerResultNotice(ctx, db.RecordWorkerResultNoticeParams{
		MessageID: rows[0].ID, JobID: notice.JobID, ResultID: notice.ResultID, Attempt: int64(notice.Attempt),
	})
	if err != nil {
		return api.Message{}, err
	}
	if affected == 0 {
		return api.Message{}, ErrWorkerNoticeObsolete
	}
	if err := tx.Commit(); err != nil {
		return api.Message{}, err
	}
	core.outbox.Notify()
	return rows[0], nil
}

// AppendMessagesWith commits related state with the transcript rows.
func (s *sqlTranscript) AppendMessagesWith(ctx context.Context, id string, mutate func(*sql.Tx) ([]api.Message, error)) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if mutate == nil {
		return fmt.Errorf("message transaction mutation required")
	}
	core := s.core
	unlock := core.lockMutation(id)
	defer unlock()
	if _, err := getSessionSQL(ctx, core, id); err != nil {
		return err
	}
	tx, err := core.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	msgs, err := mutate(tx)
	if err != nil {
		return err
	}
	if err := appendMessagesTx(ctx, core, tx, id, msgs...); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	if core.outbox != nil {
		core.outbox.Notify()
	}
	return nil
}

// AppendMessagesTx appends transcript rows in the caller's transaction.
func (s *sqlTranscript) AppendMessagesTx(ctx context.Context, tx *sql.Tx, id string, msgs ...api.Message) error {
	return appendMessagesTx(ctx, s.core, tx, id, msgs...)
}

func appendMessagesTx(ctx context.Context, s *sqlCore, tx *sql.Tx, id string, msgs ...api.Message) error {
	if tx == nil {
		return fmt.Errorf("message append transaction required")
	}
	qtx := s.queries.WithTx(tx)
	projectID, err := qtx.GetSessionProjectID(ctx, id)
	if err != nil {
		return err
	}
	if err := rejectDuplicateAppendIDs(msgs); err != nil {
		return err
	}
	// Screen in place so inserted and published rows match.
	screenMessagesForStore(messageScreenContext(ctx, projectID, id), msgs)
	now := time.Now().UTC()
	batchOrigins := make(map[string]api.MessageOrigin)
	for i := range msgs {
		msg := &msgs[i]
		*msg = api.NormalizeMessageProvenance(*msg)
		stamped, err := applyCheckpointDecisionStampTx(ctx, tx, id, msg)
		if err != nil {
			return err
		}
		if err := requireWorkflowRunStamp(*msg); err != nil {
			return err
		}
		if msg.ID == "" {
			msg.ID = uuid.NewString()
		}
		if msg.Role == api.MessageRoleAssistant && msg.Origin != "" {
			batchOrigins[msg.ID] = msg.Origin
		}
		if msg.CreatedAt.IsZero() {
			msg.CreatedAt = now
		}
		seq, err := nextTranscriptSeq(ctx, qtx, id)
		if err != nil {
			return err
		}
		msg.Seq = seq
		ord, err := nextTranscriptOrd(ctx, qtx, id)
		if err != nil {
			return err
		}
		msg.Ord = ord
		if err := qtx.InsertSessionEntry(ctx, db.InsertSessionEntryParams{
			ID: msg.ID, SessionID: id, Ord: ord,
			CreatedAt: timelayout.Format(msg.CreatedAt),
		}); err != nil {
			if db.IsUniqueConstraint(err) {
				return duplicateMessageID(msg.ID)
			}
			return err
		}
		if err := insertMessage(ctx, qtx, id, *msg); err != nil {
			if db.IsUniqueConstraint(err) {
				return duplicateMessageID(msg.ID)
			}
			return err
		}
		if msg.ID == AgentEnabledMessageID(id) {
			if err := qtx.MarkRootSessionAgentNoticeDelivered(ctx, id); err != nil {
				return err
			}
		}
		for _, part := range msg.ContentParts {
			blobID := strings.TrimSpace(part.BlobID)
			if blobID == "" {
				continue
			}
			if err := qtx.InsertMessageAttachmentRef(ctx, db.InsertMessageAttachmentRefParams{
				MessageID: msg.ID, ProjectID: projectID, BlobID: blobID,
			}); err != nil {
				return err
			}
		}
		if err := writeMessageSpillRefs(ctx, qtx, projectID, *msg); err != nil {
			return err
		}
		if err := qtx.DeletePromptAttachmentAdmissions(ctx, msg.ID); err != nil {
			return err
		}
		if stamped {
			if err := deleteCheckpointDecisionStampTx(ctx, tx, id, *msg); err != nil {
				return err
			}
		}
		if err := search.SyncMessageWriteThrough(ctx, tx, projectID, id, *msg); err != nil {
			return err
		}
		if err := visual.WriteRefsTx(ctx, qtx, visual.MessageRefs(projectID, id, *msg)); err != nil {
			return err
		}
		observerMessage, err := observedRowWithOrigin(ctx, qtx, id, *msg, batchOrigins)
		if err != nil {
			return err
		}
		if err := s.outbox.EnqueueTx(ctx, tx, api.EventTopicMessage, events.PublishKey{Project: projectID, Session: id}, api.MessageEvent{
			SessionID: id, Op: api.MessageChangeAppend, Seq: observerMessage.Seq, Message: observerMessage,
		}); err != nil {
			return err
		}
	}
	at := timelayout.Format(time.Now().UTC())
	if appendsActivity(msgs) {
		return qtx.TouchSessionActivity(ctx, db.TouchSessionActivityParams{At: at, ID: id})
	}
	return qtx.TouchSessionUpdatedAt(ctx, db.TouchSessionUpdatedAtParams{UpdatedAt: at, ID: id})
}

// UpdateMessage replaces one message.
func (s *sqlTranscript) UpdateMessage(ctx context.Context, sessionID, messageID string, msg api.Message) (api.Message, error) {
	return updateMessageSQL(ctx, s.core, sessionID, messageID, msg, false, nil, nil)
}

// PromoteMessageIfCurrent promotes a message inside the immediate SQLite writer
// transaction only if sessions.worker_generation and session_progress still
// match guard; otherwise it rolls back and returns ErrStalePromotionVersion.
func (s *sqlTranscript) PromoteMessageIfCurrent(ctx context.Context, sessionID, messageID string, msg api.Message, guard PromotionVersionGuard) (api.Message, error) {
	return updateMessageSQL(ctx, s.core, sessionID, messageID, msg, false, nil, &guard)
}

// ReplaceScreenedMessage supersedes undelivered projections of this row before publishing the patch.
func (s *sqlTranscript) ReplaceScreenedMessage(ctx context.Context, sessionID, messageID string, msg api.Message) (api.Message, error) {
	return updateMessageSQL(ctx, s.core, sessionID, messageID, msg, true, nil, nil)
}

// ReplaceScreenedMessageIfCurrent reshapes a screened row only at its observed sequence.
// A zero message means a newer mutation won.
func (s *sqlTranscript) ReplaceScreenedMessageIfCurrent(ctx context.Context, sessionID, messageID string, msg api.Message) (api.Message, error) {
	return updateMessageSQL(ctx, s.core, sessionID, messageID, msg, true, &msg.Seq, nil)
}

func updateMessageSQL(ctx context.Context, s *sqlCore, sessionID, messageID string, msg api.Message, rescreen bool, expectedSeq *int64, promoGuard *PromotionVersionGuard) (api.Message, error) {
	if err := ctx.Err(); err != nil {
		return api.Message{}, err
	}
	unlock := s.lockMutation(sessionID)
	defer unlock()
	msg = api.NormalizeMessageProvenance(msg)
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return api.Message{}, err
	}
	defer func() { _ = tx.Rollback() }()
	qtx := s.queries.WithTx(tx)
	if promoGuard != nil {
		if err := verifyPromotionVersionsTx(ctx, qtx, sessionID, *promoGuard); err != nil {
			return api.Message{}, err
		}
	}
	projectID, err := qtx.GetSessionProjectID(ctx, sessionID)
	if err != nil {
		return api.Message{}, err
	}
	msg = screenMessageForStore(messageScreenContext(ctx, projectID, sessionID), msg)
	// Creation metadata is immutable.
	existing, err := qtx.GetMessageOrdAndTS(ctx, db.GetMessageOrdAndTSParams{
		SessionID: sessionID,
		ID:        messageID,
	})
	if expectedSeq != nil && errors.Is(err, sql.ErrNoRows) {
		return api.Message{}, nil
	}
	if err != nil {
		return api.Message{}, err
	}
	if expectedSeq != nil && existing.Seq != *expectedSeq {
		return api.Message{}, nil
	}
	msg.Ord = existing.Ord
	msg.WorkerID = db.StringFromNull(existing.WorkerJobID)
	msg.AuthorPersonID = db.StringFromNull(existing.AuthorPersonID)
	if preserved, parseErr := db.ParseTime(existing.Ts); parseErr == nil {
		msg.CreatedAt = preserved
	}
	carryCheckpointDecision(&msg, db.StringFromNull(existing.ToolResultJson))
	encoded, err := encodeMessageJSONFields(msg)
	if err != nil {
		return api.Message{}, err
	}
	seq, err := nextTranscriptSeq(ctx, qtx, sessionID)
	if err != nil {
		return api.Message{}, err
	}
	msg.Seq = seq
	n, err := qtx.UpdateMessage(ctx, db.UpdateMessageParams{
		Role:                    string(msg.Role),
		Content:                 msg.Content,
		Origin:                  string(msg.Origin),
		Authority:               string(msg.Authority),
		TrustTier:               string(msg.TrustTier),
		ContentPartsJson:        encoded.contentParts,
		HostSecretRedactionJson: encoded.hostSecretRedaction,
		Kind:                    string(msg.Kind),
		HostSignalID:            msg.HostSignalID,
		ToolCallsJson:           encoded.toolCalls,
		ToolResultJson:          encoded.toolResult,
		WorkerSummaryJson:       encoded.workerSummary,
		GroundingJson:           encoded.grounding,
		NavigationRefsJson:      encoded.navigationRefs,
		CompactedChunkJson:      encoded.compactedChunk,
		WorkflowFeedbackJson:    encoded.workflowFeedback,
		BlueprintJson:           encoded.blueprint,
		CompletionReportJson:    encoded.completionReport,
		ArtifactIdsJson:         encoded.artifactIDs,
		EvidenceHandlesJson:     encoded.evidenceHandles,
		CompactionCheckpoint:    int64(boolToInt(msg.CompactionCheckpoint)),
		Visibility:              messageVisibilityColumn(msg.Visibility),
		DraftVersionCount:       int64(msg.DraftVersionCount),
		DraftStatus:             string(msg.DraftStatus),
		Seq:                     seq,
		ReasoningJson:           encoded.reasoning,
		SessionID:               sessionID,
		ID:                      messageID,
	})
	if err != nil {
		return api.Message{}, err
	}
	if n == 0 {
		return api.Message{}, fmt.Errorf("%w: %s", ErrMessageNotFound, messageID)
	}
	msg.ID = messageID
	oldSpillRefs, err := replaceMessageSpillRefs(ctx, qtx, projectID, msg)
	if err != nil {
		return api.Message{}, err
	}
	if err := search.SyncMessageWriteThrough(ctx, tx, projectID, sessionID, msg); err != nil {
		return api.Message{}, err
	}
	if err := visual.ClearMessageRefsTx(ctx, qtx, messageID); err != nil {
		return api.Message{}, err
	}
	if err := visual.WriteRefsTx(ctx, qtx, visual.MessageRefs(projectID, sessionID, msg)); err != nil {
		return api.Message{}, err
	}
	if err := qtx.InvalidateMessageCompactionView(ctx, db.InvalidateMessageCompactionViewParams{
		SessionID: sessionID, MessageID: messageID,
	}); err != nil {
		return api.Message{}, err
	}
	observerMessage, err := observedRowWithOrigin(ctx, qtx, sessionID, msg, nil)
	if err != nil {
		return api.Message{}, err
	}
	if rescreen {
		// Preserve append/patch delivery order for clients still catching up.
		// Keep the sequence of each pending event and replace its rendered row.
		projected, err := json.Marshal(observerMessage)
		if err != nil {
			return api.Message{}, err
		}
		if err := qtx.RescreenPendingMessageEvents(ctx, db.RescreenPendingMessageEventsParams{
			MessageData: string(projected), Topic: string(api.EventTopicMessage), TargetSessionID: sessionID, MessageID: messageID,
		}); err != nil {
			return api.Message{}, err
		}
	}
	if err := s.outbox.EnqueueTx(ctx, tx, api.EventTopicMessage, events.PublishKey{Project: projectID, Session: sessionID}, api.MessageEvent{
		SessionID: sessionID, Op: api.MessageChangePatch, Seq: observerMessage.Seq, Message: observerMessage,
	}); err != nil {
		return api.Message{}, err
	}
	if err := tx.Commit(); err != nil {
		return api.Message{}, err
	}
	if rescreen {
		if database, ok := s.db.(*db.Store); ok {
			database.RequestWALTruncation()
		}
	}
	reclaimUnreferencedSpills(ctx, s, oldSpillRefs)
	s.outbox.Notify()
	return msg, nil
}

// observedRowWithOrigin is the row as observers read it back: the transcript
// projection of what was stored, carrying the owning assistant call's origin
// so an event and a read of the same row agree.
func observedRowWithOrigin(ctx context.Context, qtx *db.Queries, sessionID string, msg api.Message, batchOrigins map[string]api.MessageOrigin) (api.Message, error) {
	msg.Visibility = api.MessageVisibility(messageVisibilityColumn(msg.Visibility))
	var callOrigin api.MessageOrigin
	if msg.ToolResult != nil {
		if assistantID := strings.TrimSpace(msg.ToolResult.AssistantMessageID); assistantID != "" {
			if origin := batchOrigins[assistantID]; origin != "" {
				callOrigin = origin
			} else if qtx != nil {
				raw, err := qtx.GetMessageOrigin(ctx, db.GetMessageOriginParams{SessionID: sessionID, ID: assistantID})
				if err != nil && !errors.Is(err, sql.ErrNoRows) {
					return api.Message{}, err
				}
				if err == nil {
					callOrigin = api.MessageOrigin(strings.TrimSpace(raw))
				}
			}
		}
	}
	return messageview.TranscriptMessageWithCallOrigin(msg, callOrigin), nil
}

// verifyPromotionVersionsTx checks the durable worker parent generation and
// progress document version inside the same immediate SQLite write transaction
// that promotes the message to the transcript.
func verifyPromotionVersionsTx(ctx context.Context, qtx *db.Queries, sessionID string, guard PromotionVersionGuard) error {
	if guard.WorkerGeneration < 0 || guard.ProgressVersion < 0 {
		return fmt.Errorf("%w: invalid negative guard version (%d, %d)",
			ErrStalePromotionVersion, guard.WorkerGeneration, guard.ProgressVersion)
	}
	gen, err := qtx.GetWorkerParentGeneration(ctx, sessionID)
	if err != nil {
		return err
	}
	if gen != guard.WorkerGeneration {
		return fmt.Errorf("%w: worker generation %d != expected %d", ErrStalePromotionVersion, gen, guard.WorkerGeneration)
	}
	progressRoot := strings.TrimSpace(guard.ProgressRootID)
	if progressRoot == "" {
		progressRoot = sessionID
	}
	var currentProgressVersion int64
	header, err := qtx.GetSessionProgressHeader(ctx, progressRoot)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if err == nil {
		currentProgressVersion = header.DocumentVersion
	}
	if currentProgressVersion != guard.ProgressVersion {
		return fmt.Errorf("%w: progress version %d != expected %d", ErrStalePromotionVersion, currentProgressVersion, guard.ProgressVersion)
	}
	return nil
}
