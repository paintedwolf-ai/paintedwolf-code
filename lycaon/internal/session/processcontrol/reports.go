package processcontrol

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/processruns"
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

// EndedReport describes one ended attempt of a command: its stored report, or
// its run record when the app closed before the report was written. Interrupted
// reports a command that the app's own end cut short.
func (m *Service) EndedReport(ctx context.Context, sessionID, handle string, attempt int) (report string, interrupted bool, err error) {
	run, err := processruns.ReadEnded(ctx, m.database, handle, attempt)
	if err != nil {
		return "", false, err
	}
	interrupted = run.SubState == processruns.SubStateLost || run.Reason == processruns.ReasonAppQuit
	err = m.database.QueryRowContext(ctx, `
		SELECT digest FROM command_completions WHERE session_id = ? AND handle = ? AND attempt = ?
	`, sessionID, handle, attempt).Scan(&report)
	if errors.Is(err, sql.ErrNoRows) {
		return endedRunDigest(handle, run), interrupted, nil
	}
	return report, interrupted, err
}

func endedRunDigest(handle string, run processruns.EndedAttempt) string {
	digest := fmt.Sprintf("handle=%s mode=%s state=%s outcome=%s", handle, run.Mode, run.SubState, run.Outcome)
	if run.Reason != "" {
		digest += " reason=" + string(run.Reason)
	}
	if run.ExitCode != nil {
		digest += fmt.Sprintf(" exit_code=%d", *run.ExitCode)
	}
	if run.Signal != "" {
		digest += " signal=" + run.Signal
	}
	if run.Refusals > 0 {
		digest += fmt.Sprintf(" sandbox_refusals=%d", run.Refusals)
	}
	if run.SubState != processruns.SubStateLost {
		digest += " finished_at=" + run.At.UTC().Format(time.RFC3339Nano)
	}
	if run.Command != "" {
		digest += "\ncommand=" + truncateUTF8Head(run.Command, maxReportedCommandBytes)
	}
	if run.Failure != "" {
		digest += "\nfailure=" + truncateUTF8Head(run.Failure, maxReportedCommandBytes)
	}
	return digest
}

// ProcessCompletion reads what the current attempt of a session's handle
// reported. A held call has no attempts.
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
