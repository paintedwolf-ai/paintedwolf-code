package projectremoval

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"time"

	"github.com/lycaon/lycaon/internal/db"
	wire "github.com/lycaon/lycaon/pkg/api"
)

// record is one operation as the host knows it. Requests are answered from the
// result alone.
type record struct {
	ProjectID string
	Request   string
	Result    wire.ProjectRemovalResult
	// FollowUp is nil when the removal owes nothing.
	FollowUp *FollowUp
	Settled  bool
}

// followUpField is the member of the stored outcome that holds what is owed. The
// members beside it are the result, in the form that released versions wrote.
const followUpField = "follow_up"

func (r record) encode() (string, error) {
	result, err := json.Marshal(r.Result)
	if err != nil || r.FollowUp == nil {
		return string(result), err
	}
	var members map[string]json.RawMessage
	if err := json.Unmarshal(result, &members); err != nil {
		return "", err
	}
	if members[followUpField], err = json.Marshal(r.FollowUp); err != nil {
		return "", err
	}
	encoded, err := json.Marshal(members)
	return string(encoded), err
}

func (r *record) decode(encoded string) error {
	var members map[string]json.RawMessage
	if err := json.Unmarshal([]byte(encoded), &members); err != nil {
		return err
	}
	if owed, ok := members[followUpField]; ok {
		var err error
		if r.FollowUp, err = decodeFollowUp(owed); err != nil {
			return fmt.Errorf("read what the removal owes: %w", err)
		}
	}
	return json.Unmarshal([]byte(encoded), &r.Result)
}

// decodeFollowUp refuses anything but exactly what encode writes: a member that
// was lost or that nobody knows would leave something undone without a word.
func decodeFollowUp(encoded json.RawMessage) (*FollowUp, error) {
	var owed FollowUp
	if err := json.Unmarshal(encoded, &owed); err != nil {
		return nil, err
	}
	again, err := json.Marshal(owed)
	if err != nil {
		return nil, err
	}
	var want, got any
	if err := errors.Join(json.Unmarshal(encoded, &want), json.Unmarshal(again, &got)); err != nil {
		return nil, err
	}
	if !reflect.DeepEqual(want, got) {
		return nil, errFollowUpShape
	}
	return &owed, nil
}

var errFollowUpShape = errors.New("the stored follow-up has unknown or missing members")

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
	err = row.decode(result)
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
