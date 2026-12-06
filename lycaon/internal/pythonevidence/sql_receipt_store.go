package pythonevidence

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

// ReceiptDB is the minimal SQLite handle interface needed by SQLReceiptStore.
// Both *db.Store and *sql.DB implement it.
type ReceiptDB interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// SQLReceiptStore persists and loads PythonReceipt rows in the session SQLite store.
type SQLReceiptStore struct {
	db ReceiptDB
}

var (
	_ ReceiptStore  = (*SQLReceiptStore)(nil)
	_ ReceiptReader = (*SQLReceiptStore)(nil)
)

// NewSQLReceiptStore constructs a SQLReceiptStore backed by db.
func NewSQLReceiptStore(db ReceiptDB) *SQLReceiptStore {
	if db == nil {
		return nil
	}
	return &SQLReceiptStore{db: db}
}

// SavePythonReceipt writes one bounded, screened PythonReceipt row keyed by
// execution_id and session_id.
func (s *SQLReceiptStore) SavePythonReceipt(ctx context.Context, receipt PythonReceipt) error {
	if s == nil || s.db == nil {
		return errors.New("python receipt store is not configured")
	}
	if strings.TrimSpace(receipt.ExecutionID) == "" {
		return errors.New("python receipt requires execution_id")
	}
	if strings.TrimSpace(receipt.SessionID) == "" {
		return errors.New("python receipt requires session_id")
	}
	payload, revision, err := MarshalReceipt(receipt)
	if err != nil {
		return fmt.Errorf("marshal python receipt %s: %w", receipt.ExecutionID, err)
	}
	startedAt := receipt.StartedAt.UTC().Format(time.RFC3339Nano)
	completedAt := receipt.CompletedAt.UTC().Format(time.RFC3339Nano)
	_, err = s.db.ExecContext(ctx, `
		INSERT INTO python_receipts (
			execution_id, session_id, actor, view, checkout_id,
			payload_json, revision, started_at, completed_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
	`,
		receipt.ExecutionID,
		receipt.SessionID,
		receipt.Actor,
		receipt.View,
		receipt.CheckoutID,
		string(payload),
		revision,
		startedAt,
		completedAt,
	)
	if err != nil {
		return fmt.Errorf("insert python receipt %s: %w", receipt.ExecutionID, err)
	}
	return nil
}

// LoadPythonReceipt loads a stored PythonReceipt and its deterministic revision
// digest by execution_id.
func (s *SQLReceiptStore) LoadPythonReceipt(ctx context.Context, executionID string) (PythonReceipt, string, error) {
	if s == nil || s.db == nil {
		return PythonReceipt{}, "", ErrReceiptNotFound
	}
	var payloadJSON, revision string
	err := s.db.QueryRowContext(ctx, `
		SELECT payload_json, revision
		FROM python_receipts
		WHERE execution_id = ?
	`, executionID).Scan(&payloadJSON, &revision)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return PythonReceipt{}, "", ErrReceiptNotFound
		}
		return PythonReceipt{}, "", fmt.Errorf("load python receipt %s: %w", executionID, err)
	}
	var receipt PythonReceipt
	if err := json.Unmarshal([]byte(payloadJSON), &receipt); err != nil {
		return PythonReceipt{}, "", fmt.Errorf("decode python receipt %s: %w", executionID, err)
	}
	return receipt, revision, nil
}
