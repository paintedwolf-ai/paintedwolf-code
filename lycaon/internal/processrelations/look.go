package processrelations

import (
	"context"
	"database/sql"
	"sync"

	"github.com/lycaon/lycaon/internal/processruns"
	"github.com/lycaon/lycaon/internal/recordrelations"
)

// look is what one statement knows of the session's commands. SQLite reads the
// relations of a statement one after the other, in an order it chooses, while
// the commands go on. So every relation takes the ends and the last output from
// here: a command that ends later still runs for the whole statement.
type look struct {
	details []processruns.Details
	// output is the number of the last output the statement reads.
	output uint64
}

// source shares one look among the relations of a statement.
type source struct {
	Source

	mu    sync.Mutex
	scope *recordrelations.StatementScope
	seen  look
}

// look returns the statement's view, taken when its first relation is read. A
// read outside a statement takes its own.
func (s *source) look(ctx context.Context) (look, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	scope := recordrelations.StatementScopeFrom(ctx)
	if scope != nil && s.scope == scope {
		return s.seen, nil
	}
	s.Jobs.Output.RecordOwedEnds(ctx)
	live, now := s.Jobs.LiveRuns(s.SessionID)
	var seen look
	err := s.Snapshot(ctx, func(tx *sql.Tx) (err error) {
		seen.details, err = processruns.ReadDetails(ctx, tx, s.SessionID, live, now)
		return err
	})
	if err != nil {
		return look{}, err
	}
	// A command's output is whole before its end can be seen, so the number
	// follows the ends.
	seen.output = s.Jobs.Output.LastNumber(s.SessionID)
	s.scope, s.seen = scope, seen
	return seen, nil
}
