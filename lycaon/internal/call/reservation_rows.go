package call

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"

	"github.com/lycaon/lycaon/internal/agentpresence"
	"github.com/lycaon/lycaon/internal/recordcommits"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/tools"
)

// Presence shows which paths a worker session holds.
type Presence interface {
	WorkerReserved(ctx context.Context, sessionID string, targets []agentpresence.Target)
	WorkerReleased(ctx context.Context, sessionID string, targets []agentpresence.Target)
}

// ReservationRows applies writes to the path_reservations relation: an insert
// reserves and a delete releases.
type ReservationRows struct {
	calls    *SQLManager
	presence Presence
}

// NewReservationRows binds the relation's writes to the reservations of calls.
func NewReservationRows(calls *SQLManager, presence Presence) *ReservationRows {
	return &ReservationRows{calls: calls, presence: presence}
}

var (
	_ recordcommits.Service  = (*ReservationRows)(nil)
	_ recordcommits.Notified = (*ReservationRows)(nil)
	_ recordcommits.Preparer = ReservationRowPreparer{}
)

const (
	pathReserved = "reserved"
	// pathReservedNormalized answers a reserved row whose stored path differs
	// from the spelling the caller wrote.
	pathReservedNormalized = "reserved_normalized"
	// pathBlocked answers a row whose path another worker holds.
	pathBlocked  = "blocked"
	pathReleased = "released"
)

// ReservationRowPreparer gives the rows of one tool call the worker job that
// made the call.
type ReservationRowPreparer struct {
	Rows *ReservationRows
	Tool tools.ToolContext
}

// preparedReservation is a request with everything its row does not say.
type preparedReservation struct {
	Path      string `json:"path"`
	RawPath   string `json:"raw_path,omitempty"`
	JobID     string `json:"job_id"`
	SessionID string `json:"session_id"`
	Rel       string `json:"rel"`
	RootID    string `json:"root_id,omitempty"`
}

// reservationFacts say which root a changed path is in.
type reservationFacts struct {
	Rel    string `json:"rel"`
	RootID string `json:"root_id,omitempty"`
}

// Prepare refuses a path outside the project and a row of another job.
func (p ReservationRowPreparer) Prepare(ctx context.Context, _ recordcommits.Commit, requests []recordrelations.WriteRequest) ([]json.RawMessage, error) {
	if len(requests) == 0 {
		return nil, nil
	}
	job := strings.TrimSpace(p.Tool.Identity.WorkerJobID)
	if job == "" {
		return nil, notOwnReservation(requests[0])
	}
	session := reservationSession(p.Tool.Identity)
	scope, err := p.Rows.calls.folders(ctx, session, job)
	if err != nil {
		return nil, reservationRefusal(requests[0], err)
	}
	out := make([]json.RawMessage, len(requests))
	for i, r := range requests {
		if r.Op == recordrelations.RequestDelete && r.Before["task_id"] != job {
			return nil, notOwnReservation(r)
		}
		raw := requestedPath(r)
		file, err := scope.bind(raw)
		path := file.display
		if err != nil {
			return nil, reservationRefusal(r, err)
		}
		rawDiff := ""
		if raw != path {
			rawDiff = raw
		}
		out[i], err = json.Marshal(preparedReservation{
			Path: path, RawPath: rawDiff, JobID: job, SessionID: session, Rel: file.rel,
			RootID: file.rootID,
		})
		if err != nil {
			return nil, fmt.Errorf("encode prepared path reservation: %w", err)
		}
	}
	return out, nil
}

// reservationSession is the session whose workers share the holds.
func reservationSession(id tools.InvocationIdentity) string {
	for _, session := range []string{id.HandoffSessionID, id.ParentSessionID, id.SessionID} {
		if session = strings.TrimSpace(session); session != "" {
			return session
		}
	}
	return ""
}

func requestedPath(r recordrelations.WriteRequest) string {
	row := r.Values
	if r.Op == recordrelations.RequestDelete {
		row = r.Before
	}
	path, _ := row["path"].(string)
	return path
}

func notOwnReservation(r recordrelations.WriteRequest) error {
	return &recordrelations.RequestInvalidError{Table: string(r.Relation), Reason: string(recordrelations.ReasonNotOwnWorker), RowID: requestedPath(r)}
}

// reservationRefusal makes a decision of the reservations one about its row,
// under its own code. An error that decides nothing stays as it is.
func reservationRefusal(r recordrelations.WriteRequest, err error) error {
	for _, decided := range []error{ErrPathEscape, ErrSessionNotFound} {
		if errors.Is(err, decided) {
			return &recordrelations.RequestInvalidError{Table: string(r.Relation), Reason: decided.Error(), RowID: requestedPath(r)}
		}
	}
	return err
}

