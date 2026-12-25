package fileops

import (
	"context"
	"database/sql"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

// interruptedRequest stores a request that a stopped host left unfinished.
func interruptedRequest(t *testing.T) (*db.Store, Request) {
	t.Helper()
	database := testdbfixture.Open(t, "operations.db")
	testdbseed.InsertProject(t, database, "project")
	request := requestFixture()
	testutil.FailErr(t, "read owner", database.QueryRowContext(t.Context(), `SELECT id FROM people WHERE role='owner'`).Scan(&request.PersonID))
	_, _, err := NewService(NewStore(database)).Admit(t.Context(), request, false)
	testutil.FailErr(t, "admit", err)
	testutil.FailErr(t, "stop the host", NewService(NewStore(database)).Recover(t.Context(), func(context.Context, Request) (Outcome, bool, error) {
		return Outcome{}, false, nil
	}))
	return database, request
}

// Recovery settles a request as it read it. One that was retried in the
// meantime belongs to the retry, whose result is the one that is kept.
func TestRecoveryLeavesARetriedRequestToTheRetry(t *testing.T) {
	database, request := interruptedRequest(t)
	retrying := NewService(NewStore(database))
	var run *Run
	testutil.FailErr(t, "recover", NewStore(database).Recover(t.Context(), func(context.Context, Request) (Outcome, bool, error) {
		var created bool
		var err error
		run, created, err = retrying.Admit(t.Context(), request, true)
		if err == nil && !created {
			t.Error("the retry did not start")
		}
		return Outcome{}, false, err
	}))
	held, err := NewStore(database).Get(t.Context(), request.ID)
	testutil.FailErr(t, "read request", err)
	if held.State != api.SourceOperationStateQueued || !held.Cancelable {
		t.Errorf("recovery left the retried request %s, cancelable %v", held.State, held.Cancelable)
	}
	run.Execute(t.Context(), func(context.Context) Outcome { return Outcome{Status: 204} })
	held, err = NewStore(database).Get(t.Context(), request.ID)
	testutil.FailErr(t, "read result", err)
	if held.State != api.SourceOperationStateCompleted {
		t.Errorf("the retry ended as %s", held.State)
	}
}

// beforeChange runs once between a read and the change that follows it.
type beforeChange struct {
	db.Handle
	run func()
}

func (h *beforeChange) ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error) {
	if run := h.run; run != nil && strings.HasPrefix(query, "UPDATE") {
		h.run = nil
		run()
	}
	return h.Handle.ExecContext(ctx, query, args...)
}

// Of two retries of one request only one does the work. The other is told how
// the request stands.
func TestOneRetryOfARequestDoesTheWork(t *testing.T) {
	database, request := interruptedRequest(t)
	first := NewService(NewStore(database))
	handle := &beforeChange{Handle: database, run: func() {
		_, created, err := first.Admit(t.Context(), request, true)
		if err != nil || !created {
			t.Errorf("the first retry did not start: %v", err)
		}
	}}
	run, created, err := NewService(NewStore(handle)).Admit(t.Context(), request, true)
	testutil.FailErr(t, "second retry", err)
	if created {
		t.Error("both retries do the work")
	}
	if got := run.Snapshot().State; got != api.SourceOperationStateQueued {
		t.Errorf("the second retry is told %s", got)
	}
	select {
	case <-run.Done():
	default:
		t.Error("the second retry waits for work that it does not do")
	}
}
