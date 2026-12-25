package watch

import (
	"context"
	"encoding/json"
	"time"
)

// closeDecisionStatus closes the question of jobID that watches show under
// handle. A cursor written before the job was kept closes by its handle alone.
// A one-shot decision can be terminal but still waiting for collection.
func closeDecisionStatus(ctx context.Context, s *Store, sessionID, watchID, handle, jobID, status string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	key := decisionStatusCursorKey(handle)
	rows, err := tx.QueryContext(ctx, `SELECT `+registrationColumns+` FROM watch_registrations
		WHERE session_id=? AND owner_kind='session' AND slot_released=0 AND (?='' OR watch_id=?)`, sessionID, watchID, watchID)
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	var targets []Registration
	for rows.Next() {
		reg, err := scanRegistration(rows)
		if err != nil {
			return err
		}
		shown := reg.Cursors[decisionJobCursorKey(handle)]
		if reg.Cursors[key] == decisionStatusOpen && (shown == "" || shown == jobID) {
			targets = append(targets, reg)
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}
	if len(targets) == 0 {
		return nil
	}
	for _, reg := range targets {
		reg.Cursors[key] = status
		raw, err := json.Marshal(reg.Cursors)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE watch_registrations SET cursors_json=?,updated_at=?,revision=revision+1 WHERE watch_id=?`, string(raw), s.clock.Now().UTC().Format(time.RFC3339Nano), reg.WatchID); err != nil {
			return err
		}
		if err := publishAgentWatchEventTx(ctx, s, tx, reg, reg.Lifecycle.Revision+1); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	NotifyEvents(s)
	return nil
}
