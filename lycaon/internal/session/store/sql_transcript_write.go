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
	_, err := s.commitAppend(ctx, id, func(*sql.Tx) ([]api.Message, error) { return msgs, nil }, nil)
	return err
}

// AppendWorkerNotice appends one staged worker notice and binds it to notice
// in the same transaction, rolling back with ErrWorkerNoticeObsolete if the
// result is no longer pending.
func (s *sqlTranscript) AppendWorkerNotice(ctx context.Context, id string, msg api.Message, notice api.WorkerResultRef) (api.Message, error) {
	rows, err := s.commitAppend(
		ctx,
		id,
		func(*sql.Tx) ([]api.Message, error) { return []api.Message{msg}, nil },
		func(tx *sql.Tx, appended []api.Message) error {
			affected, err := s.core.queries.WithTx(tx).RecordWorkerResultNotice(ctx, db.RecordWorkerResultNoticeParams{
				MessageID: appended[0].ID, JobID: notice.JobID, ResultID: notice.ResultID, Attempt: int64(notice.Attempt),
			})
			if err != nil {
				return err
			}
			if affected == 0 {
				return ErrWorkerNoticeObsolete
			}
			return nil
		},
	)
	if err != nil {
		return api.Message{}, err
	}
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
	_, err := s.commitAppend(ctx, id, mutate, nil)
	return err
}

