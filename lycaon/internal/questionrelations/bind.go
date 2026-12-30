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

	"github.com/lycaon/lycaon/internal/recordrelations"
)

// ErrGuardUnavailable is returned when an authoritative host guard fact
// (such as WorkerCycleIsIdle or pending user input) is unavailable. A missing
// authority never fabricates a met requirement.
var ErrGuardUnavailable = errors.New("questionrelations: authoritative guard fact unavailable")

// ErrGuardUndecided is returned by a guard whose records are readable but do not
// settle the answer. The requirement then reads as unknown.
var ErrGuardUndecided = errors.New("questionrelations: the host cannot tell yet")

// GuardFacts provides the transaction-aware host guard predicates that
// requirement readers evaluate inside the read snapshot.
type GuardFacts struct {
	// WorkerCycleIsIdle applies the coordinator's wake rule inside tx, including
	// outcomes not delivered yet. Required for workers_idle; nil returns
	// ErrGuardUnavailable.
	WorkerCycleIsIdle func(ctx context.Context, tx *sql.Tx, sessionID string) (bool, error)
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
	Now    func() time.Time
	// DefaultZone is the host's IANA zone name, for calendar reads that name no
	// zone. Empty means that the host does not say which zone it uses.
	DefaultZone string
	// Release, when non-nil, is invoked by BindReaders after the relation read.
	// It does nothing while Tx belongs to the statement.
	Release func()
}

func (rc ReaderContext) release() {
	if rc.Release != nil {
		rc.Release()
	}
}

func (rc ReaderContext) nowUTC() time.Time {
	if rc.Now != nil {
		return rc.Now().UTC()
	}
	return time.Now().UTC()
}

func (rc ReaderContext) sessionID() string {
	return strings.TrimSpace(rc.Reach.Topology.SessionID)
}

func (rc ReaderContext) isWorker() bool {
	return rc.Reach.Topology.IsWorker
}

// BindReaders attaches all computed question, detail, and time relation
// readers to readers using the provided factory that returns the active
// ReaderContext for the statement.
func BindReaders(readers *recordrelations.Readers, getCtx func(context.Context) (ReaderContext, error)) {
	if readers == nil || getCtx == nil {
		return
	}
	readers.Tasks = bindReader(getCtx, ReadTasks)
	readers.Events = bindReader(getCtx, ReadEvents)
	readers.EventsBounds = func(ctx context.Context) (recordrelations.Bounds, error) {
		rc, err := getCtx(ctx)
		if err != nil {
			return recordrelations.Bounds{}, err
		}
		defer rc.release()
		return ReadEventBounds(ctx, rc)
	}
	readers.Requirements = bindReader(getCtx, ReadRequirements)
	readers.WorkerDetails = bindReader(getCtx, complete(ReadWorkerDetails))
	readers.ScanDetails = bindReader(getCtx, complete(ReadScanDetails))
	readers.DecisionDetails = bindReader(getCtx, complete(ReadDecisionDetails))
	readers.Elapsed = bindReader(getCtx, complete(func(context.Context, ReaderContext, recordrelations.Request) ([]recordrelations.ElapsedRow, error) {
		return ReadElapsed(), nil
	}))
	readers.Calendar = bindReader(getCtx, complete(func(_ context.Context, rc ReaderContext, req recordrelations.Request) ([]recordrelations.CalendarRow, error) {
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
	getCtx func(context.Context) (ReaderContext, error), read relationReader[R],
) func(context.Context, recordrelations.Request) ([]R, []recordrelations.Incomplete, error) {
	return func(ctx context.Context, req recordrelations.Request) ([]R, []recordrelations.Incomplete, error) {
		rc, err := getCtx(ctx)
		if err != nil {
			return nil, nil, err
		}
		defer rc.release()
		return read(ctx, rc, req)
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

func optString(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

func nullStrPtr(ns sql.NullString) *string {
	if !ns.Valid {
		return nil
	}
	v := ns.String
	return &v
}
