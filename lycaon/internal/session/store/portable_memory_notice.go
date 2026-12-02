package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/promptresult"
	"github.com/lycaon/lycaon/pkg/api"
)

// SettleMemoryInterruptedTurn records the provider failure and any confirmed tool
// receipt in one transaction. The transcript append publishes its ordinary outbox event.
func (t *sqlTurns) SettleMemoryInterruptedTurn(ctx context.Context, turnID, attemptID, failure string) error {
	lease, err := acquireTurnStorage(ctx)
	if err != nil {
		return err
	}
	defer lease.Release()
	if err := finishTurnSQL(ctx, t.core, turnID, attemptID, TurnStatusFailed, "", "", failure, true, nil); err != nil {
		return err
	}
	t.core.outbox.Notify()
	return nil
}

func appendPortableMemoryNotice(ctx context.Context, s *sqlCore, tx *sql.Tx, q *db.Queries, turnID, attemptID string) (string, error) {
	r, err := q.CompletedPortableFollowupReceipt(ctx, db.CompletedPortableFollowupReceiptParams{TurnID: turnID, AttemptID: db.NullString(attemptID)})
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	var result promptresult.Result
	if err := json.Unmarshal([]byte(r.ResultJson.String), &result); err != nil {
		return "", err
	}
	label := "The command ran."
	if r.ToolName == "python" {
		label = "The Python tool ran."
	}
	msg := api.Message{
		ID: uuid.NewString(), Role: api.MessageRoleAssistant, Origin: api.MessageOriginHost,
		Authority: api.ContentAuthorityNone, TrustTier: api.ContentTrustTierTrusted, Visibility: api.MessageVisibilityTranscript,
		Content: label + " There wasn’t enough available memory for the local model to finish its reply.",
	}
	if err := appendMessagesTx(ctx, s, tx, r.SessionID, msg); err != nil {
		return "", err
	}
	result.MessageID = msg.ID
	result.PortableReplacement.InvocationReceiptID = r.ReceiptID
	raw, err := json.Marshal(result)
	return string(raw), err
}
