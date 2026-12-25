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
	"github.com/lycaon/lycaon/pkg/api"
)

// GetMessages returns message history for a session.
func (s *sqlTranscript) GetMessages(ctx context.Context, id string) ([]api.Message, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if _, err := getSessionSQL(ctx, s.core, id); err != nil {
		return nil, err
	}
	return ReadMessages(ctx, s.core.queries, id)
}

// GetWorkerJobMessages reads one worker run's rows.
func (s *sqlTranscript) GetWorkerJobMessages(ctx context.Context, sessionID, workerJobID string) ([]api.Message, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	workerJobID = strings.TrimSpace(workerJobID)
	if workerJobID == "" {
		return nil, fmt.Errorf("worker job id required")
	}
	if _, err := getSessionSQL(ctx, s.core, sessionID); err != nil {
		return nil, err
	}
	rows, err := s.core.queries.ListWorkerJobMessages(ctx, db.ListWorkerJobMessagesParams{
		SessionID:   sessionID,
		WorkerJobID: db.NullString(workerJobID),
	})
	if err != nil {
		return nil, err
	}
	out := make([]api.Message, 0, len(rows))
	for _, row := range rows {
		message, mapErr := messageFromRow(db.ListSessionMessagesRow(row))
		if mapErr != nil {
			return nil, mapErr
		}
		out = append(out, message)
	}
	return out, nil
}

// GetMessage reads one transcript projection.
// ToolResultMessageID names the stored result row of a tool call, or
// ErrMessageNotFound while the call's result is not stored.
func (s *sqlTranscript) ToolResultMessageID(ctx context.Context, sessionID, toolCallID string) (string, error) {
	id, err := s.core.queries.GetToolResultMessageID(ctx, db.GetToolResultMessageIDParams{
		SessionID: sessionID, ToolCallID: db.NullString(toolCallID),
	})
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrMessageNotFound
	}
	return id, err
}

// MessageOrigins returns the stored origin for each matching message ID in sessionID.
func (s *sqlTranscript) MessageOrigins(ctx context.Context, sessionID string, ids []string) (map[string]api.MessageOrigin, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	rows, err := s.core.queries.ListMessageOriginsByIDs(ctx, db.ListMessageOriginsByIDsParams{
		SessionID: sessionID,
		Ids:       ids,
	})
	if err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		return nil, nil
	}
	out := make(map[string]api.MessageOrigin, len(rows))
	for _, row := range rows {
		if origin := api.MessageOrigin(strings.TrimSpace(row.Origin)); origin != "" {
			out[row.ID] = origin
		}
	}
	return out, nil
}

func (s *sqlTranscript) GetMessage(ctx context.Context, sessionID, messageID string) (api.Message, error) {
	if err := ctx.Err(); err != nil {
		return api.Message{}, err
	}
	tx, err := s.core.db.BeginReadTx(ctx)
	if err != nil {
		return api.Message{}, err
	}
	defer func() { _ = tx.Rollback() }()
	qtx := s.core.queries.WithTx(tx)
	position, err := qtx.GetMessageOrdAndTS(ctx, db.GetMessageOrdAndTSParams{
		SessionID: sessionID, ID: messageID,
	})
	if errors.Is(err, sql.ErrNoRows) {
		return api.Message{}, ErrMessageNotFound
	}
	if err != nil {
		return api.Message{}, err
	}
	rows, err := qtx.ListSessionMessagesAfterOrd(ctx, db.ListSessionMessagesAfterOrdParams{
		SessionID: sessionID, Ord: position.Ord - 1, Limit: 1,
	})
	if err != nil {
		return api.Message{}, err
	}
	if len(rows) != 1 || rows[0].ID != messageID {
		return api.Message{}, ErrMessageNotFound
	}
	message, err := messageFromRow(db.ListSessionMessagesRow(rows[0]))
	if err != nil {
		return api.Message{}, err
	}
	return message, tx.Commit()
}

// GetTranscriptPage reads a consistent transcript window and watermark.
func (s *sqlTranscript) GetTranscriptPage(ctx context.Context, id string, q api.TranscriptPageQuery) (api.SessionTranscriptPage, error) {
	return getTranscriptPageSQL(ctx, s.core, id, q)
}