// Validate refuses a request that was never completed. Whether a path is free is
// decided when the rows are applied.
func (s *ReservationRows) Validate(_ context.Context, _ *sql.Tx, _ recordcommits.Commit, _ recordcommits.Owed, requests []recordrelations.WriteRequest) error {
	for _, r := range requests {
		if _, err := decodeReservation(r); err != nil {
			return err
		}
	}
	return nil
}

// Apply reserves the inserted paths and releases the deleted ones.
func (s *ReservationRows) Apply(ctx context.Context, tx *sql.Tx, _ recordcommits.Commit, requests []recordrelations.WriteRequest) ([]recordcommits.RowResult, error) {
	out := make([]recordcommits.RowResult, len(requests))
	for i, r := range requests {
		p, err := decodeReservation(r)
		if err != nil {
			return nil, err
		}
		result := recordcommits.RowResult{RowID: p.Path, JobID: p.JobID}
		switch r.Op {
		case recordrelations.RequestInsert:
			result.Outcome, result.Changed, err = s.reserve(ctx, tx, p)
		case recordrelations.RequestDelete:
			var released int
			released, err = s.calls.release(ctx, tx, p.SessionID, p.JobID, []reservedFile{p.file()})
			result.Outcome, result.Changed = pathReleased, released > 0
		default:
			err = fmt.Errorf("path reservation rows do not take %s", r.Op)
		}
		if err != nil {
			return nil, reservationRefusal(r, err)
		}
		if result.Facts, err = json.Marshal(reservationFacts{RootID: p.RootID, Rel: p.Rel}); err != nil {
			return nil, fmt.Errorf("encode path reservation facts: %w", err)
		}
		out[i] = result
	}
	return out, nil
}

func (s *ReservationRows) reserve(ctx context.Context, tx *sql.Tx, p preparedReservation) (outcome string, changed bool, err error) {
	result, err := s.calls.reserve(ctx, tx, p.SessionID, p.JobID, []reservedFile{p.file()})
	if err != nil {
		return "", false, err
	}
	if len(result.Blocked) > 0 {
		return pathBlocked, false, nil
	}
	outcome = pathReserved
	if p.RawPath != "" && p.RawPath != p.Path {
		outcome = pathReservedNormalized
	}
	return outcome, result.Files[0].Added, nil
}

func (p preparedReservation) file() reservedFile { return reservedFile{p.RootID, p.Rel, p.Path} }

// decodeReservation restores a prepared request and refuses a field it does not
// know, so no part of an approved request is dropped.
func decodeReservation(r recordrelations.WriteRequest) (preparedReservation, error) {
	var p preparedReservation
	dec := json.NewDecoder(bytes.NewReader(r.Prepared))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&p); err != nil {
		return p, fmt.Errorf("%w: path reservation %d: %w", recordcommits.ErrPreparedUnreadable, r.Position, err)
	}
	if p.Path == "" || p.JobID == "" || p.SessionID == "" || p.RootID == "" || p.Rel == "" {
		return p, fmt.Errorf("%w: path reservation %d is incomplete", recordcommits.ErrPreparedUnreadable, r.Position)
	}
	return p, nil
}

// Committed shows the changed paths on the worker's session, in the order of
// their rows.
func (s *ReservationRows) Committed(ctx context.Context, c recordcommits.Commit, rows []recordcommits.RowResult) {
	if s.presence == nil {
		return
	}
	for _, row := range rows {
		var facts reservationFacts
		if err := json.Unmarshal(row.Facts, &facts); err != nil {
			slog.WarnContext(ctx, "path reservation was not shown", "component", "reservation_rows", "job_id", row.JobID, "error", err)
			continue
		}
		if !row.Changed || facts.RootID == "" {
			continue
		}
		targets := []agentpresence.Target{{RootID: facts.RootID, Path: facts.Rel}}
		switch row.Outcome {
		case pathReserved, pathReservedNormalized:
			s.presence.WorkerReserved(ctx, c.SessionID, targets)
		case pathReleased:
			s.presence.WorkerReleased(ctx, c.SessionID, targets)
		}
	}
}

// The names that a person's approval rules use for each operation.
const (
	reserveRuleName = "handoff_reserve"
	releaseRuleName = "handoff_release"
)

// Act subjects each path to the approval rule for its operation.
func (*ReservationRows) Act(r recordrelations.WriteRequest) (string, map[string]any, error) {
	args := map[string]any{"paths": []any{requestedPath(r)}}
	switch r.Operation {
	case "path_reservations.reserve":
		return reserveRuleName, args, nil
	case "path_reservations.release":
		return releaseRuleName, args, nil
	default:
		return "", nil, &recordrelations.RequestInvalidError{Table: string(r.Relation), Reason: string(recordrelations.ReasonUnknownOperation)}
	}
}
