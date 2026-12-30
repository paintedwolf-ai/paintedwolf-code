package watch

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"time"

	awaitstore "github.com/lycaon/lycaon/internal/await"
	"github.com/lycaon/lycaon/internal/bgprocess"
)

// ProcessOutputLookup screens retained command output for handle past since.
type ProcessOutputLookup func(ctx context.Context, sessionID, handle string, since int64) (bgprocess.ProcessOutputState, error)

func processOutputCursorKey(handle string) string {
	return "process_output:" + strings.TrimSpace(handle)
}

func collectInitialProcessOutputMatches(ctx context.Context, s *Store, req *RegisterRequest) ([]MatchInput, error) {
	var out []MatchInput
	for _, cond := range req.Conditions {
		if cond.Kind != "process_output" {
			continue
		}
		handle := strings.TrimSpace(cond.Handle)
		if handle == "" {
			continue
		}
		key := processOutputCursorKey(handle)
		if cond.Cursor == nil {
			state, ok, err := lookupProcessOutput(s, ctx, req.Owner.SessionID, handle, 0)
			if err != nil {
				return nil, err
			}
			if ok && !state.Lost {
				req.Cursors[key] = strconv.FormatInt(state.NextCursor, 10)
			} else if req.Cursors[key] == "" {
				req.Cursors[key] = "0"
			}
			continue
		}

		since := max(0, *cond.Cursor)
		req.Cursors[key] = strconv.FormatInt(since, 10)
		state, ok, err := lookupProcessOutput(s, ctx, req.Owner.SessionID, handle, since)
		if err != nil {
			return nil, err
		}
		if !ok || state.Lost || !state.HasProcessBytes || state.ProcessEndCursor <= since {
			continue
		}
		req.Cursors[key] = strconv.FormatInt(state.ProcessEndCursor, 10)
		ev := buildProcessOutputEvidence(handle, since, state)
		out = append(out, MatchInput{
			SourceKind:   "process_output",
			OccurrenceID: fmt.Sprintf("process_output:%s:%d..%d", handle, since, state.ProcessEndCursor),
			Outcome:      awaitstore.OutcomeSatisfied,
			Evidence:     ev,
		})
		if !req.Repeat {
			return out, nil
		}
	}
	return out, nil
}

func buildProcessOutputEvidence(handle string, fromCursor int64, state bgprocess.ProcessOutputState) map[string]any {
	ev := map[string]any{
		"kind":        "process_output",
		"handle":      handle,
		"from_cursor": fromCursor,
		"end_cursor":  state.ProcessEndCursor,
		"running":     state.Running,
		"exited":      state.HasExit,
	}
	if state.Truncated {
		ev["truncated"] = true
	}
	if state.HasExit {
		ev["exit_code"] = state.ExitCode
	}
	return ev
}

// DeliverProcessOutput evaluates retained-output advancement, exit, and handle
// loss for process_output watches, scheduling KindProducerReplay internally on
// any failure.
func (s *Store) DeliverProcessOutput(ctx context.Context, sessionID, handle string) {
	if err := s.NotifyProcessOutput(ctx, sessionID, handle); err != nil && isNonRetryableError(err) {
		slog.WarnContext(ctx, "watch process output dropped on non-retryable error", "session_id", sessionID, "handle", handle, "error", err)
	}
}

// NotifyProcessOutput evaluates retained-output advancement, exit, and handle loss for process_output watches.
func (s *Store) NotifyProcessOutput(ctx context.Context, sessionID, handle string) error {
	if !s.Configured() {
		return nil
	}
	return notifyProcessOutput(s, ctx, sessionID, handle)
}