func getTranscriptPageSQL(ctx context.Context, s *sqlCore, id string, q api.TranscriptPageQuery) (api.SessionTranscriptPage, error) {
	if err := ctx.Err(); err != nil {
		return api.SessionTranscriptPage{}, err
	}
	if _, err := s.queries.GetSessionTranscriptSeq(ctx, id); err != nil {
		if db.IsNoRows(err) {
			return api.SessionTranscriptPage{}, ErrSessionNotFound
		}
		return api.SessionTranscriptPage{}, err
	}
	tx, err := s.db.BeginReadTx(ctx)
	if err != nil {
		return api.SessionTranscriptPage{}, err
	}
	defer func() { _ = tx.Rollback() }()
	qtx := s.queries.WithTx(tx)
	page := api.SessionTranscriptPage{TurnClocks: map[string]api.TurnClock{}, TurnLoads: map[string][]api.TurnLoad{}}
	page.Watermark, err = qtx.GetSessionTranscriptSeq(ctx, id)
	if err != nil {
		return api.SessionTranscriptPage{}, err
	}
	if strings.TrimSpace(q.WorkerID) != "" {
		var bounds db.GetWorkerJobMessageOrdBoundsRow
		page.Messages, bounds, err = loadWorkerTranscriptPage(ctx, qtx, id, q)
		if err != nil {
			return api.SessionTranscriptPage{}, err
		}
		hasBefore, hasAfter := workerWindowHasMore(bounds.MinOrd, bounds.MaxOrd, page.Messages, q)
		page.OrdBounds = transcriptOrdBounds(bounds.MinOrd, bounds.MaxOrd)
		if err := SetTranscriptPageCursors(id, &page, hasBefore, hasAfter, q); err != nil {
			return api.SessionTranscriptPage{}, err
		}
		return page, tx.Commit()
	}
	page.Messages, err = loadSessionTranscriptMessages(ctx, qtx, id, q)
	if err != nil {
		return api.SessionTranscriptPage{}, err
	}
	if n := len(page.Messages); n > 0 {
		clocks, err := listTurnClocksForPage(ctx, qtx, id, page.Messages[0].Ord, page.Messages[n-1].Ord)
		if err != nil {
			return api.SessionTranscriptPage{}, err
		}
		for _, clock := range clocks {
			page.TurnClocks[clock.OpeningMessageID] = clock.Wire()
		}
	}
	hasBefore, hasAfter, err := sqlWindowHasMore(ctx, qtx, id, page.Messages, q)
	if err != nil {
		return api.SessionTranscriptPage{}, err
	}
	bounds, err := qtx.GetSessionMessageOrdBounds(ctx, id)
	if err != nil {
		return api.SessionTranscriptPage{}, err
	}
	page.OrdBounds = transcriptOrdBounds(bounds.MinOrd, bounds.MaxOrd)
	if err := SetTranscriptPageCursors(id, &page, hasBefore, hasAfter, q); err != nil {
		return api.SessionTranscriptPage{}, err
	}
	return page, tx.Commit()
}

func loadSessionTranscriptMessages(
	ctx context.Context,
	qtx *db.Queries,
	id string,
	q api.TranscriptPageQuery,
) ([]api.Message, error) {
	limit := int64(q.EffectiveLimit())
	var listRows []db.ListSessionMessagesRow
	switch {
	case q.Before != nil:
		rows, err := qtx.ListSessionMessagesBeforeOrd(ctx, db.ListSessionMessagesBeforeOrdParams{
			SessionID: id, Ord: *q.Before, Limit: limit,
		})
		if err != nil {
			return nil, err
		}
		listRows = make([]db.ListSessionMessagesRow, len(rows))
		for i, r := range rows {
			listRows[i] = db.ListSessionMessagesRow(r)
		}
	case q.After != nil:
		rows, err := qtx.ListSessionMessagesAfterOrd(ctx, db.ListSessionMessagesAfterOrdParams{
			SessionID: id, Ord: *q.After, Limit: limit,
		})
		if err != nil {
			return nil, err
		}
		listRows = make([]db.ListSessionMessagesRow, len(rows))
		for i, r := range rows {
			listRows[i] = db.ListSessionMessagesRow(r)
		}
	default:
		rows, err := qtx.ListSessionMessagesTail(ctx, db.ListSessionMessagesTailParams{
			SessionID: id, Limit: limit,
		})
		if err != nil {
			return nil, err
		}
		listRows = make([]db.ListSessionMessagesRow, len(rows))
		for i, r := range rows {
			listRows[i] = db.ListSessionMessagesRow(r)
		}
	}
	messages := make([]api.Message, 0, len(listRows))
	for _, r := range listRows {
		msg, err := messageFromRow(r)
		if err != nil {
			return nil, err
		}
		messages = append(messages, msg)
	}
	if q.After == nil {
		reverseMessages(messages)
	}
	return messages, nil
}

