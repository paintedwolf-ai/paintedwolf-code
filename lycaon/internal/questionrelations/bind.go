// Package questionrelations computes, when they are read, the question relations
// (tasks, events, requirements), their detail relations and the time relations
// (elapsed, calendar). Their vocabularies belong to questionledgers.
package questionrelations

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/progress"
	"github.com/lycaon/lycaon/internal/recordrelations"
)

// ErrGuardUnavailable is returned when an authoritative host guard fact
// (such as WorkerCycle or pending user input) is unavailable. A missing
// authority never fabricates a met requirement.
var ErrGuardUnavailable = errors.New("questionrelations: authoritative guard fact unavailable")

// ErrGuardUndecided is returned by a guard whose records are readable but do not
// settle the answer. The requirement then reads as unknown.
var ErrGuardUndecided = errors.New("questionrelations: the host cannot tell yet")

// WorkerCycle is where a session's workers stand.
type WorkerCycle struct {
	// Idle holds once no worker has work left and every outcome is delivered.
	Idle bool
	// Blocked names why a worker cannot go on until its lead acts.
	Blocked string
}

// GuardFacts provides the transaction-aware host guard predicates that
// requirement readers evaluate inside the read snapshot.
type GuardFacts struct {
	// WorkerCycle applies the coordinator's wake rule inside tx, including
	// outcomes not delivered yet. Required for workers_idle; nil returns
	// ErrGuardUnavailable.
	WorkerCycle func(ctx context.Context, tx *sql.Tx, sessionID string) (WorkerCycle, error)
	// ResultCarriesOn reports, inside tx, whether the worker of each finished
	// job works on by itself, so nothing waits on that result. A job absent
	// from the answer has not finished, or its records cannot say. Required for
	// worker tasks; nil returns ErrGuardUnavailable.
	ResultCarriesOn func(ctx context.Context, tx *sql.Tx, jobIDs []string) (map[string]bool, error)
	// HasPendingUserInput reports whether user input is waiting to be handled
	// in sessionID, as tx sees it. Required for user_input; nil returns
	// ErrGuardUnavailable.
	HasPendingUserInput func(ctx context.Context, tx *sql.Tx, sessionID string) (bool, error)
}

// ReaderContext holds the pinned authority, clock, and read transaction for
// one statement evaluation. Every kind reader runs inside Tx so rows and
// revisions come from one snapshot.
type ReaderContext struct {
	Tx     *sql.Tx
	Reach  recordrelations.Reach
	Guards GuardFacts
	Clock  Clock
	// Content reads what a check is about, as this reader sees it now.
	Content progress.ContentNow
}

func (rc ReaderContext) nowUTC() time.Time {
	if rc.Clock.Now.IsZero() {
		return time.Now().UTC()
	}
	return rc.Clock.Now.UTC()
}

func (rc ReaderContext) sessionID() string {
	return strings.TrimSpace(rc.Reach.Topology.SessionID)
}

func (rc ReaderContext) isWorker() bool {
	return rc.Reach.Topology.IsWorker
}

type readScope func(context.Context, func(ReaderContext) error) error

// BindReaders runs each relation inside the statement's read scope.
func BindReaders(readers *recordrelations.Readers, within readScope) {
	if readers == nil || within == nil {
		return
	}
	readers.Tasks = bindReader(within, ReadTasks)
	readers.Events = bindReader(within, ReadEvents)
	readers.EventsBounds = func(ctx context.Context) (recordrelations.Bounds, error) {
		var bounds recordrelations.Bounds
		err := within(ctx, func(rc ReaderContext) error {
			var err error
			bounds, err = ReadEventBounds(ctx, rc)
			return err
		})
		return bounds, err
	}
	readers.Requirements = bindReader(within, ReadRequirements)
	readers.WorkerDetails = bindReader(within, complete(ReadWorkerDetails))
	readers.VerificationDetails = bindReader(within, complete(ReadVerificationDetails))
	readers.DecisionRequests = bindReader(within, complete(ReadDecisionRequests))
	readers.UserQuestions = bindReader(within, complete(ReadUserQuestions))
	// An answer is read back from the state of its request.
	readers.DecisionAnswers = bindReader(within, complete(func(context.Context, ReaderContext, recordrelations.Request) ([]recordrelations.DecisionAnswersRow, error) {
		return nil, nil
	}))
	readers.Elapsed = bindReader(within, complete(func(_ context.Context, rc ReaderContext, _ recordrelations.Request) ([]recordrelations.ElapsedRow, error) {
		return ReadElapsed(rc), nil
	}))
	readers.Calendar = bindReader(within, complete(func(_ context.Context, rc ReaderContext, req recordrelations.Request) ([]recordrelations.CalendarRow, error) {
		return ReadCalendar(rc, req)
	}))
}

type relationReader[R any] func(context.Context, ReaderContext, recordrelations.Request) ([]R, []recordrelations.Incomplete, error)

// complete adapts a reader that returns every row in scope or fails.
func complete[R any](read func(context.Context, ReaderContext, recordrelations.Request) ([]R, error)) relationReader[R] {
	return func(ctx context.Context, rc ReaderContext, req recordrelations.Request) ([]R, []recordrelations.Incomplete, error) {
		rows, err := read(ctx, rc, req)
		return rows, nil, err
	}
}

func bindReader[R any](
	within readScope, read relationReader[R],
) func(context.Context, recordrelations.Request) ([]R, []recordrelations.Incomplete, error) {
	return func(ctx context.Context, req recordrelations.Request) ([]R, []recordrelations.Incomplete, error) {
		var rows []R
		var gaps []recordrelations.Incomplete
		err := within(ctx, func(rc ReaderContext) error {
			var err error
			rows, gaps, err = read(ctx, rc, req)
			return err
		})
		return rows, gaps, err
	}
}

func stringFilter(req recordrelations.Request, col string) string {
	if req.Equal == nil {
		return ""
	}
	v, ok := req.Equal[col]
	if !ok || v == nil {
		return ""
	}
	s, ok := v.(string)
	if !ok {
		return ""
	}
	return strings.TrimSpace(s)
}

func optString[T ~string](s T) *T {
	if s == "" {
		return nil
	}
	return &s
}

func optBool(b *bool) *int64 {
	if b == nil {
		return nil
	}
	var v int64
	if *b {
		v = 1
	}
	return &v
}

func nullStrPtr(ns sql.NullString) *string {
	if !ns.Valid {
		return nil
	}
	v := ns.String
	return &v
}
