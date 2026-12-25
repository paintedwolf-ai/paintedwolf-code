package commandrun

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/lycaon/lycaon/internal/db"
)

// SQLStore keeps runners in watch_command_runners. A runner goes with its
// session.
type SQLStore struct{ DB db.Handle }

var _ Store = SQLStore{}

func (s SQLStore) Load(ctx context.Context) ([]Stored, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT rerun_key, state_json FROM watch_command_runners ORDER BY rerun_key`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var all []Stored
	for rows.Next() {
		var stored Stored
		var state []byte
		if err := rows.Scan(&stored.Key, &state); err != nil {
			return nil, err
		}
		if err := json.Unmarshal(state, &stored); err != nil {
			return nil, fmt.Errorf("read watched command %s: %w", stored.Key, err)
		}
		all = append(all, stored)
	}
	return all, rows.Err()
}

// Save keeps nothing once the session is deleted.
func (s SQLStore) Save(ctx context.Context, runner Stored) error {
	state, err := json.Marshal(runner)
	if err != nil {
		return err
	}
	_, err = s.DB.ExecContext(ctx, `
INSERT INTO watch_command_runners (rerun_key, project_id, session_id, state_json)
SELECT ?1, s.project_id, s.id, ?3 FROM sessions s WHERE s.id = ?2
ON CONFLICT (rerun_key) DO UPDATE SET state_json = excluded.state_json`, runner.Key, runner.Target.SessionID, string(state))
	return err
}

func (s SQLStore) Delete(ctx context.Context, key string) error {
	_, err := s.DB.ExecContext(ctx, `DELETE FROM watch_command_runners WHERE rerun_key = ?1`, key)
	return err
}
