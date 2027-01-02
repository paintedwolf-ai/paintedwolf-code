// Package resultdecisions keeps what a coordinator asked to do with a worker's
// changes, one row for each attempt, and what became of it.
package resultdecisions

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/recordcommits"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/timelayout"
)

// Outcome is what became of one decision.
type Outcome string

const (
	// Requested is a decision whose act has yet to run or is running.
	Requested Outcome = "requested"
	Landed    Outcome = "landed"
	Rejected  Outcome = "rejected"
	Shelved   Outcome = "shelved"
	// Conflicts is a landing that changed nothing because paths need a choice.
	Conflicts Outcome = "conflicts"
	// Refused is a decision that was not admitted. It changed nothing.
	Refused Outcome = "refused"
	// Interrupted is a decision whose act did not finish. It is not repeated.
	Interrupted Outcome = "interrupted"
)

// Relation is a relation whose rows are decisions on a worker's changes.
type Relation string

const (
	Landings   = Relation(recordrelations.Landings)
	Rejections = Relation(recordrelations.Rejections)
	Shelvings  = Relation(recordrelations.Shelvings)
)

// Request is what the coordinator asked for.
type Request struct {
	ResultID     string          `json:"overlay_id"`
	Resolutions  json.RawMessage `json:"resolutions,omitempty"`
	DroppedPaths json.RawMessage `json:"dropped_paths,omitempty"`
	Reason       string          `json:"reason,omitempty"`
	// Files are the files for which the coordinator wrote text, as they would
	// land when it asked.
	Files []recordcommits.ActFile `json:"files,omitempty"`
}

// Decision is one attempt.
type Decision struct {
	ID         string
	SessionID  string
	Relation   Relation
	Request    Request
	ToolCallID string
	Settlement
	RequestedAt string
	// SettledAt is empty while the decision is requested.
	SettledAt string
}

// Settlement is what an attempt came to.
type Settlement struct {
	Outcome Outcome
	// Code is the refusal's code, or empty.
	Code string
	// Conflicting are the paths that need a choice before the changes can land.
	Conflicting []string
	// Report is what the act says of itself, or nil.
	Report json.RawMessage
}

// Store is the durable home of decisions.
type Store struct{ queries *db.Queries }

// New binds a store to the main database.
func New(handle db.ReadHandle) *Store { return &Store{queries: db.New(handle)} }

// Add records a requested decision inside the caller's transaction.
func (s *Store) Add(ctx context.Context, tx *sql.Tx, d Decision) error {
	raw, err := json.Marshal(d.Request)
	if err != nil {
		return fmt.Errorf("encode the decision on a result: %w", err)
	}
	return s.queries.WithTx(tx).InsertResultDecision(ctx, db.InsertResultDecisionParams{
		ID: d.ID, SessionID: d.SessionID, Relation: string(d.Relation), ResultID: d.Request.ResultID,
		RequestJson: string(raw), ToolCallID: d.ToolCallID, RequestedAt: timelayout.Format(time.Now().UTC()),
	})
}

// Get reads one decision.
func (s *Store) Get(ctx context.Context, id string) (Decision, error) {
	row, err := s.queries.GetResultDecision(ctx, id)
	if err != nil {
		return Decision{}, fmt.Errorf("read the decision on a result: %w", err)
	}
	return decode(row)
}

// List reads a session's decisions of one relation, oldest first.
func (s *Store) List(ctx context.Context, sessionID string, relation Relation) ([]Decision, error) {
	rows, err := s.queries.ListResultDecisions(ctx, db.ListResultDecisionsParams{SessionID: sessionID, Relation: string(relation)})
	if err != nil {
		return nil, fmt.Errorf("list the decisions on results: %w", err)
	}
	out := make([]Decision, len(rows))
	for i, row := range rows {
		if out[i], err = decode(row); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// Settle records what a requested decision came to, once.
func (s *Store) Settle(ctx context.Context, id string, to Settlement) error {
	conflicting, err := json.Marshal(append([]string{}, to.Conflicting...))
	if err != nil {
		return fmt.Errorf("encode conflicting paths: %w", err)
	}
	n, err := s.queries.SettleResultDecision(ctx, db.SettleResultDecisionParams{
		Outcome: string(to.Outcome), Code: to.Code, ConflictingPathsJson: string(conflicting), ReportJson: string(to.Report),
		SettledAt: sql.NullString{String: timelayout.Format(time.Now().UTC()), Valid: true}, ID: id,
	})
	if err == nil && n != 1 {
		err = errors.New("the decision is settled already")
	}
	if err != nil {
		return fmt.Errorf("settle the decision on a result: %w", err)
	}
	return nil
}

// SettleLeft settles what an ended run left requested, by what the results say.
func (s *Store) SettleLeft(ctx context.Context) error { return s.settleLeft(ctx, sql.NullString{}) }

// SettleByResult settles one decision whose act ended without an answer.
func (s *Store) SettleByResult(ctx context.Context, id string) error {
	return s.settleLeft(ctx, sql.NullString{String: id, Valid: true})
}

func (s *Store) settleLeft(ctx context.Context, id sql.NullString) error {
	return s.queries.SettleLeftResultDecisions(ctx, db.SettleLeftResultDecisionsParams{
		SettledAt: sql.NullString{String: timelayout.Format(time.Now().UTC()), Valid: true}, ID: id,
	})
}

func decode(row db.ResultDecisions) (Decision, error) {
	d := Decision{
		ID: row.ID, SessionID: row.SessionID, Relation: Relation(row.Relation), ToolCallID: row.ToolCallID,
		Settlement:  Settlement{Outcome: Outcome(row.Outcome), Code: row.Code},
		RequestedAt: row.RequestedAt, SettledAt: row.SettledAt.String,
	}
	if row.ReportJson != "" {
		d.Report = json.RawMessage(row.ReportJson)
	}
	if err := errors.Join(json.Unmarshal([]byte(row.RequestJson), &d.Request), json.Unmarshal([]byte(row.ConflictingPathsJson), &d.Conflicting)); err != nil {
		return Decision{}, fmt.Errorf("read decision %s on a result: %w", row.ID, err)
	}
	return d, nil
}