func notifyProcessOutput(s *Store, ctx context.Context, sessionID, handle string) error {
	sessionID = strings.TrimSpace(sessionID)
	handle = strings.TrimSpace(handle)
	if sessionID == "" || handle == "" {
		return nil
	}

	rows, err := s.db.QueryContext(ctx, `SELECT `+registrationColumns+` FROM watch_registrations wr
		WHERE wr.session_id = ?
		  AND wr.conditions_json LIKE '%process_output%'
		  AND (wr.state = 'live' OR EXISTS (
		      SELECT 1 FROM watch_matches wm
		      WHERE wm.watch_id = wr.watch_id AND wm.source_kind = 'process_output' AND wm.reservation_state = 'pending'
		  ))
		ORDER BY wr.seq ASC`, sessionID)
	if err != nil {
		s.ScheduleSessionReplay(ctx, sessionID, err)
		return err
	}
	defer func() { _ = rows.Close() }()
	var regs []Registration
	for rows.Next() {
		reg, sErr := scanRegistration(rows)
		if sErr != nil {
			s.ScheduleSessionReplay(ctx, sessionID, sErr)
			return sErr
		}
		for _, c := range reg.Conditions {
			if c.Kind == "process_output" && strings.TrimSpace(c.Handle) == handle {
				regs = append(regs, reg)
				break
			}
		}
	}
	if err := rows.Err(); err != nil {
		s.ScheduleSessionReplay(ctx, sessionID, err)
		return err
	}
	_ = rows.Close()
	if len(regs) == 0 {
		return nil
	}

	var errs []error
	for _, reg := range regs {
		if err := reconcileOutput(ctx, s, reg, handle); err != nil {
			(watchRetry{store: s}).scheduleWatchReplay(ctx, reg.WatchID, err)
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func reconcileOutput(ctx context.Context, s *Store, reg Registration, handle string) error {
	if ok, err := authorizeSourceRead(ctx, s, reg); err != nil {
		return err
	} else if !ok {
		return nil
	}
	key := processOutputCursorKey(handle)
	since, _ := strconv.ParseInt(reg.Cursors[key], 10, 64)
	state, ok, err := lookupProcessOutput(s, ctx, reg.Owner.SessionID, handle, since)
	if err != nil || !ok {
		return err
	}
	if state.Lost {
		if reg.Lifecycle.State == StateLive {
			return s.MarkSourceLost(ctx, reg.WatchID)
		}
		return nil
	}
	if state.HasProcessBytes && state.ProcessEndCursor > since {
		_, _, err = s.RecordMatch(ctx, reg.WatchID, MatchInput{
			SourceKind:   "process_output",
			OccurrenceID: fmt.Sprintf("process_output:%s:%d..%d", handle, since, state.ProcessEndCursor),
			Outcome:      awaitstore.OutcomeSatisfied,
			Evidence:     buildProcessOutputEvidence(handle, since, state),
		}, map[string]string{key: strconv.FormatInt(state.ProcessEndCursor, 10)})
		return err
	}
	if !state.Running && state.HasExit && reg.Lifecycle.State == StateLive && len(reg.Conditions) == 1 {
		if err := completeSilentExitedOutputWatch(s, ctx, reg.WatchID); err != nil {
			return err
		}
	}
	return nil
}

// Coalesce and insert under the same writer lock. Another observer may
// already have advanced this handle or delivered an earlier byte range.
func coalesceOutputTx(ctx context.Context, s *Store, tx *sql.Tx, reg Registration, input *MatchInput, now time.Time) (bool, error) {
	handle, _ := input.Evidence["handle"].(string)
	end, ok := input.Evidence["end_cursor"].(int64)
	if !ok || handle == "" {
		return false, nil
	}
	key := processOutputCursorKey(handle)
	start, err := strconv.ParseInt(reg.Cursors[key], 10, 64)
	if err != nil {
		return true, err
	}
	if end <= start {
		return true, nil
	}
	var id string
	var from int64
	var truncated bool
	err = tx.QueryRowContext(ctx, `SELECT match_id, json_extract(evidence_json,'$.from_cursor'),
		COALESCE(json_extract(evidence_json,'$.truncated'),0) FROM watch_matches
		WHERE watch_id=? AND source_kind='process_output' AND reservation_state='pending'
		  AND COALESCE(receipt_handle, '') = ''
		  AND json_extract(evidence_json,'$.handle')=? ORDER BY seq DESC LIMIT 1`, reg.WatchID, handle).Scan(&id, &from, &truncated)
	pending := err == nil
	if !pending && !errors.Is(err, sql.ErrNoRows) {
		return true, err
	}
	if pending {
		start = from
	}
	input.Evidence["from_cursor"] = start
	input.OccurrenceID = fmt.Sprintf("process_output:%s:%d..%d", handle, start, end)
	if !pending {
		return false, nil
	}
	if truncated {
		input.Evidence["truncated"] = true
	}
	raw, err := json.Marshal(input.Evidence)
	if err != nil {
		return true, err
	}
	if _, err = tx.ExecContext(ctx, `UPDATE watch_matches SET source_occurrence_id=?,evidence_json=? WHERE match_id=?`, input.OccurrenceID, string(raw), id); err != nil {
		return true, err
	}
	reg.Cursors[key] = strconv.FormatInt(end, 10)
	raw, err = json.Marshal(reg.Cursors)
	if err != nil {
		return true, err
	}
	if _, err = tx.ExecContext(ctx, `UPDATE watch_registrations SET cursors_json=?,revision=revision+1,updated_at=? WHERE watch_id=?`, string(raw), now.UTC().Format(time.RFC3339Nano), reg.WatchID); err != nil {
		return true, err
	}
	if err := publishAgentWatchEventTx(ctx, s, tx, reg, reg.Lifecycle.Revision+1); err != nil {
		return true, err
	}
	if err := tx.Commit(); err != nil {
		return true, err
	}
	NotifyEvents(s)
	return true, nil
}

func completeSilentExitedOutputWatch(s *Store, ctx context.Context, watchID string) error {
	now := s.clock.Now()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	reg, err := loadRegistrationByIDTx(ctx, tx, watchID)
	if err != nil || reg.Lifecycle.State != StateLive {
		return err
	}
	if expiredAgent(reg, now) {
		return commitExpiry(ctx, s, tx, reg, now)
	}
	return commitTerminalObservation(ctx, s, tx, reg, OutcomeCompleted, now)
}
