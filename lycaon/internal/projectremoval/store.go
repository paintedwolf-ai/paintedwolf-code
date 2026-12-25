package projectremoval

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	"github.com/lycaon/lycaon/internal/db"
	wire "github.com/lycaon/lycaon/pkg/api"
)

type record struct {
	ProjectID string
	Request   string
	Result    wire.ProjectRemovalResult
	// FollowUp is nil when the removal owes nothing.
	FollowUp *FollowUp
	Settled  bool
}

// stored is the outcome as the database keeps it. Requests are answered from
// the embedded result alone.
type stored struct {
	wire.ProjectRemovalResult
	FollowUp *FollowUp `json:"follow_up,omitempty"`
}

func (r record) encode() (string, error) {
	encoded, err := json.Marshal(stored{ProjectRemovalResult: r.Result, FollowUp: r.FollowUp})
	return string(encoded), err
}

// Store retains operation identity independently of deleted project rows.
type Store struct {
	database db.Handle
}

func NewStore(database db.Handle) *Store {
	return &Store{database: database}
}

func (s *Store) read(ctx context.Context, id string) (record, bool, error) {
	var row record
	var result string
	err := s.database.QueryRowContext(ctx, `SELECT project_id, request_json, result_json, settled FROM project_removals WHERE operation_id=?`, id).Scan(&row.ProjectID, &row.Request, &result, &row.Settled)
	if errors.Is(err, sql.ErrNoRows) {
		return row, false, nil
	}
	if err != nil {
		return row, false, err
	}
	var kept stored
	err = json.Unmarshal([]byte(result), &kept)
	row.Result, row.FollowUp = kept.ProjectRemovalResult, kept.FollowUp
	return row, err == nil, err
}

func (s *Store) begin(ctx context.Context, row record) error {
	result, err := row.encode()
	if err != nil {
		return err
	}
	_, err = s.database.ExecContext(ctx, `INSERT INTO project_removals(operation_id, project_id, request_json, result_json, created_at) VALUES(?,?,?,?,?)`, row.Result.OperationID, row.ProjectID, row.Request, result, time.Now().UTC().Format(time.RFC3339Nano))
	return err
}

func (s *Store) save(ctx context.Context, row record) error {
	encoded, err := row.encode()
	if err != nil {
		return err
	}
	_, err = s.database.ExecContext(ctx, `UPDATE project_removals SET result_json=?, settled=? WHERE operation_id=?`, encoded, row.Settled, row.Result.OperationID)
	return err
}
