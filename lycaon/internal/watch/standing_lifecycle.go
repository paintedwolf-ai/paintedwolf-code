package watch

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"path"
	"strings"
	"time"

	awaitstore "github.com/lycaon/lycaon/internal/await"
	"github.com/lycaon/lycaon/internal/cost"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/pkg/api"
)

func (e *StandingEngine) Pause(ctx context.Context, actorPersonID, projectID, watchID string, baseRevision int) (StandingWatch, error) {
	if e == nil || !e.store.Configured() {
		return StandingWatch{}, fmt.Errorf("watch store is not configured")
	}
	projectID, watchID = strings.TrimSpace(projectID), strings.TrimSpace(watchID)
	nowStr := e.store.clock.Now().UTC().Format(time.RFC3339Nano)
	tx, err := e.store.db.BeginTx(ctx, nil)
	if err != nil {
		return StandingWatch{}, err
	}
	defer func() { _ = tx.Rollback() }()
	current, err := e.reviewedWatch(ctx, tx, actorPersonID, projectID, watchID, baseRevision, pauseWatch)
	if err != nil {
		return StandingWatch{}, err
	}
	nextRev := current.Revision + 1
	if _, err := tx.ExecContext(ctx,
		`UPDATE watch_registrations SET state = 'paused', state_reason = 'person',
		 cursors_json = json_remove(cursors_json, '$.standing:pending_change'),
		 revision = ?, updated_at = ? WHERE watch_id = ?`,
		nextRev, nowStr, watchID); err != nil {
		return StandingWatch{}, err
	}
	canceledIDs, err := cancelPendingAndQueuedRunsTx(ctx, tx, watchID, nowStr)
	if err != nil {
		return StandingWatch{}, err
	}
	if err := publishWatchEventTx(ctx, e, tx, "watch.updated", projectID, "", watchID, "", nextRev); err != nil {
		return StandingWatch{}, err
	}
	for _, rID := range canceledIDs {
		if err := publishWatchEventTx(ctx, e, tx, "watch_run.updated", projectID, "", watchID, rID, nextRev); err != nil {
			return StandingWatch{}, err
		}
	}
	if err := commitStandingTx(e, tx); err != nil {
		return StandingWatch{}, err
	}
	e.notifyRunCapacity(projectID)
	retireWatchRuntime(e.store, watchID)
	return e.Get(ctx, projectID, watchID)
}

