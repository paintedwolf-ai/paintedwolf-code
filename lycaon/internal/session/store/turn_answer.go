package store

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/timelayout"
	"github.com/lycaon/lycaon/pkg/api"
)

// AnsweredTurn is a turn that its stored answer ended and whose closeout the
// last process did not reach.
type AnsweredTurn struct {
	SessionID, TurnID, AttemptID string
	// OutputID is the attempt's last model output, or empty.
	OutputID  string
	MessageID string
	// Tools names the attempt's calls in order.
	Tools []string
}

type finalizingCheckpoint struct {
	FinalOutputID string            `json:"final_output_id,omitempty"`
	Result        *finalizingResult `json:"result,omitempty"`
	CloseoutOpen  bool              `json:"closeout_open,omitempty"`
}

type finalizingResult struct {
	MessageID string `json:"message_id"`
}

// FinalizingCheckpoint is what a restart finishes a turn from.
func FinalizingCheckpoint(messageID, finalOutputID string) (string, error) {
	return encodeFinalizing(messageID, finalOutputID, false)
}

func encodeFinalizing(messageID, finalOutputID string, closeoutOpen bool) (string, error) {
	checkpoint := finalizingCheckpoint{FinalOutputID: strings.TrimSpace(finalOutputID), CloseoutOpen: closeoutOpen}
	if messageID = strings.TrimSpace(messageID); messageID != "" {
		checkpoint.Result = &finalizingResult{MessageID: messageID}
	}
	raw, err := json.Marshal(checkpoint)
	if err != nil {
		return "", fmt.Errorf("encode turn finalizing checkpoint: %w", err)
	}
	return string(raw), nil
}

// endTurnWithAnswerTx makes the running turn one that a restart completes with
// this answer instead of running its prompt again.
func endTurnWithAnswerTx(ctx context.Context, q *db.Queries, sessionID, messageID string) error {
	running, err := q.GetRunningTurnAttempt(ctx, sessionID)
	if db.IsNoRows(err) {
		return nil
	}
	if err != nil {
		return err
	}
	checkpoint, err := encodeFinalizing(messageID, running.OutputID, true)
	if err != nil {
		return err
	}
	return checkpointTurnTx(ctx, q, running.TurnID, running.AttemptID, TurnPhaseFinalizing, checkpoint, timelayout.Format(time.Now().UTC()))
}

// ListAnsweredTurns lists the turns a recovery completed from their stored answer
// that have no closeout, of one session or, without an id, of all.
func (t *sqlTurns) ListAnsweredTurns(ctx context.Context, sessionID string) ([]AnsweredTurn, error) {
	rows, err := t.core.queries.ListAnsweredTurns(ctx, strings.TrimSpace(sessionID))
	if err != nil {
		return nil, err
	}
	turns := make([]AnsweredTurn, 0, len(rows))
	for _, row := range rows {
		tools, err := t.core.queries.ListTurnAttemptTools(ctx, row.AttemptID)
		if err != nil {
			return nil, err
		}
		turns = append(turns, AnsweredTurn{
			SessionID: row.SessionID, TurnID: row.TurnID, AttemptID: row.AttemptID,
			OutputID: row.OutputID, MessageID: row.MessageID, Tools: tools,
		})
	}
	return turns, nil
}

// CloseAnsweredTurn records the closeout of a turn that its stored answer ended.
func (t *sqlTurns) CloseAnsweredTurn(ctx context.Context, turn AnsweredTurn, answer api.Message) error {
	tx, err := t.core.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if err := recordCloseoutTx(ctx, t.core.queries.WithTx(tx), closeoutIdentity{
		sessionID: turn.SessionID, turnID: turn.TurnID, attemptID: turn.AttemptID, outputID: turn.OutputID,
	}, answer); err != nil {
		return err
	}
	return tx.Commit()
}
