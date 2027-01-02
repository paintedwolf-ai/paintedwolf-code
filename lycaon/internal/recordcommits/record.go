package recordcommits

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"time"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/timelayout"
	"github.com/lycaon/lycaon/pkg/api"
)

// State is how far a commit has come.
type State string

const (
	// Prepared requests are approved and wait for their root to commit.
	Prepared State = "prepared"
	// Committed requests have a decided commit part and an open end part.
	Committed State = "committed"
	// Settled commits have an outcome for every part.
	Settled State = "settled"
)

// SetAside says why recovery could not settle a record.
type SetAside string

const (
	RootUnavailable    SetAside = "root_unavailable"
	RootWasReplaced    SetAside = "root_replaced"
	ApplyUnavailable   SetAside = "apply_unavailable"
	RequestsUnreadable SetAside = "requests_unreadable"
)

// Status is what became of one part of a commit.
type Status string

const (
	StatusApplied Status = "applied"
	// Unchanged means the rows already held what was asked for.
	StatusUnchanged Status = "unchanged"
	StatusRefused   Status = "refused"
)

// RowResult is what became of one request.
type RowResult struct {
	Relation recordrelations.Name `json:"relation"`
	RowID    string               `json:"row_id,omitempty"`
	// Changed is false when the row already held what was asked for.
	Changed bool `json:"changed"`
	// Outcome, Round and JobID are the columns the host gave the row, on a
	// relation that has them.
	Outcome string `json:"outcome,omitempty"`
	Round   int64  `json:"round,omitempty"`
	JobID   string `json:"job_id,omitempty"`
	// Other is the row of somebody else that the outcome names.
	Other string `json:"other,omitempty"`
	// Facts are what else the service states about the outcome, as the relation's
	// result text reads them.
	Facts json.RawMessage `json:"facts,omitempty"`
	// ResultWorker is the state of the worker whose result the row is about.
	ResultWorker api.ResultWorkerState `json:"result_worker,omitzero"`
	// ScratchWorker names a started worker that is to write only in its own scratch.
	ScratchWorker string `json:"scratch_worker,omitempty"`
}

// Outcome is the recorded decision about one part of a commit.
type Outcome struct {
	Status Status `json:"status"`
	// Rows are the results of the part's requests, in their order.
	Rows     []RowResult `json:"rows,omitempty"`
	Relation string      `json:"relation,omitempty"`
	Reason   string      `json:"reason,omitempty"`
	RowID    string      `json:"row_id,omitempty"`
	Column   string      `json:"column,omitempty"`
	// Refused is a refusal with a policy code.
	Refused *recordrelations.RequestRefusedError `json:"refused,omitempty"`
}

// reasonCommitRefused is the end part's reason when its commit part was refused.
const reasonCommitRefused = "commit_refused"

// ReasonStopped refuses requests whose session was stopped before they settled.
const ReasonStopped = "session_stopped"

func refusal(err error) *Outcome {
	var owned *recordrelations.HostOwnedError
	if errors.As(err, &owned) {
		return &Outcome{Status: StatusRefused, Relation: owned.Table, Column: owned.Column}
	}
	var invalid *recordrelations.RequestInvalidError
	if errors.As(err, &invalid) {
		return &Outcome{Status: StatusRefused, Relation: invalid.Table, Reason: invalid.Reason, RowID: invalid.RowID}
	}
	var coded *recordrelations.RequestRefusedError
	if errors.As(err, &coded) {
		return &Outcome{Status: StatusRefused, Relation: string(coded.Relation), Refused: coded}
	}
	return nil
}

// Err returns the refusal a refused outcome records, and nil for any other.
func (o *Outcome) Err() error {
	if o == nil || o.Status != StatusRefused {
		return nil
	}
	if o.Refused != nil {
		return o.Refused
	}
	if o.Column != "" {
		return &recordrelations.HostOwnedError{Table: o.Relation, Column: o.Column}
	}
	return &recordrelations.RequestInvalidError{Table: o.Relation, Reason: o.Reason, RowID: o.RowID}
}

// Record is one commit as the main database holds it.
type Record struct {
	Commit
	State    State
	SetAside SetAside
	// CommitRequests and EndRequests keep statement order within their part.
	CommitRequests []recordrelations.WriteRequest
	EndRequests    []recordrelations.WriteRequest
	CommitOutcome  *Outcome
	EndOutcome     *Outcome
	RootID         string
	RootGeneration int64

	holder     string
	fence      int64
	unreadable bool
	// stopped means the session was stopped while the record was unsettled.
	stopped bool
	// commitPart and endPart hold even when the stored requests cannot be read.
	commitPart, endPart bool
}

// Err returns the first refusal the record holds.
func (r Record) Err() error { return errors.Join(r.CommitOutcome.Err(), r.EndOutcome.Err()) }

// Changed reports whether any part of the commit changed a row.
func (r Record) Changed() bool {
	return r.CommitOutcome != nil && r.CommitOutcome.Status == StatusApplied || r.EndOutcome != nil && r.EndOutcome.Status == StatusApplied
}

func (r Record) requests() []recordrelations.WriteRequest {
	return slices.Concat(r.CommitRequests, r.EndRequests)
}

func newRecord(c Commit, requests []recordrelations.WriteRequest) Record {
	r := Record{Commit: c}
	r.place(requests)
	return r
}

