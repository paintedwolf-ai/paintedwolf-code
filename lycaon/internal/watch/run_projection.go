package watch

import (
	"context"
	"database/sql"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/db"
	wire "github.com/lycaon/lycaon/pkg/api"
)

// The watermark and its event roll back together. Configuration revisions
// remain optimistic-concurrency tokens and never order run transitions.
func advanceWatchSequence(ctx context.Context, tx *sql.Tx, projectID, runID string) (int64, error) {
	var next int64
	err := tx.QueryRowContext(ctx, `INSERT INTO watch_project_sequences(project_id,sequence) VALUES(?,1)
 ON CONFLICT(project_id) DO UPDATE SET sequence=sequence+1 RETURNING sequence`, projectID).Scan(&next)
	if err == nil && runID != "" {
		_, err = tx.ExecContext(ctx, `UPDATE watch_runs SET sequence=?,
 watch_name=COALESCE(NULLIF(watch_name,''),(SELECT name FROM standing_watch_settings WHERE watch_id=watch_runs.watch_id),json_extract(execution_json,'$.name'),'')
 WHERE run_id=? AND project_id=?`, next, runID, projectID)
	}
	return next, err
}

func (s *Store) ProjectWatchSequence(ctx context.Context, projectID string) (int64, error) {
	var seq int64
	err := s.db.QueryRowContext(ctx, "SELECT COALESCE((SELECT sequence FROM watch_project_sequences WHERE project_id=?),0)", projectID).Scan(&seq)
	return seq, err
}

const runIdentity = `SELECT run_id,watch_id,project_id,run_key,status,
 scheduled_for,COALESCE(session_id,''),missed_count,condition_detail_json,
`
const runDetails = ` spend_limit_usd,allow_unpriced,
 created_at,COALESCE(started_at,''),COALESCE(ended_at,''),sequence,watch_name,
 COALESCE((SELECT state FROM watch_registrations WHERE watch_id=watch_runs.watch_id),'deleted'),
 COALESCE(reserved_at,'') FROM watch_runs`

const watchRunSelect = runIdentity + " '',''," + runDetails
const executionSelect = runIdentity + " COALESCE(gate_snapshot_json,''),prompt_snapshot," + runDetails

const windowQuery = watchRunSelect + " WHERE project_id=? AND status IN ('pending','queued','running','waiting_for_owner') UNION ALL " +
	watchRunSelect + " WHERE project_id=? AND ended_at IS NOT NULL AND rtrim(ended_at,'Z')>rtrim(?,'Z')"

func recentRunOrder(a, b WatchRun) int {
	if n := b.ScheduledFor.Compare(a.ScheduledFor); n != 0 {
		return n
	}
	if n := b.CreatedAt.Compare(a.CreatedAt); n != 0 {
		return n
	}
	return strings.Compare(b.RunID, a.RunID)
}

// Stored instants use UTC RFC3339Nano. Strip Z to sort an exact second
// before any positive fraction within that second.
// The delimiter sorts before decimal fractions. One indexed expression lets SQLite seek even across timestamp ties.
const historyKey = "rtrim(scheduled_for,'Z') || '!' || rtrim(created_at,'Z') || '!' || run_id"

func readWatchRun(ctx context.Context, q db.DBTX, id string) (WatchRun, error) {
	return scanWatchRun(q.QueryRowContext(ctx, watchRunSelect+" WHERE run_id=?", strings.TrimSpace(id)))
}

func runPriority(status WatchRunStatus) int {
	switch status {
	case RunWaitingForOwner:
		return 4
	case RunRunning:
		return 3
	case RunQueued:
		return 2
	case RunPending:
		return 1
	default:
		return 0
	}
}

// ProjectRunWindow preserves outcomes even when there is no editable parent.
func ProjectRunWindow(groups map[string][]WatchRun) []wire.WatchRun {
	var out []wire.WatchRun
	for _, runs := range groups {
		for _, r := range runs {
			out = append(out, WatchRunToWire(r))
		}
	}
	slices.SortFunc(out, func(a, b wire.WatchRun) int {
		if n := b.ScheduledAt.Compare(a.ScheduledAt); n != 0 {
			return n
		}
		if n := b.CreatedAt.Compare(a.CreatedAt); n != 0 {
			return n
		}
		return strings.Compare(b.RunID, a.RunID)
	})
	return out
}
