package portablepython

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sync"
	"sync/atomic"

	"github.com/lycaon/lycaon/internal/pythondocuments"
	"github.com/lycaon/lycaon/internal/pythonruntime"
)

// SettlementDB is the session database, as far as settlements need it.
type SettlementDB interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	BeginTx(ctx context.Context, opts *sql.TxOptions) (*sql.Tx, error)
}

type inflightSlot struct {
	ch   chan struct{}
	refs int
}

// SettlementStore keeps the changes that go through in the session database, and
// lets one call at a time work on an execution. A nil store records nothing.
// Writes ignore cancellation: what a call already changed is recorded even when
// that call has been stopped.
type SettlementStore struct {
	db       SettlementDB
	mu       sync.Mutex
	inflight map[string]*inflightSlot
	places   atomic.Pointer[SettlementPlaces]
}

// NewSettlementStore returns a store over the session database.
func NewSettlementStore(db SettlementDB) *SettlementStore {
	return &SettlementStore{db: db, inflight: make(map[string]*inflightSlot)}
}

// Acquire waits until no other call works on executionID. The engine's claim on
// its database keeps a second process away.
func (s *SettlementStore) Acquire(ctx context.Context, executionID string) (func(), error) {
	if s == nil || executionID == "" {
		return func() {}, nil
	}
	s.mu.Lock()
	slot, ok := s.inflight[executionID]
	if !ok {
		slot = &inflightSlot{ch: make(chan struct{}, 1)}
		s.inflight[executionID] = slot
	}
	slot.refs++
	s.mu.Unlock()

	select {
	case slot.ch <- struct{}{}:
		return func() { s.releaseSlot(executionID, slot) }, nil
	case <-ctx.Done():
		s.mu.Lock()
		slot.refs--
		if slot.refs == 0 {
			delete(s.inflight, executionID)
		}
		s.mu.Unlock()
		return nil, ctx.Err()
	}
}

func (s *SettlementStore) releaseSlot(executionID string, slot *inflightSlot) {
	<-slot.ch
	s.mu.Lock()
	defer s.mu.Unlock()
	slot.refs--
	if slot.refs == 0 {
		delete(s.inflight, executionID)
	}
}

// Decide records that a settlement goes through, with the file changes it is
// about to make.
func (s *SettlementStore) Decide(ctx context.Context, record SettlementRecord, changes []pythondocuments.StagedFileMutation) error {
	if s == nil {
		return nil
	}
	ctx = context.WithoutCancel(ctx)
	err := s.save(ctx, record, func(tx *sql.Tx) error {
		for i, change := range changes {
			content := change.Data
			change.Data = nil
			raw, err := json.Marshal(change)
			if err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx,
				`INSERT INTO python_settlement_steps (execution_id, position, change_json, content) VALUES (?, ?, ?, ?)`,
				record.ExecutionID, i, string(raw), content); err != nil {
				return fmt.Errorf("insert file change %d: %w", i, err)
			}
		}
		return nil
	})
	if err != nil {
		// A commit can be saved and still report a failure.
		_, saved, readErr := s.Load(ctx, record.ExecutionID)
		if readErr == nil && saved {
			return nil
		}
		if readErr != nil {
			return errors.Join(&pythondocuments.OperationOutcomeUnresolvedError{OperationID: record.ExecutionID}, err, readErr)
		}
	}
	return err
}

// Save replaces what a record says. A record that ends also ends the file
// changes that were not made.
func (s *SettlementStore) Save(ctx context.Context, record SettlementRecord) error {
	if s == nil {
		return nil
	}
	ctx = context.WithoutCancel(ctx)
	return s.save(ctx, record, func(tx *sql.Tx) error {
		if record.Outcome == DatabaseDecided {
			return nil
		}
		_, err := tx.ExecContext(ctx, `
			UPDATE python_settlement_steps SET finished = 1, content = NULL, failure_json = json_object('reason', ?)
			WHERE execution_id = ? AND finished = 0`, string(pythonruntime.FileChangeStopped), record.ExecutionID)
		return err
	})
}