// place gives each request to the half of the record that settles it.
func (r *Record) place(requests []recordrelations.WriteRequest) {
	r.CommitRequests, r.EndRequests = nil, nil
	for _, q := range requests {
		if q.Settles == recordrelations.SettleInvocationEnd {
			r.EndRequests = append(r.EndRequests, q.Clone())
		} else {
			r.CommitRequests = append(r.CommitRequests, q.Clone())
		}
	}
	r.commitPart, r.endPart = len(r.CommitRequests) > 0, len(r.EndRequests) > 0
}

func readRecord(row db.RecordCommits) Record {
	r := Record{
		Commit: Commit{Key: Key{row.SessionID, row.OperationID, row.Position}, ToolCallID: row.ToolCallID, Principal: row.Principal, Approval: row.ApprovalID},
		State:  State(row.State), SetAside: SetAside(row.SetAside), RootID: row.RootID, RootGeneration: row.RootGeneration,
		holder: row.Holder, fence: row.Fence, commitPart: row.CommitRequests.Valid, endPart: row.EndRequests.Valid, stopped: row.StoppedAt != "",
	}
	var errs [4]error
	r.CommitRequests, errs[0] = readRequests(row.CommitRequests)
	r.EndRequests, errs[1] = readRequests(row.EndRequests)
	r.CommitOutcome, errs[2] = readOutcome(row.CommitOutcome)
	r.EndOutcome, errs[3] = readOutcome(row.EndOutcome)
	r.unreadable = errors.Join(errs[:]...) != nil
	return r
}

func readRequests(raw sql.NullString) ([]recordrelations.WriteRequest, error) {
	if !raw.Valid {
		return nil, nil
	}
	return recordrelations.DecodeRequests([]byte(raw.String))
}

func readOutcome(raw sql.NullString) (*Outcome, error) {
	if !raw.Valid {
		return nil, nil
	}
	var o Outcome
	if err := json.Unmarshal([]byte(raw.String), &o); err != nil {
		return nil, err
	}
	return &o, nil
}

func writeOutcome(o *Outcome) (sql.NullString, error) {
	if o == nil {
		return sql.NullString{}, nil
	}
	raw, err := json.Marshal(o)
	return sql.NullString{String: string(raw), Valid: true}, err
}

func writeRequests(reqs []recordrelations.WriteRequest) (sql.NullString, error) {
	if len(reqs) == 0 {
		return sql.NullString{}, nil
	}
	raw, err := recordrelations.EncodeRequests(reqs)
	return sql.NullString{String: string(raw), Valid: true}, err
}

func settledAt(state State) string {
	if state != Settled {
		return ""
	}
	return timelayout.Format(time.Now())
}

// nextState is where a record goes once its commit part is decided.
func (r Record) nextState() State {
	if r.endPart && r.EndOutcome == nil {
		return Committed
	}
	return Settled
}

func insert(ctx context.Context, q *db.Queries, r Record) error {
	params := db.InsertRecordCommitParams{
		SessionID: r.SessionID, OperationID: r.OperationID, Position: r.Position, ToolCallID: r.ToolCallID, Principal: r.Principal,
		State: string(r.State), RootID: r.RootID, RootGeneration: r.RootGeneration, Holder: r.holder,
		CreatedAt: timelayout.Format(time.Now()), SettledAt: settledAt(r.State), ApprovalID: r.Approval,
	}
	var errs [4]error
	params.CommitRequests, errs[0] = writeRequests(r.CommitRequests)
	params.EndRequests, errs[1] = writeRequests(r.EndRequests)
	params.CommitOutcome, errs[2] = writeOutcome(r.CommitOutcome)
	params.EndOutcome, errs[3] = writeOutcome(r.EndOutcome)
	if err := errors.Join(errs[:]...); err != nil {
		return err
	}
	return q.InsertRecordCommit(ctx, params)
}

// fetch reads one record. found is false when it does not exist.
func fetch(ctx context.Context, q *db.Queries, k Key) (r Record, found bool, err error) {
	row, err := q.GetRecordCommit(ctx, db.GetRecordCommitParams{SessionID: k.SessionID, OperationID: k.OperationID, Position: k.Position})
	if errors.Is(err, sql.ErrNoRows) {
		return Record{}, false, nil
	}
	if err != nil {
		return Record{}, false, err
	}
	return readRecord(row), true, nil
}

// decide moves a record on, in the transaction that applied its requests. It
// fails when the record has moved or another claim has raised the fence.
func decide(ctx context.Context, q *db.Queries, from, to Record) error {
	params := db.DecideRecordCommitParams{
		SessionID: from.SessionID, OperationID: from.OperationID, Position: from.Position,
		State: string(from.State), Fence: from.fence, NextState: string(to.State), SettledAt: settledAt(to.State),
	}
	var errs [2]error
	params.CommitOutcome, errs[0] = writeOutcome(to.CommitOutcome)
	params.EndOutcome, errs[1] = writeOutcome(to.EndOutcome)
	if err := errors.Join(errs[:]...); err != nil {
		return err
	}
	return one(q.DecideRecordCommit(ctx, params))
}

func one(n int64, err error) error {
	if err == nil && n != 1 {
		return errStale
	}
	return err
}
