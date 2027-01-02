package processcontrol

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/owedresults"
	"github.com/lycaon/lycaon/internal/processruns"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/timelayout"
	"github.com/lycaon/lycaon/internal/watch"
)

// recordReport stores what an ended handle reports. The first report of an
// attempt stands.
func (m *Service) recordReport(ctx context.Context, sessionID string, attempt int, fact watch.ProcessCompletionFact, finishedAt, publishedAt time.Time) error {
	ctx = context.WithoutCancel(ctx)
	_, err := m.database.ExecContext(ctx, `
		INSERT INTO command_completions (session_id, handle, attempt, occurrence_id, outcome, code, digest, finished_at, published_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(session_id, handle, attempt) DO NOTHING
	`, sessionID, fact.Handle, attempt, fact.OccurrenceID, fact.Outcome, fact.Code, fact.Report,
		timelayout.Format(finishedAt), timelayout.Format(publishedAt))
	if err != nil {
		slog.ErrorContext(ctx, "publish command completion", "session_id", sessionID, "handle", fact.Handle, "err", err)
	}
	return err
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

// EndedCommand describes one ended attempt of a command.
type EndedCommand struct {
	// Report is the stored report, or the run's record when the app closed
	// before a report was written. Line says only how the command ended.
	Report, Line string
	// WithOutput says that Report is the stored one, which holds the last
	// bgprocess.ReportedOutputBytes of the output.
	WithOutput bool
	// Interrupted reports a command that the app's own end cut short.
	Interrupted bool
	EndedAt     time.Time
}

// EndedCommand reads what one ended attempt reports. An attempt without a
// record of its end is owedresults.ErrSourceGone.
func (m *Service) EndedCommand(ctx context.Context, sessionID, handle string, attempt int) (EndedCommand, error) {
	run, err := processruns.ReadEnded(ctx, m.database, handle, attempt)
	if errors.Is(err, sql.ErrNoRows) {
		return EndedCommand{}, errors.Join(owedresults.ErrSourceGone, err)
	}
	if err != nil {
		return EndedCommand{}, err
	}
	ended := EndedCommand{
		Line:        endedRunLine(handle, run) + commandLine(run.Command, 120),
		Interrupted: run.SubState == processruns.SubStateLost || run.Reason == processruns.ReasonAppQuit,
		EndedAt:     run.At,
	}
	err = m.database.QueryRowContext(ctx, `
		SELECT digest FROM command_completions WHERE session_id = ? AND handle = ? AND attempt = ?
	`, sessionID, handle, attempt).Scan(&ended.Report)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return EndedCommand{}, err
	}
	ended.WithOutput = ended.Report != ""
	if !ended.WithOutput {
		ended.Report = endedRunLine(handle, run) + commandLine(run.Command, maxReportedCommandBytes)
		if run.Failure != "" {
			ended.Report += "\nfailure=" + truncateUTF8Head(run.Failure, maxReportedCommandBytes)
		}
	}
	return ended, nil
}

// LastEnd reads what the newest attempt of a session's handle reports.
func (m *Service) LastEnd(ctx context.Context, sessionID, handle string) (EndedCommand, error) {
	var attempt int
	if err := m.database.QueryRowContext(ctx, `SELECT COALESCE(MAX(attempt), 0) FROM process_runs WHERE handle = ?`, handle).Scan(&attempt); err != nil {
		return EndedCommand{}, err
	}
	return m.EndedCommand(ctx, sessionID, handle, attempt)
}

func commandLine(command string, maxBytes int) string {
	if command == "" {
		return ""
	}
	return "\ncommand=" + truncateUTF8Head(command, maxBytes)
}

func endedRunLine(handle string, run processruns.EndedAttempt) string {
	line := fmt.Sprintf("handle=%s mode=%s state=%s outcome=%s", handle, run.Mode, run.SubState, run.Outcome)
	if run.Reason != "" {
		line += " reason=" + string(run.Reason)
	}
	if run.ExitCode != nil {
		line += fmt.Sprintf(" exit_code=%d", *run.ExitCode)
	}
	if run.Signal != "" {
		line += " signal=" + run.Signal
	}
	if run.Refusals != nil && *run.Refusals > 0 {
		line += fmt.Sprintf(" sandbox_refusals=%d", *run.Refusals)
	}
	if run.SubState != processruns.SubStateLost {
		if run.Refusals == nil {
			line += " sandbox_refusals=unknown"
		}
		line += " finished_at=" + run.At.UTC().Format(time.RFC3339Nano)
	}
	return line
}

// ProcessCompletion reads what the current attempt of a session's handle
// reported. A terminal has no recorded run, so its report is for attempt 0.
func (m *Service) ProcessCompletion(ctx context.Context, sessionID, handle string) (watch.ProcessCompletionFact, bool, error) {
	handle = strings.TrimSpace(handle)
	fact := watch.ProcessCompletionFact{Handle: handle}
	err := m.database.QueryRowContext(ctx, `
		SELECT occurrence_id, outcome, code, digest FROM command_completions
		WHERE session_id = ? AND handle = ?
		  AND attempt = COALESCE((SELECT MAX(run.attempt) FROM process_runs run WHERE run.handle = command_completions.handle), 0)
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

// Report reads the screened digest a handle published.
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