func (s *SettlementStore) save(ctx context.Context, record SettlementRecord, steps func(*sql.Tx) error) error {
	stored := record
	stored.Scope = stored.Scope.Normalized()
	sessionID := stored.Scope.SessionID
	stored.Scope.SessionID = ""
	raw, err := json.Marshal(stored)
	if err != nil {
		return err
	}
	fail := func(err error) error { return fmt.Errorf("save settlement %s: %w", record.ExecutionID, err) }
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fail(err)
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO python_settlements (execution_id, session_id, tool_call_id, outcome, record_json) VALUES (?, ?, ?, ?, ?)
		ON CONFLICT (execution_id) DO UPDATE SET outcome = excluded.outcome, record_json = excluded.record_json`,
		record.ExecutionID, sessionID, record.Call.ToolCallID, string(record.Outcome), string(raw)); err != nil {
		return fail(err)
	}
	if err := steps(tx); err != nil {
		return fail(err)
	}
	if err := tx.Commit(); err != nil {
		return fail(err)
	}
	return nil
}

const recordColumns = `SELECT execution_id, session_id, outcome, record_json FROM python_settlements `

func scanRecord(rows *sql.Rows) (r SettlementRecord, err error) {
	var id, sessionID, outcome, raw string
	if err := rows.Scan(&id, &sessionID, &outcome, &raw); err != nil {
		return r, err
	}
	if err := json.Unmarshal([]byte(raw), &r); err != nil {
		return r, fmt.Errorf("decode settlement %s: %w", id, err)
	}
	r.ExecutionID, r.Scope.SessionID, r.Outcome = id, sessionID, DatabaseOutcome(outcome)
	return r, nil
}

// Load reads the record of an execution, with what became of its file changes.
func (s *SettlementStore) Load(ctx context.Context, executionID string) (*SettlementRecord, bool, error) {
	if s == nil || executionID == "" {
		return nil, false, nil
	}
	records, err := queryAll(ctx, s.db, scanRecord, recordColumns+`WHERE execution_id = ?`, executionID)
	if err != nil || len(records) == 0 {
		return nil, false, err
	}
	record := records[0]
	steps, err := s.steps(ctx, executionID)
	if err != nil {
		return nil, false, err
	}
	record.Files = reportSteps(steps)
	return &record, true, nil
}

// ForCall reads what became of the changes of one tool call. A command can run
// several programs.
func (s *SettlementStore) ForCall(ctx context.Context, sessionID, toolCallID string) ([]SettlementRecord, error) {
	if s == nil || toolCallID == "" {
		return nil, nil
	}
	records, err := queryAll(ctx, s.db, scanRecord, recordColumns+`WHERE session_id = ? AND tool_call_id = ? ORDER BY rowid`, sessionID, toolCallID)
	for i := range records {
		steps, stepsErr := s.steps(ctx, records[i].ExecutionID)
		if stepsErr != nil {
			return nil, stepsErr
		}
		records[i].Files = reportSteps(steps)
	}
	return records, err
}

type damagedSettlement struct {
	executionID string
	sessionID   string
	err         error
}

// decided lists the records that still have work, oldest first. A damaged
// record is logged and kept in damaged so healthy records in other chats still
// recover while databases of the damaged record's chat stay refused.
func (s *SettlementStore) decided(ctx context.Context) ([]SettlementRecord, []damagedSettlement, error) {
	if s == nil {
		return nil, nil, nil
	}
	rows, err := s.db.QueryContext(ctx, recordColumns+`WHERE outcome = 'decided' ORDER BY rowid`)
	if err != nil {
		return nil, nil, err
	}
	defer func() { _ = rows.Close() }()
	var records []SettlementRecord
	var damaged []damagedSettlement
	for rows.Next() {
		var id, sessionID, outcome, raw string
		if err := rows.Scan(&id, &sessionID, &outcome, &raw); err != nil {
			return nil, nil, err
		}
		var r SettlementRecord
		if err := json.Unmarshal([]byte(raw), &r); err != nil {
			decodeErr := fmt.Errorf("decode settlement %s: %w", id, err)
			slog.ErrorContext(ctx, "damaged Python settlement record", "execution_id", id, "session_id", sessionID, "error", decodeErr)
			damaged = append(damaged, damagedSettlement{executionID: id, sessionID: sessionID, err: decodeErr})
			continue
		}
		r.ExecutionID, r.Scope.SessionID, r.Outcome = id, sessionID, DatabaseOutcome(outcome)
		records = append(records, r)
	}
	if err := rows.Err(); err != nil {
		return nil, nil, err
	}
	return records, damaged, nil
}

// Stop ends the unfinished settlements of sessions, so that nothing changes a
// file for them any more. A settlement that a call is working on finishes
// first. Changes already made stay in the file and database history.
func (s *SettlementStore) Stop(ctx context.Context, sessionIDs []string) error {
	records, _, err := s.decided(ctx)
	if err != nil {
		return err
	}
	for _, record := range records {
		if !slices.Contains(sessionIDs, record.Scope.SessionID) {
			continue
		}
		if err := s.work(ctx, record.ExecutionID, func(record *SettlementRecord) error {
			for i := range record.Roots {
				if record.Roots[i].Outcome == DatabaseDecided {
					record.Roots[i].Outcome = DatabaseIncomplete
				}
			}
			record.Outcome = DatabaseIncomplete
			return s.Save(ctx, *record)
		}); err != nil {
			return err
		}
	}
	return nil
}

// work calls do with a record that still has work, once no other call works on
// it.
func (s *SettlementStore) work(ctx context.Context, executionID string, do func(*SettlementRecord) error) error {
	release, err := s.Acquire(ctx, executionID)
	if err != nil {
		return err
	}
	defer release()
	record, ok, err := s.Load(ctx, executionID)
	if err != nil || !ok || record.Outcome != DatabaseDecided {
		return err
	}
	return do(record)
}

func queryAll[T any](ctx context.Context, db SettlementDB, scan func(*sql.Rows) (T, error), query string, args ...any) ([]T, error) {
	rows, err := db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("read settlements: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []T
	for rows.Next() {
		v, err := scan(rows)
		if err != nil {
			return nil, fmt.Errorf("read settlements: %w", err)
		}
		out = append(out, v)
	}
	return out, rows.Err()
}
