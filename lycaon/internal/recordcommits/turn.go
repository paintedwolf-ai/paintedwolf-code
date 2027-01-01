package recordcommits

import (
	"context"
	"database/sql"
	"errors"
	"slices"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/recordrelations"
)

// turnRow returns the first request that ends or parks its call's turn.
func turnRow(requests []recordrelations.WriteRequest) *recordrelations.WriteRequest {
	i := slices.IndexFunc(requests, func(r recordrelations.WriteRequest) bool { return r.Turn != recordrelations.TurnContinues })
	if i < 0 {
		return nil
	}
	return &requests[i]
}

// TurnRow returns the request of the record that ends or parks its call's turn,
// unless the request was refused.
func (r Record) TurnRow() *recordrelations.WriteRequest {
	if r.EndOutcome.Err() != nil {
		return nil
	}
	return turnRow(r.EndRequests)
}

// turnTaken reports a commit that came after the row that ends or parks the
// turn of its call.
type turnTaken struct {
	first   Record
	refused *recordrelations.RequestRefusedError
}

func (e *turnTaken) Error() string { return e.refused.Error() }
func (e *turnTaken) Unwrap() error { return e.refused }

// judgeTurn refuses requests that cannot stand with the row that ends or parks
// the call's turn: such a row is the only request of its commit, and nothing is
// written after it.
func (c *Call) judgeTurn(ctx context.Context, q *db.Queries, requests []recordrelations.WriteRequest) error {
	row := turnRow(requests)
	first, err := c.turnRecord(ctx, q)
	if err != nil {
		return err
	}
	if first != nil {
		at, code := requests[0], policycode.RecordAfterTurnEnd
		if row != nil && first.State != Settled {
			at, code = *row, policycode.RecordTurnEndRepeated
		}
		return &turnTaken{first: *first, refused: refuseTurn(at, code, string(first.EndRequests[0].Relation))}
	}
	if row != nil && len(requests) > 1 {
		other := slices.IndexFunc(requests, func(r recordrelations.WriteRequest) bool { return r.Position != row.Position })
		return refuseTurn(*row, policycode.RecordTurnEndNotAlone, string(requests[other].Relation))
	}
	return judgeAlone(requests)
}

// judgeAlone refuses a commit that holds another change beside a row whose
// effect could not be taken back with it.
func judgeAlone(requests []recordrelations.WriteRequest) error {
	if len(requests) < 2 {
		return nil
	}
	for i, r := range requests {
		if op, _ := recordrelations.OperationNamed(r.Operation); op.Alone {
			other := requests[(i+1)%len(requests)]
			return refuseTurn(r, policycode.RecordChangeNotAlone, string(other.Relation))
		}
	}
	return nil
}

func refuseTurn(at recordrelations.WriteRequest, code policycode.Code, other string) *recordrelations.RequestRefusedError {
	return &recordrelations.RequestRefusedError{Relation: at.Relation, Position: at.Position, Code: code, Data: map[string]any{
		"database_relation": string(at.Relation), "database_other_relation": other,
	}}
}

// turnRecord returns the call's commit that ends or parks its turn.
func (c *Call) turnRecord(ctx context.Context, q *db.Queries) (*Record, error) {
	rows, err := q.ListRecordCommitsForCall(ctx, db.ListRecordCommitsForCallParams{SessionID: c.sessionID, ToolCallID: c.id})
	if err != nil {
		return nil, err
	}
	for _, row := range rows {
		if r := readRecord(row); r.TurnRow() != nil {
			return &r, nil
		}
	}
	return nil, nil
}

// noteTurn tells the running call that r holds the row that ends or parks its
// turn.
func (s *Store) noteTurn(r Record) {
	row := r.TurnRow()
	if row == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if call := s.live[callKey{r.SessionID, r.ToolCallID}]; call != nil {
		call.turn = row.Relation
	}
}

// AfterTurnEnd refuses work on the databases once the call has written the row
// that ends or parks its turn.
func (c *Call) AfterTurnEnd() error {
	c.store.mu.Lock()
	defer c.store.mu.Unlock()
	call := c.store.live[callKey{c.sessionID, c.id}]
	if call == nil || call.turn == "" {
		return nil
	}
	return refuseTurn(recordrelations.WriteRequest{Relation: call.turn}, policycode.RecordAfterTurnEnd, string(call.turn))
}

// withdrawTurn takes back the first of two rows that would each end or park the
// turn, so that neither takes effect, and returns why the second was refused. A
// commit that is only written too late leaves the row as it is.
func (c *Call) withdrawTurn(ctx context.Context, cause error) error {
	var taken *turnTaken
	if !errors.As(cause, &taken) {
		return cause
	}
	if taken.refused.Code != policycode.RecordTurnEndRepeated {
		return taken.refused
	}
	ctx = context.WithoutCancel(ctx)
	defer c.store.announce()
	_, err := c.store.transact(ctx, func(q *db.Queries, _ *sql.Tx) error {
		first, found, err := fetch(ctx, q, taken.first.Key)
		if err != nil || !found || first.State == Settled {
			return err
		}
		next := first
		next.State = Settled
		next.EndOutcome = refusal(refuseTurn(first.EndRequests[0], policycode.RecordTurnEndRepeated, string(taken.refused.Relation)))
		return decide(ctx, q, first, next)
	})
	if err != nil {
		return errors.Join(ErrUncertain, taken.refused, err)
	}
	return taken.refused
}
