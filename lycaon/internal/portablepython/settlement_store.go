package portablepython

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"

	"github.com/lycaon/lycaon/internal/pythondocuments"
	"github.com/lycaon/lycaon/internal/pythonruntime"
)

// SettlementDB is the session database, as far as settlements need it.
type SettlementDB interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
	BeginTx(ctx context.Context, opts *sql.TxOptions) (*sql.Tx, error)
}

type inflightSlot struct {
	ch   chan struct{}
	refs int
}

// SettlementStore keeps settlements and their file changes in the session
// database and lets one call at a time work on an execution. A nil store
// records nothing. Writes ignore cancellation: what a call already changed is
// recorded even when that call has been stopped.
type SettlementStore struct {
	db         SettlementDB
	mu         sync.Mutex
	inflight   map[string]*inflightSlot
	BeforeSave func(decision SettlementDecision) error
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

// claim takes an execution that no running call holds.
func (s *SettlementStore) claim(executionID string) (func(), bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.inflight[executionID] != nil {
		return nil, false
	}
	slot := &inflightSlot{ch: make(chan struct{}, 1), refs: 1}
	slot.ch <- struct{}{}
	s.inflight[executionID] = slot
	return func() { s.releaseSlot(executionID, slot) }, true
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

// Begin saves a settlement with the file changes it is about to make.
func (s *SettlementStore) Begin(ctx context.Context, decision SettlementDecision, changes []pythondocuments.StagedFileMutation) error {
	ctx = context.WithoutCancel(ctx)
	return s.save(ctx, decision, func(tx *sql.Tx) error {
		for i, change := range changes {
			content := change.Data
			change.Data = nil
			raw, err := json.Marshal(change)
			if err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx,
				`INSERT INTO python_settlement_steps (execution_id, position, change_json, content) VALUES (?, ?, ?, ?)`,
				decision.ExecutionID, i, string(raw), content); err != nil {
				return fmt.Errorf("insert file change %d: %w", i, err)
			}
		}
		return nil
	})
}

// Save replaces the decision of an execution. A decision that leaves no work
// also clears the content of the file changes that were not made.
func (s *SettlementStore) Save(ctx context.Context, decision SettlementDecision) error {
	ctx = context.WithoutCancel(ctx)
	return s.save(ctx, decision, func(tx *sql.Tx) error {
		if decision.unfinished() {
			return nil
		}
		_, err := tx.ExecContext(ctx,
			`UPDATE python_settlement_steps SET content = NULL WHERE execution_id = ? AND content IS NOT NULL`, decision.ExecutionID)
		return err
	})
}

func (s *SettlementStore) save(ctx context.Context, decision SettlementDecision, steps func(*sql.Tx) error) error {
	if s == nil {
		return nil
	}
	if s.BeforeSave != nil {
		if err := s.BeforeSave(decision); err != nil {
			return err
		}
	}
	stored := decision
	stored.Scope = stored.Scope.Normalized()
	sessionID := stored.Scope.SessionID
	stored.Scope.SessionID = ""
	if stored.FileReport != nil {
		// Load reads the changes that were made from their steps.
		report := *stored.FileReport
		report.Published = nil
		stored.FileReport = &report
	}
	raw, err := json.Marshal(stored)
	if err != nil {
		return err
	}
	fail := func(err error) error { return fmt.Errorf("save settlement %s: %w", decision.ExecutionID, err) }
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fail(err)
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO python_settlements (execution_id, session_id, outcome, decision_json) VALUES (?, ?, ?, ?)
		ON CONFLICT (execution_id) DO UPDATE SET outcome = excluded.outcome, decision_json = excluded.decision_json`,
		decision.ExecutionID, sessionID, string(decision.Decision), string(raw)); err != nil {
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

// Load reads the settlement of an execution, with the file changes it made.
func (s *SettlementStore) Load(ctx context.Context, executionID string) (*SettlementDecision, bool, error) {
	if s == nil || executionID == "" {
		return nil, false, nil
	}
	var sessionID, outcome, raw string
	err := s.db.QueryRowContext(ctx,
		`SELECT session_id, outcome, decision_json FROM python_settlements WHERE execution_id = ?`, executionID).Scan(&sessionID, &outcome, &raw)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("load settlement %s: %w", executionID, err)
	}
	var d SettlementDecision
	if err := json.Unmarshal([]byte(raw), &d); err != nil {
		return nil, false, fmt.Errorf("decode settlement %s: %w", executionID, err)
	}
	d.ExecutionID, d.Scope.SessionID, d.Decision = executionID, sessionID, DatabaseOutcome(outcome)
	published, err := s.published(ctx, executionID)
	if err != nil {
		return nil, false, err
	}
	if len(published) > 0 {
		if d.FileReport == nil {
			d.FileReport = &pythonruntime.SettlementReport{}
		}
		d.FileReport.Published = published
	}
	return &d, true, nil
}

func (s *SettlementStore) published(ctx context.Context, executionID string) ([]pythonruntime.PublishedChange, error) {
	return queryAll(ctx, s.db, func(rows *sql.Rows) (change pythonruntime.PublishedChange, err error) {
		var raw string
		if err := rows.Scan(&raw); err != nil {
			return change, err
		}
		err = json.Unmarshal([]byte(raw), &change)
		return change, err
	}, `SELECT published_json FROM python_settlement_steps
		WHERE execution_id = ? AND published_json IS NOT NULL ORDER BY position`, executionID)
}

// unfinished lists a session's settlements that still have work, oldest first.
func (s *SettlementStore) unfinished(ctx context.Context, sessionID string) ([]string, error) {
	if s == nil {
		return nil, nil
	}
	args := []any{strings.TrimSpace(sessionID)}
	for _, outcome := range unfinishedOutcomes {
		args = append(args, string(outcome))
	}
	return queryAll(ctx, s.db, func(rows *sql.Rows) (id string, err error) {
		err = rows.Scan(&id)
		return id, err
	}, `SELECT execution_id FROM python_settlements WHERE session_id = ? AND outcome IN (?, ?) ORDER BY rowid`, args...)
}

// Stop ends the unfinished settlements of sessions, so that nothing changes a
// file for them any more. A settlement that a call is working on finishes
// first. Changes already made stay in the file and database history.
func (s *SettlementStore) Stop(ctx context.Context, sessionIDs []string) error {
	for _, sessionID := range sessionIDs {
		ids, err := s.unfinished(ctx, sessionID)
		if err != nil {
			return err
		}
		for _, id := range ids {
			if err := s.stop(ctx, id); err != nil {
				return err
			}
		}
	}
	return nil
}

func (s *SettlementStore) stop(ctx context.Context, executionID string) error {
	release, err := s.Acquire(ctx, executionID)
	if err != nil {
		return err
	}
	defer release()
	dec, ok, err := s.Load(ctx, executionID)
	if err != nil || !ok || !dec.unfinished() {
		return err
	}
	dec.Decision, dec.Reason = DatabaseInterrupted, "interrupted"
	return s.Save(ctx, *dec)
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
