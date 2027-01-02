package questionledgers

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

// SessionEvent holds the durable contents of a session's checks.
type SessionEvent struct {
	Kind        string
	TaskID      string
	PayloadJSON string
	CreatedAt   time.Time
}

// SessionEvents reads the events kept with sessionID in the order they were
// recorded. It returns every one of them, whatever a reader may see or a
// ledger epoch holds.
func SessionEvents(ctx context.Context, q interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
}, sessionID string) ([]SessionEvent, error) {
	rows, err := q.QueryContext(ctx, `
		SELECT kind, COALESCE(task_id, ''), payload_json, created_at
		FROM event_log
		WHERE session_id = ?
		ORDER BY global_seq`, sessionID)
	if err != nil {
		return nil, fmt.Errorf("read session events: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []SessionEvent
	for rows.Next() {
		var ev SessionEvent
		var at string
		if err := rows.Scan(&ev.Kind, &ev.TaskID, &ev.PayloadJSON, &at); err != nil {
			return nil, fmt.Errorf("read session event: %w", err)
		}
		if ev.CreatedAt, err = time.Parse(time.RFC3339Nano, at); err != nil {
			return nil, fmt.Errorf("read session event time: %w", err)
		}
		out = append(out, ev)
	}
	return out, rows.Err()
}

// SessionOfTaskEvent returns the session that keeps taskID's event of kind, or
// "" when there is no such event.
func SessionOfTaskEvent(ctx context.Context, q interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}, kind, taskID string) (string, error) {
	var session string
	err := q.QueryRowContext(ctx, `
		SELECT session_id FROM event_log
		WHERE task_id = ? AND kind = ? AND session_id IS NOT NULL
		LIMIT 1`, taskID, kind).Scan(&session)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("find %s event: %w", kind, err)
	}
	return session, nil
}
