package processrelations

import (
	"context"
	"sync"

	"github.com/lycaon/lycaon/internal/bgprocess"
	"github.com/lycaon/lycaon/internal/processruns"
	"github.com/lycaon/lycaon/internal/recordrelations"
)

// look is what one statement knows of the session's commands. SQLite reads the
// relations of a statement one after the other, in an order it chooses, while
// the commands go on. So every relation reads this one view: a command that ends
// later still runs for the whole statement.
type look struct {
	tasks   []processruns.Task
	details []processruns.Details
	// live has the commands this host held a job of.
	live map[string]processruns.Live
	// confinements is what the held commands reached and were refused.
	confinements   []bgprocess.TaskConfinement
	confinementErr error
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
	var seen look
	err := s.Snapshot(ctx, func(at processruns.Moment) (err error) {
		seen.live, seen.output = at.Live[s.SessionID], at.Output[s.SessionID]
		if seen.tasks, err = processruns.Tasks(ctx, at, s.SessionID, ""); err != nil {
			return err
		}
		seen.details, err = processruns.ReadDetails(ctx, at, s.SessionID)
		return err
	})
	if err != nil {
		return look{}, err
	}
	// What a command writes, reaches or is refused is whole before its end can be
	// seen, so these follow the ends.
	seen.confinements, seen.confinementErr = s.Jobs.Output.Confinements(ctx, s.SessionID)
	// A running command's number is that of the rows read here.
	for i := range seen.details {
		if d := &seen.details[i]; d.EndedAt == nil {
			for _, job := range seen.confinements {
				if job.TaskID == d.ID {
					d.Refusals = job.Refusals
				}
			}
		}
	}
	s.scope, s.seen = scope, seen
	return seen, nil
}
