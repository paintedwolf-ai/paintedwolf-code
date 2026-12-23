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

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/events"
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

// ApplyBatchTx persists every row in req, its durable event_outbox entries via
// the host's authoritative eventoutbox.Outbox, and its principal-bound
// command_invocations receipt in ONE SQLite transaction. If any row or outbox
// write fails, the entire batch rolls back.
func (s *SQLStore) ApplyBatchTx(ctx context.Context, req BatchApplyRequest) (BatchApplyResult, error) {
	if s == nil || s.database == nil {
		return BatchApplyResult{}, fmt.Errorf("findings store not configured")
	}
	if s.outbox == nil {
		return BatchApplyResult{}, fmt.Errorf("findings event outbox not configured")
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
	qtx := s.queries.WithTx(tx)

	// Idempotent replay bound to original request and principal across reopen.
	stored, err := qtx.GetFindingBatchReceipt(ctx, opID)
	if err == nil {
		if stored.InputDigest != digest {
			return BatchApplyResult{}, ErrReceiptConflict
		}
		var rows []BatchRowStatus
		if unmarshalErr := json.Unmarshal([]byte(stored.ResponseJson), &rows); unmarshalErr != nil {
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
		existingID, err := qtx.FindFindingID(ctx, db.FindFindingIDParams{
			SessionID: rootSession, Agent: agent, Summary: summary, Ref: ref, Body: row.Body,
		})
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

		seq, err := qtx.InsertFindingRow(ctx, db.InsertFindingRowParams{
			SessionID: rootSession, Agent: agent, Summary: summary, Ref: ref, Body: row.Body, CreatedAt: now,
		})
		if err != nil {
			return BatchApplyResult{}, fmt.Errorf("insert finding row %d: %w", row.Ordinal, err)
		}
		fid := FormatFindingID(rootSession, seq)
		key := events.PublishKey{
			Project:        strings.TrimSpace(req.ProjectID),
			Session:        rootSession,
			Facet:          "shared_findings",
			EventID:        "shared_findings:" + fid,
			EntityRevision: uint64(seq),
		}
		if err := s.outbox.EnqueueTx(ctx, tx, api.EventTopicFindings, key, api.FindingsEvent{Revision: uint64(seq)}); err != nil {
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
	if err := qtx.InsertFindingBatchReceipt(ctx, db.InsertFindingBatchReceiptParams{
		OperationID: opID, InputDigest: digest, ResponseJson: string(respJSON), CreatedAt: outboxNow,
	}); err != nil {
		return BatchApplyResult{}, fmt.Errorf("record finding receipt: %w", err)
	}

	if err := tx.Commit(); err != nil {
		return BatchApplyResult{}, fmt.Errorf("commit findings apply tx: %w", err)
	}
	s.outbox.Notify()
	return BatchApplyResult{Rows: statuses, Replayed: false}, nil
}
