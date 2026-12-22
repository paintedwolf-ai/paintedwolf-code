package findings

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/timelayout"
	"github.com/lycaon/lycaon/pkg/api"
)

// ErrReceiptConflict reports a retry with a receipt_id that was already
// committed for a different principal or payload.
var ErrReceiptConflict = errors.New("finding receipt conflict")

// BatchRowInput is one validated row in an atomic shared_findings commit.
type BatchRowInput struct {
	Ordinal int
	Summary string
	Body    string
	Ref     string
}

// BatchRowStatus is the durable result for one row in an atomic commit.
type BatchRowStatus struct {
	Ordinal   int    `json:"ordinal"`
	FindingID string `json:"finding_id"`
	Seq       int64  `json:"seq"`
	Status    string `json:"status"` // "appended" | "unchanged"
}

// BatchApplyRequest binds a commit batch to its receipt, principal, and rows.
type BatchApplyRequest struct {
	ReceiptID     string
	ProjectID     string
	RootSessionID string
	WorkerID      string
	Rows          []BatchRowInput
}

// BatchApplyResult reports the committed row statuses and whether the result
// came from a durable idempotent replay of ReceiptID.
type BatchApplyResult struct {
	Rows     []BatchRowStatus
	Replayed bool
}

// OutboxNotification is one durable finding delivery read from event_outbox.
type OutboxNotification struct {
	RowID     int64
	FindingID string `json:"finding_id"`
	SessionID string `json:"session_id"`
	ProjectID string `json:"project_id"`
	WorkerID  string `json:"worker_id"`
	Seq       int64  `json:"seq"`
	Summary   string `json:"summary"`
	Ref       string `json:"ref"`
	Source    string `json:"source"`
}

// BatchApplier atomically persists a batch of shared_findings rows, their
// durable receipt, and their durable outbox entries in one transaction.
type BatchApplier interface {
	ApplyBatchTx(ctx context.Context, req BatchApplyRequest) (BatchApplyResult, error)
}

// FormatFindingID returns the stable finding_id key for a session sequence.
func FormatFindingID(rootSession string, seq int64) string {
	return fmt.Sprintf("%s:%d", strings.TrimSpace(rootSession), seq)
}

func batchRequestDigest(req BatchApplyRequest) (string, error) {
	payload := struct {
		RootSessionID string          `json:"root_session_id"`
		WorkerID      string          `json:"worker_id"`
		Rows          []BatchRowInput `json:"rows"`
	}{
		RootSessionID: strings.TrimSpace(req.RootSessionID),
		WorkerID:      strings.TrimSpace(req.WorkerID),
		Rows:          req.Rows,
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:]), nil
}

