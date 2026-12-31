package processcontrol

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/timelayout"
	"github.com/lycaon/lycaon/internal/watch"
)

func (m *Service) recordReport(ctx context.Context, sessionID string, fact watch.ProcessCompletionFact, finishedAt, publishedAt time.Time, observed bool) (bool, error) {
	ctx = context.WithoutCancel(ctx)
	tx, err := m.database.BeginTx(ctx, nil)
	if err != nil {
		slog.ErrorContext(ctx, "begin command completion", "session_id", sessionID, "handle", fact.Handle, "err", err)
		return false, err
	}
	defer func() { _ = tx.Rollback() }()
	err = tx.QueryRowContext(ctx, `
		INSERT INTO command_completions (session_id, handle, occurrence_id, outcome, code, digest, finished_at, published_at, observed)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(session_id, handle) DO UPDATE SET observed = (command_completions.observed OR excluded.observed)
		RETURNING observed
	`, sessionID, fact.Handle, fact.OccurrenceID, fact.Outcome, fact.Code, fact.Report,
		timelayout.Format(finishedAt), timelayout.Format(publishedAt), observed).Scan(&observed)
	if err == nil {
		err = tx.Commit()
	}
	if err != nil {
		slog.ErrorContext(ctx, "publish command completion", "session_id", sessionID, "handle", fact.Handle, "err", err)
	}
	return observed, err
}

// recordOrHold takes a command's end to the session until all of it is told
// or the session is gone. record runs again from the start after a failure.
func (m *Service) recordOrHold(ctx context.Context, sessionID string, fact watch.ProcessCompletionFact, record func(context.Context) error) {
	if m.watches == nil {
		_ = record(ctx)
		return
	}
	m.watches.RecordOrHold(ctx, watch.Happening{
		Key: "command:" + sessionID + ":" + fact.OccurrenceID, Session: sessionID,
		Record: func(ctx context.Context) error {
			err := record(ctx)
			if err == nil {
				return nil
			}
			if _, readErr := m.store.Get(ctx, sessionID); errors.Is(readErr, store.ErrSessionNotFound) {
				return nil
			}
			return err
		},
	})
}

// ProcessCompletion reads the terminal fact for one exact session handle.
func (m *Service) ProcessCompletion(ctx context.Context, sessionID, handle string) (watch.ProcessCompletionFact, bool, error) {
	handle = strings.TrimSpace(handle)
	fact := watch.ProcessCompletionFact{Handle: handle}
	err := m.database.QueryRowContext(ctx, `
		SELECT occurrence_id, outcome, code, digest FROM command_completions
		WHERE session_id = ? AND handle = ?
	`, sessionID, handle).Scan(&fact.OccurrenceID, &fact.Outcome, &fact.Code, &fact.Report)
	if errors.Is(err, sql.ErrNoRows) {
		return watch.ProcessCompletionFact{}, false, nil
	}
	return fact, err == nil, err
}

// EndedSince reads the first of a session's handles that ended since a time.
func (m *Service) EndedSince(ctx context.Context, sessionID string, since time.Time) (handle, report string, ended bool, err error) {
	err = m.database.QueryRowContext(ctx, `
		SELECT handle, digest FROM command_completions
		WHERE session_id = ? AND finished_at >= ?
		ORDER BY finished_at, handle LIMIT 1
	`, sessionID, timelayout.Format(since)).Scan(&handle, &report)
	if errors.Is(err, sql.ErrNoRows) {
		return "", "", false, nil
	}
	return handle, report, err == nil, err
}

// Report reads the screened digest for a process or held call.
func (m *Service) Report(sessionID, handle string) (string, bool) {
	if m == nil || m.database == nil {
		return "", false
	}
	ctx := context.Background()
	fact, ok, err := m.ProcessCompletion(ctx, sessionID, handle)
	if err != nil {
		slog.ErrorContext(ctx, "read command completion", "session_id", sessionID, "handle", handle, "err", err)
	}
	return fact.Report, ok
}
