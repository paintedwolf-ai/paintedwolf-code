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
	var view db.ReadSnapshot
	at, err := jobs.Moment(ctx, func() (*sql.Tx, error) {
		var err error
		view, err = db.OpenReadSnapshot(ctx, database)
		return view.Tx, err
	})
	if err != nil {
		return processruns.Moment{}, nil, err
	}
	return at, func() { _ = view.Release() }, nil
}

// look is what one statement knows of the session's commands. SQLite reads the
// relations of a statement one after the other, in an order it chooses, while
// the commands go on. So every relation reads this one view: a command that ends
// later still runs for the whole statement.
type look struct {
	tasks   []processruns.Task
	details []processruns.Details
	// confinements is what the held commands reached and were refused.
	confinements   []bgprocess.TaskConfinement
	confinementErr error
	output         bgprocess.OutputWindow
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
	var seen look
	if seen.tasks, err = processruns.Tasks(ctx, at, s.SessionID, ""); err != nil {
		return look{}, err
	}
	running := make(map[string]bool, len(seen.tasks))
	for _, task := range seen.tasks {
		running[task.ID] = task.State == processruns.TaskRunning
	}
	seen.output = s.Jobs.Output.Window(s.SessionID, running, at.Output[s.SessionID])
	if seen.details, err = processruns.ReadDetails(ctx, at, s.SessionID); err != nil {
		return look{}, err
	}
	// What a command writes, reaches or is refused is whole before its end can be
	// seen, so these follow the ends.
	seen.confinements, seen.confinementErr = s.Jobs.Output.Confinements(ctx, s.SessionID, running)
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
