package watch

import (
	"context"
	"database/sql"
	_ "embed"
	"errors"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/observability/watchdiag"
)

//go:embed stopped_session_runs.sql
var stoppedSessionRunsSQL string

// ErrSessionStopped reports an operation fenced by an active or durable session stop.
var ErrSessionStopped = errors.New("session is stopped")

// StopSummary describes the watch cleanup performed across a stopped session tree.
type StopSummary struct {
	CanceledCount   int
	CanceledHandles []string
}

// StopStep is work of another store that belongs to the transaction of a stop.
type StopStep func(ctx context.Context, tx *sql.Tx, sessionIDs []string) error

// FenceSessions writes a durable stop fence across sessionIDs and runs steps in
// the same transaction.
func (s *Store) FenceSessions(ctx context.Context, sessionIDs []string, steps ...StopStep) error {
	if !s.Configured() {
		return nil
	}
	ids := cleanSessionIDs(sessionIDs)
	if len(ids) == 0 {
		return nil
	}
	nowStr := s.clock.Now().UTC().Format(time.RFC3339Nano)
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	if err := fenceSessionsTx(ctx, tx, ids, nowStr); err != nil {
		return err
	}
	for _, step := range steps {
		if err := step(ctx, tx, ids); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	if s.diagnostics.Enabled() {
		clk := diagClockDomain(s.clock)
		stoppedAt := s.clock.Now().UTC()
		for _, id := range ids {
			s.diagnostics.Submit(watchdiag.Observation{
				SessionID:   id,
				ClockDomain: clk,
				StopFence: &watchdiag.StopFenceFact{
					SessionID:   id,
					StoppedAt:   stoppedAt,
					ClockDomain: clk,
					OwningSource: watchdiag.OwningSource{
						Component:   "watch_stop_fence",
						Phase:       "stop_fence_commit",
						ClockDomain: clk,
					},
				},
			})
		}
	}
	for _, id := range ids {
		s.heap.Remove(KindWakeRetry, id)
	}
	return nil
}

func fenceSessionsTx(ctx context.Context, tx *sql.Tx, ids []string, now string) error {
	for _, id := range ids {
		if err := releaseSessionUncommittedDeliveriesTx(ctx, tx, id); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO watch_session_state
			(session_id, next_seq, stop_fence_seq, stopped_at, wake_retry_due_at, queued_wake_batch_id)
			VALUES (?, 1, 1, ?, NULL, NULL)
			ON CONFLICT(session_id) DO UPDATE SET
				stop_fence_seq = watch_session_state.stop_fence_seq + 1,
				stopped_at = excluded.stopped_at,
				wake_retry_due_at = NULL`,
			id, now); err != nil {
			return err
		}
	}
	return nil
}

// ReconcileStoppedSessions cancels live watches and uncommitted reservations in stopped sessions.
func (s *Store) ReconcileStoppedSessions(ctx context.Context, sessionIDs ...string) (StopSummary, error) {
	if !s.Configured() {
		return StopSummary{}, nil
	}
	ids := cleanSessionIDs(sessionIDs)
	if len(ids) == 0 {
		return StopSummary{}, nil
	}
	now := s.clock.Now()
	nowStr := now.UTC().Format(time.RFC3339Nano)

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return StopSummary{}, err
	}
	defer func() { _ = tx.Rollback() }()

	var summary StopSummary
	var expiredIDs, leaseIDs []string
	for _, id := range ids {
		armedIDs, err := interruptArmedSessionLeasesTx(ctx, tx, id, nowStr)
		if err != nil {
			return StopSummary{}, err
		}
		leaseIDs = append(leaseIDs, armedIDs...)
		if err := releaseSessionUncommittedDeliveriesTx(ctx, tx, id); err != nil {
			return StopSummary{}, err
		}
		regs, err := loadCancelableSessionRegistrationsTx(ctx, tx, id)
		if err != nil {
			return StopSummary{}, err
		}
		for _, reg := range regs {
			if _, _, err := cancelRegistrationTx(ctx, s, tx, reg, OutcomeCanceled, now); err != nil {
				return StopSummary{}, err
			}
			if err := publishAgentWatchEventTx(ctx, s, tx, reg, reg.Lifecycle.Revision+1); err != nil {
				return StopSummary{}, err
			}
			expiredIDs = append(expiredIDs, reg.WatchID)
			summary.CanceledCount++
			summary.CanceledHandles = append(summary.CanceledHandles, reg.Handle)
		}
	}
	if err := tx.Commit(); err != nil {
		return StopSummary{}, err
	}
	if len(expiredIDs) > 0 {
		NotifyEvents(s)
	}
	for _, wID := range expiredIDs {
		retireWatchRuntime(s, wID)
	}
	for _, lID := range leaseIDs {
		s.heap.Remove(KindWaitDeadline, lID)
	}
	for _, id := range ids {
		s.heap.Remove(KindWakeRetry, id)
		sessionID := id
		stoppedAt := now.UTC()
		s.RecordOrHold(ctx, Happening{Key: "settle_stopped_before:" + sessionID + ":" + nowStr, Record: func(ctx context.Context) error {
			return s.Standing().settleStoppedSessionBefore(ctx, sessionID, stoppedAt)
		}})
	}
	return summary, nil
}

func (e *StandingEngine) settleStoppedSessionBefore(ctx context.Context, sessionID string, stoppedAt time.Time) error {
	chosenRunID, err := e.store.lastRunBefore(ctx, sessionID, stoppedAt)
	if err != nil {
		return err
	}
	if chosenRunID != "" {
		return e.SettleRunByID(ctx, chosenRunID, sessionID, RunCanceled)
	}
	var projectID string
	pErr := e.store.db.QueryRowContext(ctx, `SELECT project_id FROM sessions WHERE id = ?`, sessionID).Scan(&projectID)
	if errors.Is(pErr, sql.ErrNoRows) {
		return nil
	}
	if pErr != nil {
		return pErr
	}
	if projectID == "" {
		return nil
	}
	return e.DispatchProjectRuns(ctx, projectID)
}

// lastRunBefore names the session's newest run begun by stoppedAt, or "" when there is none.
func (s *Store) lastRunBefore(ctx context.Context, sessionID string, stoppedAt time.Time) (string, error) {
	rows, err := s.db.QueryContext(ctx, stoppedSessionRunsSQL, sessionID)
	if err != nil {
		return "", err
	}
	defer func() { _ = rows.Close() }()
	var chosenRunID string
	var chosenTime time.Time
	for rows.Next() {
		var runID, startedAt, createdAt string
		if sErr := rows.Scan(&runID, &startedAt, &createdAt); sErr != nil {
			return "", sErr
		}
		runTime, ok := parseRunBeginTime(startedAt, createdAt)
		if !ok || runTime.After(stoppedAt) {
			continue
		}
		if chosenRunID == "" || runTime.After(chosenTime) {
			chosenRunID = runID
			chosenTime = runTime
		}
	}
	return chosenRunID, rows.Err()
}

func parseRunBeginTime(startedAt, createdAt string) (time.Time, bool) {
	if raw := strings.TrimSpace(startedAt); raw != "" {
		if t, err := time.Parse(time.RFC3339Nano, raw); err == nil {
			return t.UTC(), true
		}
	}
	if raw := strings.TrimSpace(createdAt); raw != "" {
		if t, err := time.Parse(time.RFC3339Nano, raw); err == nil {
			return t.UTC(), true
		}
	}
	return time.Time{}, false
}

// ClearSessionStopFence clears the stopped_at gate for a new human turn without reviving canceled watches.
func (s *Store) ClearSessionStopFence(ctx context.Context, sessionID string) error {
	if !s.Configured() {
		return nil
	}
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		return nil
	}
	_, err := s.db.ExecContext(ctx,
		`UPDATE watch_session_state SET stopped_at = NULL WHERE session_id = ?`,
		sessionID)
	return err
}

// IsSessionStopped reports whether sessionID is currently stopping in memory or fenced durably.
func (s *Store) IsSessionStopped(ctx context.Context, sessionID string) (bool, error) {
	if !s.Configured() {
		return false, nil
	}
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		return false, nil
	}
	if stopping, err := isTreeStopping(ctx, s, sessionID); err != nil || stopping {
		return stopping, err
	}
	var stoppedAt sql.NullString
	err := s.db.QueryRowContext(ctx,
		`SELECT stopped_at FROM watch_session_state WHERE session_id = ?`,
		sessionID).Scan(&stoppedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return stoppedAt.Valid && strings.TrimSpace(stoppedAt.String) != "", nil
}

// SessionStoppedTx reports whether a person has stopped sessionID since its last
// turn, as tx sees it.
func SessionStoppedTx(ctx context.Context, tx *sql.Tx, sessionID string) (bool, error) {
	var stoppedAt sql.NullString
	err := tx.QueryRowContext(ctx,
		`SELECT stopped_at FROM watch_session_state WHERE session_id = ?`,
		strings.TrimSpace(sessionID)).Scan(&stoppedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return stoppedAt.Valid && strings.TrimSpace(stoppedAt.String) != "", nil
}

func releaseSessionUncommittedDeliveriesTx(ctx context.Context, tx *sql.Tx, sessionID string) error {
	rows, err := tx.QueryContext(ctx,
		`SELECT delivery_id FROM watch_deliveries WHERE session_id = ? AND state = 'reserved'`,
		sessionID)
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return err
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	_ = rows.Close()
	for _, id := range ids {
		if err := releaseReservationTx(ctx, tx, sessionID, id); err != nil {
			return err
		}
	}
	_, err = tx.ExecContext(ctx,
		`UPDATE watch_session_state SET queued_wake_batch_id = NULL, wake_retry_due_at = NULL WHERE session_id = ?`,
		sessionID)
	return err
}

func loadCancelableSessionRegistrationsTx(ctx context.Context, tx *sql.Tx, sessionID string) ([]Registration, error) {
	rows, err := tx.QueryContext(ctx,
		`SELECT `+registrationColumns+` FROM watch_registrations WHERE session_id = ? AND owner_kind != 'person' AND (state = 'live' OR (state='terminal' AND final_receipt_id IS NULL AND slot_released=0)) ORDER BY seq ASC`,
		sessionID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []Registration
	for rows.Next() {
		reg, err := scanRegistration(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, reg)
	}
	return out, rows.Err()
}

func interruptArmedSessionLeasesTx(ctx context.Context, tx *sql.Tx, sessionID, nowStr string) ([]string, error) {
	rows, err := tx.QueryContext(ctx,
		`SELECT id FROM wait_leases WHERE session_id = ? AND status = 'armed'`,
		sessionID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	_ = rows.Close()
	for _, id := range ids {
		if _, err := tx.ExecContext(ctx,
			`UPDATE wait_leases SET status = 'canceled', resolved_at = ? WHERE id = ? AND status = 'armed'`,
			nowStr, id); err != nil {
			return nil, err
		}
		if _, err := tx.ExecContext(ctx,
			`DELETE FROM watch_wait_selections WHERE lease_id = ?`,
			id); err != nil {
			return nil, err
		}
	}
	return ids, nil
}

func cleanSessionIDs(raw []string) []string {
	seen := make(map[string]bool, len(raw))
	out := make([]string, 0, len(raw))
	for _, id := range raw {
		id = strings.TrimSpace(id)
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true
		out = append(out, id)
	}
	return out
}