// ApplyBatchTx persists every row in req, its durable event_outbox entries,
// and its principal-bound command_invocations receipt in ONE SQLite
// transaction. If any row or outbox write fails, the entire batch rolls back.
func (s *SQLStore) ApplyBatchTx(ctx context.Context, req BatchApplyRequest) (BatchApplyResult, error) {
	if s == nil || s.database == nil {
		return BatchApplyResult{}, fmt.Errorf("findings store not configured")
	}
	receiptID := strings.TrimSpace(req.ReceiptID)
	rootSession := strings.TrimSpace(req.RootSessionID)
	workerID := strings.TrimSpace(req.WorkerID)
	if receiptID == "" || rootSession == "" || workerID == "" {
		return BatchApplyResult{}, fmt.Errorf("finding batch requires receipt_id, root_session_id, and worker_id")
	}
	digest, err := batchRequestDigest(req)
	if err != nil {
		return BatchApplyResult{}, err
	}
	opID := "shared_findings:" + receiptID

	tx, err := s.database.BeginTx(ctx, nil)
	if err != nil {
		return BatchApplyResult{}, fmt.Errorf("begin findings apply tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	// Idempotent replay bound to original request and principal across reopen.
	var storedDigest, storedResp string
	err = tx.QueryRowContext(ctx,
		`SELECT input_digest, response_json FROM command_invocations WHERE operation_id = ?`, opID,
	).Scan(&storedDigest, &storedResp)
	if err == nil {
		if storedDigest != digest {
			return BatchApplyResult{}, ErrReceiptConflict
		}
		var rows []BatchRowStatus
		if unmarshalErr := json.Unmarshal([]byte(storedResp), &rows); unmarshalErr != nil {
			return BatchApplyResult{}, fmt.Errorf("decode finding receipt: %w", unmarshalErr)
		}
		return BatchApplyResult{Rows: rows, Replayed: true}, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return BatchApplyResult{}, fmt.Errorf("lookup finding receipt: %w", err)
	}

	now := timelayout.Format(time.Now().UTC())
	outboxNow := time.Now().UTC().Format(time.RFC3339Nano)
	statuses := make([]BatchRowStatus, 0, len(req.Rows))

	for _, row := range req.Rows {
		agent, summary, ref := normalizeFindingFields(workerID, row.Summary, row.Ref)
		if summary == "" || ref == "" {
			return BatchApplyResult{}, fmt.Errorf("finding row %d missing summary or ref", row.Ordinal)
		}
		var existingID int64
		err := tx.QueryRowContext(ctx,
			`SELECT id FROM findings WHERE session_id = ? AND agent = ? AND summary = ? AND ref = ? ORDER BY id ASC LIMIT 1`,
			rootSession, agent, summary, ref,
		).Scan(&existingID)
		if err == nil {
			statuses = append(statuses, BatchRowStatus{
				Ordinal:   row.Ordinal,
				FindingID: FormatFindingID(rootSession, existingID),
				Seq:       existingID,
				Status:    "unchanged",
			})
			continue
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return BatchApplyResult{}, fmt.Errorf("check existing finding row %d: %w", row.Ordinal, err)
		}

		var seq int64
		if err := tx.QueryRowContext(ctx,
			`INSERT INTO findings (session_id, agent, summary, ref, body, created_at) VALUES (?, ?, ?, ?, ?, ?) RETURNING id`,
			rootSession, agent, summary, ref, row.Body, now,
		).Scan(&seq); err != nil {
			return BatchApplyResult{}, fmt.Errorf("insert finding row %d: %w", row.Ordinal, err)
		}
		fid := FormatFindingID(rootSession, seq)
		notif := OutboxNotification{
			FindingID: fid,
			SessionID: rootSession,
			ProjectID: strings.TrimSpace(req.ProjectID),
			WorkerID:  agent,
			Seq:       seq,
			Summary:   summary,
			Ref:       ref,
			Source:    "shared_findings",
		}
		dataJSON, err := json.Marshal(notif)
		if err != nil {
			return BatchApplyResult{}, fmt.Errorf("marshal finding outbox row %d: %w", row.Ordinal, err)
		}
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO event_outbox (event_id, topic, project_id, session_id, facet, entity_revision, data_json, created_at)
			 VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
			"shared_findings:"+fid,
			string(api.EventTopicFindings),
			strings.TrimSpace(req.ProjectID),
			rootSession,
			"shared_findings",
			seq,
			string(dataJSON),
			outboxNow,
		); err != nil {
			return BatchApplyResult{}, fmt.Errorf("enqueue finding outbox row %d: %w", row.Ordinal, err)
		}
		statuses = append(statuses, BatchRowStatus{
			Ordinal:   row.Ordinal,
			FindingID: fid,
			Seq:       seq,
			Status:    "appended",
		})
	}

	respJSON, err := json.Marshal(statuses)
	if err != nil {
		return BatchApplyResult{}, fmt.Errorf("marshal finding receipt: %w", err)
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO command_invocations (operation_id, input_digest, response_json, created_at) VALUES (?, ?, ?, ?)`,
		opID, digest, string(respJSON), outboxNow,
	); err != nil {
		return BatchApplyResult{}, fmt.Errorf("record finding receipt: %w", err)
	}

	if err := tx.Commit(); err != nil {
		return BatchApplyResult{}, fmt.Errorf("commit findings apply tx: %w", err)
	}
	return BatchApplyResult{Rows: statuses, Replayed: false}, nil
}

// DrainFindingOutbox delivers every pending shared_findings event_outbox row
// in insertion order, deleting each row only after deliver acknowledges it.
func (s *SQLStore) DrainFindingOutbox(ctx context.Context, deliver func(context.Context, OutboxNotification) error) (int, error) {
	if s == nil || s.database == nil {
		return 0, fmt.Errorf("findings store not configured")
	}
	if deliver == nil {
		deliver = func(ctx context.Context, n OutboxNotification) error {
			NotifyAppendObservers(ctx, AppendEvent{SessionID: n.SessionID})
			return nil
		}
	}
	rows, err := s.database.QueryContext(ctx,
		`SELECT id, data_json FROM event_outbox WHERE topic = ? AND facet = 'shared_findings' ORDER BY id ASC`,
		string(api.EventTopicFindings),
	)
	if err != nil {
		return 0, fmt.Errorf("query finding outbox: %w", err)
	}
	var pending []OutboxNotification
	for rows.Next() {
		var rowID int64
		var raw string
		if err := rows.Scan(&rowID, &raw); err != nil {
			_ = rows.Close()
			return 0, err
		}
		var n OutboxNotification
		if err := json.Unmarshal([]byte(raw), &n); err != nil {
			_ = rows.Close()
			return 0, fmt.Errorf("decode finding outbox %d: %w", rowID, err)
		}
		n.RowID = rowID
		pending = append(pending, n)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return 0, err
	}
	_ = rows.Close()

	delivered := 0
	for _, n := range pending {
		if err := deliver(ctx, n); err != nil {
			_, _ = s.database.ExecContext(ctx,
				`UPDATE event_outbox SET attempts = attempts + 1, last_error = ? WHERE id = ?`,
				err.Error(), n.RowID,
			)
			return delivered, err
		}
		if _, err := s.database.ExecContext(ctx, `DELETE FROM event_outbox WHERE id = ?`, n.RowID); err != nil {
			return delivered, err
		}
		delivered++
	}
	return delivered, nil
}
