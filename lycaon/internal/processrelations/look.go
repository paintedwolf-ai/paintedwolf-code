package processrelations

import (
	"context"
	"database/sql"
	"sync"

	"github.com/lycaon/lycaon/internal/bgprocess"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/processruns"
	"github.com/lycaon/lycaon/internal/recordrelations"
)

// OpenSnapshot attaches live command facts to the same database read as
// other relations. Only a reader outside a read scope owns its transaction.
func OpenSnapshot(ctx context.Context, database db.Handle, jobs *bgprocess.Registry) (processruns.Moment, func(), error) {
	var owned bool
	at, err := jobs.Moment(ctx, func() (*sql.Tx, error) {
		tx, own, err := db.PinReadSnapshot(ctx, database)
		owned = own
		return tx, err
	})
	if err != nil {
		return processruns.Moment{}, nil, err
	}
	return at, func() {
		if owned {
			_ = at.Tx.Rollback()
		}
	}, nil
}

// look is what one statement knows of the session's commands. SQLite reads the
// relations of a statement one after the other, in an order it chooses, while
// the commands go on. So every relation reads this one view: a command that ends
// later still runs for the whole statement.
type look struct {
	tasks   []processruns.Task
	known   map[string]bool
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
	at, release, err := OpenSnapshot(ctx, s.Database, s.Jobs)
	if err != nil {
		return look{}, err
	}
	defer release()
	seen := look{live: at.Live[s.SessionID], output: at.Output[s.SessionID]}
	if seen.tasks, err = processruns.Tasks(ctx, at, s.SessionID, ""); err != nil {
		return look{}, err
	}
	seen.known = make(map[string]bool, len(seen.tasks))
	for _, task := range seen.tasks {
		seen.known[task.ID] = true
	}
	if seen.details, err = processruns.ReadDetails(ctx, at, s.SessionID); err != nil {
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