func (e *StandingEngine) Resume(ctx context.Context, actorPersonID, projectID, watchID string, baseRevision int) (StandingWatch, error) {
	if e == nil || !e.store.Configured() {
		return StandingWatch{}, fmt.Errorf("watch store is not configured")
	}
	actorPersonID, projectID, watchID = strings.TrimSpace(actorPersonID), strings.TrimSpace(projectID), strings.TrimSpace(watchID)
	current, err := e.reviewedWatch(ctx, e.store.db, actorPersonID, projectID, watchID, baseRevision, resumeWatch)
	if err != nil {
		return StandingWatch{}, err
	}
	if current.Target.Kind == api.StandingWatchTargetKindExistingChat {
		exists, _, tErr := checkSessionTarget(ctx, e, projectID, current.Target.SessionID)
		if tErr != nil {
			return StandingWatch{}, tErr
		}
		if !exists {
			return StandingWatch{}, &ValidationError{Code: policycode.WatchConditionInvalid, Field: "target.session_id", Message: "choose an available target chat before resuming"}
		}
	}
	now := e.store.clock.Now()
	nowStr := now.UTC().Format(time.RFC3339Nano)
	tx, err := e.store.db.BeginTx(ctx, nil)
	if err != nil {
		return StandingWatch{}, err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := e.reviewedWatch(ctx, tx, actorPersonID, projectID, watchID, baseRevision, resumeWatch); err != nil {
		return StandingWatch{}, err
	}
	nextRev := current.Revision + 1
	if _, err := tx.ExecContext(ctx, rebindManualRunsOnResumeSQL, nextRev, nextRev, watchID, current.Revision); err != nil {
		return StandingWatch{}, err
	}
	if _, err := tx.ExecContext(ctx,
		`UPDATE watch_registrations SET state = 'enabled', state_reason = NULL,
		 cursors_json = json_set(cursors_json, '$.standing:last_eval', ?, '$.standing:missed', '0'), revision = ?, updated_at = ? WHERE watch_id = ?`,
		nowStr, nextRev, nowStr, watchID); err != nil {
		return StandingWatch{}, err
	}
	if _, err := tx.ExecContext(ctx,
		`UPDATE standing_watch_settings SET interval_anchor = ?, consecutive_failures = 0 WHERE watch_id = ?`,
		nowStr, watchID); err != nil {
		return StandingWatch{}, err
	}
	current.State, current.IntervalAnchor = StateEnabled, now
	completed, err := finishExhaustedTx(ctx, tx, current, now)
	if err != nil {
		return StandingWatch{}, err
	}
	if completed {
		nextRev++
	}
	if err := publishWatchEventTx(ctx, e, tx, "watch.updated", projectID, "", watchID, "", nextRev); err != nil {
		return StandingWatch{}, err
	}
	if err := reserveSampledAlternatives(ctx, tx, current.Conditions); err != nil {
		return StandingWatch{}, err
	}
	if err := commitStandingTx(e, tx); err != nil {
		return StandingWatch{}, err
	}
	emitStandingNotice(ctx, e, projectID, watchID, current.Name, NoticeStandingWatchPaused, "", true)
	emitStandingNotice(ctx, e, projectID, watchID, current.Name, NoticeStandingWatchDisabled, "", true)
	sw, err := e.Get(ctx, projectID, watchID)
	if err != nil {
		return StandingWatch{}, err
	}
	armStandingWatchRuntime(e, sw, now)
	e.store.heap.Upsert(KindStandingRetry, projectID, now)
	return sw, nil
}

func (e *StandingEngine) Delete(ctx context.Context, actorPersonID, projectID, watchID string, baseRevision int) error {
	if e == nil || !e.store.Configured() {
		return &UnknownHandleError{Handle: watchID}
	}
	projectID, watchID = strings.TrimSpace(projectID), strings.TrimSpace(watchID)
	tx, err := e.store.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	current, err := e.reviewedWatch(ctx, tx, actorPersonID, projectID, watchID, baseRevision, deleteWatch)
	if err != nil {
		return err
	}
	if err := cancelOutstandingTx(ctx, e, tx, current, e.store.clock.Now().UTC().Format(time.RFC3339Nano)); err != nil {
		return err
	}
	res, err := tx.ExecContext(ctx, `DELETE FROM watch_registrations WHERE watch_id = ? AND project_id = ? AND owner_kind = 'person'`, watchID, projectID)
	if err != nil {
		return err
	}
	if affected, _ := res.RowsAffected(); affected == 0 {
		return &UnknownHandleError{Handle: watchID}
	}
	if err := publishWatchEventTx(ctx, e, tx, "watch.updated", projectID, "", watchID, "", current.Revision+1); err != nil {
		return err
	}
	if err := commitStandingTx(e, tx); err != nil {
		return err
	}
	e.notifyRunCapacity(projectID)
	retireWatchRuntime(e.store, watchID)
	emitStandingNotice(ctx, e, projectID, watchID, current.Name, NoticeStandingWatchPaused, "", true)
	emitStandingNotice(ctx, e, projectID, watchID, current.Name, NoticeStandingWatchDisabled, "", true)
	if err := dispatchStandingOrRetry(ctx, e, projectID); err != nil {
		slog.WarnContext(ctx, "dispatch standing runs after disable deferred", "project_id", projectID, "error", err)
	}
	return nil
}

func (e *StandingEngine) Overlapping(ctx context.Context, projectID string, conditions []awaitstore.Condition) []OverlappingStandingWatch {
	if e == nil || !e.store.Configured() || strings.TrimSpace(projectID) == "" || len(conditions) == 0 {
		return []OverlappingStandingWatch{}
	}
	watches, err := e.List(ctx, projectID, false)
	if err != nil || len(watches) == 0 {
		return []OverlappingStandingWatch{}
	}
	out := make([]OverlappingStandingWatch, 0)
	for _, sw := range watches {
		if overlapsStandingWatch(sw, conditions) {
			out = append(out, OverlappingStandingWatch{WatchID: sw.WatchID, Name: sw.Name, State: string(sw.State)})
		}
	}
	return out
}

func overlapsStandingWatch(sw StandingWatch, conditions []awaitstore.Condition) bool {
	return sw.State.IsOpen() && standingConditionsOverlap(sw.Conditions, conditions)
}

func standingConditionsOverlap(existing, candidate []awaitstore.Condition) bool {
	for _, ex := range existing {
		for _, cand := range candidate {
			if ex.Kind != cand.Kind {
				continue
			}
			if overlap, ok := standingOverlapRules[ex.Kind]; !ok || overlap(ex, cand) {
				return true
			}
		}
	}
	return false
}

// standingOverlapRules decide, per standing condition kind, when two
// conditions of that kind watch the same thing. A standing kind with no rule
// is reported as overlapping, so an unruled kind is never silently missed.
var standingOverlapRules = map[string]func(a, b awaitstore.Condition) bool{
	"timer": func(a, b awaitstore.Condition) bool {
		return canonicalStandingConditionKey(a) == canonicalStandingConditionKey(b)
	},
	"git_ref": func(a, b awaitstore.Condition) bool {
		return strings.TrimSpace(a.Root) == strings.TrimSpace(b.Root) && strings.TrimSpace(a.Ref) == strings.TrimSpace(b.Ref)
	},
	"file_change": func(a, b awaitstore.Condition) bool {
		c := path.Clean(strings.TrimSpace(a.Path))
		t := path.Clean(strings.TrimSpace(b.Path))
		return strings.TrimSpace(a.Root) == strings.TrimSpace(b.Root) && (c == "." || c == "" || c == t || strings.HasPrefix(t, c+"/"))
	},
}

func (e *StandingEngine) LookupChatProvenance(ctx context.Context, sessionID string) (StandingChatProvenance, bool, bool, error) {
	if e == nil || !e.store.Configured() || strings.TrimSpace(sessionID) == "" {
		return StandingChatProvenance{}, false, false, nil
	}
	var prov StandingChatProvenance
	var createdStr string
	var existsInt int
	err := e.store.db.QueryRowContext(ctx, `SELECT p.session_id, p.project_id, p.watch_id, p.watch_name, p.run_id, p.created_at,
		EXISTS (SELECT 1 FROM watch_registrations wr WHERE wr.watch_id = p.watch_id AND wr.owner_kind = 'person')
		FROM standing_watch_chat_provenance p WHERE p.session_id = ?`, strings.TrimSpace(sessionID)).Scan(
		&prov.SessionID, &prov.ProjectID, &prov.WatchID, &prov.WatchName, &prov.RunID, &createdStr, &existsInt)
	if errors.Is(err, sql.ErrNoRows) {
		return StandingChatProvenance{}, false, false, nil
	}
	if err != nil {
		return StandingChatProvenance{}, false, false, err
	}
	if parsed, pErr := time.Parse(time.RFC3339Nano, createdStr); pErr == nil {
		prov.RecordedAt = parsed.UTC()
	}
	return prov, true, existsInt == 1, nil
}

func (e *StandingEngine) ActiveRunSpend(ctx context.Context, sessionID string) (cost.RunSpend, error) {
	if e == nil || !e.store.Configured() {
		return cost.RunSpend{}, cost.ErrWatchAccounting
	}
	return cost.ActiveWatchSpend(ctx, e.store.db, sessionID)
}

func (e *StandingEngine) ListRuns(ctx context.Context, projectID, watchID, afterRunID string, limit int) ([]WatchRun, string, error) {
	if e == nil || !e.store.Configured() {
		return nil, "", nil
	}
	if _, err := e.Get(ctx, projectID, watchID); err != nil {
		return nil, "", err
	}
	if limit <= 0 || limit > 50 {
		limit = 50
	}
	query := watchRunSelect + " WHERE watch_id=? AND project_id=?"
	args := []any{strings.TrimSpace(watchID), strings.TrimSpace(projectID)}
	if strings.TrimSpace(afterRunID) != "" {
		var boundary string
		err := e.store.db.QueryRowContext(ctx, "SELECT "+historyKey+" FROM watch_runs WHERE run_id=? AND watch_id=? AND project_id=?", afterRunID, watchID, projectID).Scan(&boundary)
		if errors.Is(err, sql.ErrNoRows) {
			return nil, "", invalidField("cursor", "cursor does not identify a run of this watch")
		}
		if err != nil {
			return nil, "", err
		}
		query += " AND " + historyKey + " < ?"
		args = append(args, boundary)
	}
	query += " ORDER BY " + historyKey + " DESC LIMIT ?"
	args = append(args, limit+1)
	rows, err := e.store.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, "", err
	}
	defer func() { _ = rows.Close() }()
	var out []WatchRun
	for rows.Next() {
		r, sErr := scanWatchRun(rows)
		if sErr != nil {
			return nil, "", sErr
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, "", err
	}
	nextCursor := ""
	if len(out) > limit {
		nextCursor = out[limit-1].RunID
		out = out[:limit]
	}
	return out, nextCursor, nil
}