// ReadMessages decodes stored transcript rows without projections or repair.
func ReadMessages(ctx context.Context, q *db.Queries, sessionID string) ([]api.Message, error) {
	rows, err := q.ListSessionMessages(ctx, sessionID)
	if err != nil {
		return nil, err
	}
	out := make([]api.Message, 0, len(rows))
	for _, r := range rows {
		msg, err := messageFromRow(r)
		if err != nil {
			return nil, err
		}
		out = append(out, msg)
	}
	return out, nil
}

// LastAssistantMessageContent returns the newest transcript-visible assistant
// message body, or "" when there is none.
func (s *sqlTranscript) LastAssistantMessageContent(ctx context.Context, sessionID string) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	content, err := s.core.queries.LastAssistantMessageContent(ctx, sessionID)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return content, err
}

// LastTurnMessageContent returns the newest transcript-visible user or
// assistant message body, or "" when there is none.
func (s *sqlTranscript) LastTurnMessageContent(ctx context.Context, sessionID string) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	content, err := s.core.queries.LastTurnMessageContent(ctx, sessionID)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return content, err
}

// DecisionMessageID names the message that takes a checkpoint's decision to
// the model. The decision is delivered while the chat holds that message.
func DecisionMessageID(checkpointID string) string {
	return uuid.NewSHA1(uuid.NameSpaceOID, []byte("late-decision:"+checkpointID)).String()
}

// WaitingDecision is a decision that no message has taken to the model.
type WaitingDecision struct {
	Decision  api.CheckpointDecisionMeta
	DecidedAt time.Time
}

// UndeliveredDecisions returns, oldest first, the decisions made after their
// call's result was recorded that no message has taken to the model. A rewind
// that removes the call leaves nothing to deliver.
func (s *sqlTranscript) UndeliveredDecisions(ctx context.Context, sessionID string) ([]WaitingDecision, error) {
	rows, err := s.core.queries.ListLateCheckpointDecisions(ctx, sessionID)
	if err != nil {
		return nil, err
	}
	var waiting []WaitingDecision
	for _, row := range rows {
		if _, err := s.GetMessage(ctx, sessionID, DecisionMessageID(row.CheckpointID)); err == nil {
			continue
		} else if !errors.Is(err, ErrMessageNotFound) {
			return nil, err
		}
		held, err := s.HoldsToolCall(ctx, sessionID, row.ToolCallID)
		if err != nil {
			return nil, err
		}
		if !held {
			continue
		}
		decisions, err := decodeDecisions([]string{row.DecisionJson})
		if err != nil {
			return nil, err
		}
		decidedAt, err := db.ParseTime(row.CreatedAt)
		if err != nil {
			return nil, fmt.Errorf("read decision time: %w", err)
		}
		waiting = append(waiting, WaitingDecision{Decision: decisions[0], DecidedAt: decidedAt})
	}
	return waiting, nil
}

// HoldsToolCall reports whether the chat still stores a tool call or its
// result. A row that a summary covers is still stored.
func (s *sqlTranscript) HoldsToolCall(ctx context.Context, sessionID, toolCallID string) (bool, error) {
	held, err := s.core.queries.SessionHoldsToolCall(ctx, db.SessionHoldsToolCallParams{
		SessionID: sessionID, ToolCallID: db.NullString(toolCallID),
	})
	return held != 0, err
}

func decodeDecisions(rows []string) ([]api.CheckpointDecisionMeta, error) {
	decisions := make([]api.CheckpointDecisionMeta, len(rows))
	for i, row := range rows {
		if err := json.Unmarshal([]byte(row), &decisions[i]); err != nil {
			return nil, fmt.Errorf("decode checkpoint decision: %w", err)
		}
	}
	return decisions, nil
}