func (s *sqlTranscript) commitAppend(
	ctx context.Context,
	id string,
	prepare func(*sql.Tx) ([]api.Message, error),
	after func(*sql.Tx, []api.Message) error,
) ([]api.Message, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	core := s.core
	unlock := core.lockMutation(id)
	defer unlock()
	if _, err := getSessionSQL(ctx, core, id); err != nil {
		return nil, err
	}
	tx, err := core.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	msgs, err := prepare(tx)
	if err != nil {
		return nil, err
	}
	if err := appendMessagesTx(ctx, core, tx, id, msgs...); err != nil {
		return nil, err
	}
	if after != nil {
		if err := after(tx, msgs); err != nil {
			return nil, err
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	if core.outbox != nil {
		core.outbox.Notify()
	}
	return msgs, nil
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

// ChangeMessage changes one stored message and reports whether it was written.
func (s *sqlTranscript) ChangeMessage(ctx context.Context, sessionID, messageID string, change MessageChange) (api.Message, bool, error) {
	return changeMessageSQL(ctx, s.core, sessionID, messageID, change, false, nil)
}

// PromoteMessageIfCurrent promotes a message inside the immediate SQLite writer
// transaction only if sessions.worker_generation and session_progress still
// match guard; otherwise it rolls back and returns ErrStalePromotionVersion.
func (s *sqlTranscript) PromoteMessageIfCurrent(ctx context.Context, sessionID, messageID string, change MessageChange, guard PromotionVersionGuard) (api.Message, bool, error) {
	return changeMessageSQL(ctx, s.core, sessionID, messageID, change, false, &guard)
}

// RescreenMessage changes a message as ChangeMessage does and supersedes its
// undelivered projections before publishing the patch.
func (s *sqlTranscript) RescreenMessage(ctx context.Context, sessionID, messageID string, change MessageChange) (api.Message, bool, error) {
	return changeMessageSQL(ctx, s.core, sessionID, messageID, change, true, nil)
}

func changeMessageSQL(ctx context.Context, s *sqlCore, sessionID, messageID string, change MessageChange, rescreen bool, promoGuard *PromotionVersionGuard) (api.Message, bool, error) {
	if err := ctx.Err(); err != nil {
		return api.Message{}, false, err
	}
	unlock := s.lockMutation(sessionID)
	defer unlock()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return api.Message{}, false, err
	}
	defer func() { _ = tx.Rollback() }()
	qtx := s.queries.WithTx(tx)
	if promoGuard != nil {
		if err := verifyPromotionVersionsTx(ctx, qtx, sessionID, *promoGuard); err != nil {
			return api.Message{}, false, err
		}
	}
	msg, changed, oldSpillRefs, err := changeMessageTx(ctx, s, tx, sessionID, messageID, change, rescreen)
	if err != nil || !changed {
		return msg, false, err
	}
	if err := tx.Commit(); err != nil {
		return api.Message{}, false, err
	}
	if rescreen {
		if database, ok := s.db.(*db.Store); ok {
			database.RequestWALTruncation()
		}
	}
	reclaimUnreferencedSpills(ctx, s, oldSpillRefs)
	s.outbox.Notify()
	return msg, true, nil
}

// changeMessageTx changes one message in the caller's transaction and returns
// the spill references the change replaced.
func changeMessageTx(ctx context.Context, s *sqlCore, tx *sql.Tx, sessionID, messageID string, change MessageChange, rescreen bool) (api.Message, bool, []messageSpillRef, error) {
	qtx := s.queries.WithTx(tx)
	projectID, err := qtx.GetSessionProjectID(ctx, sessionID)
	if err != nil {
		return api.Message{}, false, nil, err
	}
	// The whole row is written back, and other transactions write single columns
	// of it, so the read must hold the write lock.
	stored, err := readMessageByIDTx(ctx, qtx, sessionID, messageID)
	if err != nil {
		return api.Message{}, false, nil, err
	}
	decision := checkpointDecision(stored)
	msg := stored
	changed, err := change(&msg)
	if err != nil {
		return api.Message{}, false, nil, err
	}
	if !changed {
		return stored, false, nil, nil
	}
	msg = screenMessageForStore(messageScreenContext(ctx, projectID, sessionID), api.NormalizeMessageProvenance(msg))
	// Creation metadata is immutable.
	msg.Ord = stored.Ord
	msg.WorkerID = stored.WorkerID
	msg.AuthorPersonID = stored.AuthorPersonID
	msg.CreatedAt = stored.CreatedAt
	carryCheckpointDecision(&msg, decision)
	encoded, err := encodeMessageJSONFields(msg)
	if err != nil {
		return api.Message{}, false, nil, err
	}
	seq, err := nextTranscriptSeq(ctx, qtx, sessionID)
	if err != nil {
		return api.Message{}, false, nil, err
	}
	msg.Seq = seq
	n, err := qtx.UpdateMessage(ctx, db.UpdateMessageParams{
		Role:                 string(msg.Role),
		Content:              msg.Content,
		Origin:               string(msg.Origin),
		Authority:            string(msg.Authority),
		TrustTier:            string(msg.TrustTier),
		Kind:                 string(msg.Kind),
		HostSignalID:         msg.HostSignalID,
		NavigationRefsJson:   encoded.NavigationRefsJson,
		CompactionCheckpoint: int64(boolToInt(msg.CompactionCheckpoint)),
		Visibility:           messageVisibilityColumn(msg.Visibility),
		DraftVersionCount:    int64(msg.DraftVersionCount),
		DraftStatus:          string(msg.DraftStatus),
		Seq:                  seq,
		SessionID:            sessionID,
		ID:                   messageID,
	})
	if err != nil {
		return api.Message{}, false, nil, err
	}
	if n == 0 {
		return api.Message{}, false, nil, fmt.Errorf("%w: %s", ErrMessageNotFound, messageID)
	}
	if err := updateMessageJSONColumns(ctx, tx, sessionID, messageID, encoded); err != nil {
		return api.Message{}, false, nil, err
	}
	msg.ID = messageID
	oldSpillRefs, err := replaceMessageSpillRefs(ctx, qtx, projectID, msg)
	if err != nil {
		return api.Message{}, false, nil, err
	}
	if err := search.SyncMessageWriteThrough(ctx, tx, projectID, sessionID, msg); err != nil {
		return api.Message{}, false, nil, err
	}
	if err := visual.ClearMessageRefsTx(ctx, qtx, messageID); err != nil {
		return api.Message{}, false, nil, err
	}
	if err := visual.WriteRefsTx(ctx, qtx, visual.MessageRefs(projectID, sessionID, msg)); err != nil {
		return api.Message{}, false, nil, err
	}
	if err := qtx.InvalidateMessageCompactionView(ctx, db.InvalidateMessageCompactionViewParams{
		SessionID: sessionID, MessageID: messageID,
	}); err != nil {
		return api.Message{}, false, nil, err
	}
	observerMessage, err := observedRowWithOrigin(ctx, qtx, sessionID, msg, nil)
	if err != nil {
		return api.Message{}, false, nil, err
	}
	if rescreen {
		// Preserve append/patch delivery order for clients still catching up.
		// Keep the sequence of each pending event and replace its rendered row.
		projected, err := json.Marshal(observerMessage)
		if err != nil {
			return api.Message{}, false, nil, err
		}
		if err := qtx.RescreenPendingMessageEvents(ctx, db.RescreenPendingMessageEventsParams{
			MessageData: string(projected), Topic: string(api.EventTopicMessage), TargetSessionID: sessionID, MessageID: messageID,
		}); err != nil {
			return api.Message{}, false, nil, err
		}
	}
	if err := s.outbox.EnqueueTx(ctx, tx, api.EventTopicMessage, events.PublishKey{Project: projectID, Session: sessionID}, api.MessageEvent{
		SessionID: sessionID, Op: api.MessageChangePatch, Seq: observerMessage.Seq, Message: observerMessage,
	}); err != nil {
		return api.Message{}, false, nil, err
	}
	return msg, true, oldSpillRefs, nil
}

// RelocateBlueprintCardsTx points a chat's cards for the plan at from to to, in
// the caller's transaction, and returns the changed cards.
func (s *sqlTranscript) RelocateBlueprintCardsTx(ctx context.Context, tx *sql.Tx, sessionID, from, to string) ([]api.Message, error) {
	ids, err := s.core.queries.WithTx(tx).ListSessionMessagesForBlueprint(ctx, db.ListSessionMessagesForBlueprintParams{
		SessionID: sessionID, Path: from,
	})
	if err != nil {
		return nil, err
	}
	cards := make([]api.Message, 0, len(ids))
	for _, id := range ids {
		// A path holds no spilled content, so the change releases none.
		card, _, _, err := changeMessageTx(ctx, s.core, tx, sessionID, id, func(msg *api.Message) (bool, error) {
			meta := *msg.Blueprint
			meta.BlueprintPath = to
			msg.Blueprint = &meta
			return true, nil
		}, false)
		if err != nil {
			return nil, err
		}
		cards = append(cards, card)
	}
	return cards, nil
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
