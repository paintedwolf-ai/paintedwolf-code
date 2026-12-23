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

// GuardFacts provides the transaction-aware host guard predicates that
// requirement readers evaluate inside the read snapshot.
type GuardFacts struct {
	// WorkerCycleIsIdle evaluates the authoritative worker-cycle idle fact
	// inside tx (including pending terminal outcome deliveries). Required for
	// workers_idle; nil returns ErrGuardUnavailable.
	WorkerCycleIsIdle func(ctx context.Context, tx *sql.Tx, sessionID string) (bool, error)
	// ResultCarriesOn reports, inside tx, whether the worker of each finished
	// job works on by itself, so nothing waits on that result. A job absent
	// from the answer has not finished. Required for worker tasks; nil returns
	// ErrGuardUnavailable.
	ResultCarriesOn func(ctx context.Context, tx *sql.Tx, jobIDs []string) (map[string]bool, error)
	// HasPendingUserInput reports whether user input is waiting to be handled
	// in sessionID. Required for user_input; nil returns ErrGuardUnavailable.
	HasPendingUserInput func(ctx context.Context, sessionID string) (bool, error)
}

// ReaderContext holds the pinned authority, clock, and read transaction for
// one statement evaluation. Every kind reader runs inside Tx so rows and
// revisions come from one snapshot.
type ReaderContext struct {
	Tx     *sql.Tx
	Reach  recordrelations.Reach
	Guards GuardFacts
	Now    func() time.Time
	// ElapsedSince, when non-zero, is the subscription's stored registration
	// or last-fire instant for elapsed.ms. Zero means a one-shot read (ms = 0).
	ElapsedSince time.Time
	// DefaultZone is the resolved IANA zone name for calendar reads without a
	// zone constraint. Empty or "Local" falls back to "UTC".
	DefaultZone string
	// Release, when non-nil, is invoked by BindReaders after the relation read
	// finishes (for example to roll back a per-read read-only transaction).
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

func (rc ReaderContext) canReadKind(kind recordrelations.Kind) bool {
	return rc.Reach.AllowedKind(kind)
}

// BindReaders attaches all computed question, detail, and time relation
// readers to readers using the provided factory that returns the active
// ReaderContext for the statement.
func BindReaders(readers *recordrelations.Readers, getCtx func(context.Context) (ReaderContext, error)) {
	if readers == nil || getCtx == nil {
		return
	}
	readers.Tasks = func(ctx context.Context, req recordrelations.Request) ([]recordrelations.TasksRow, error) {
		rc, err := getCtx(ctx)
		if err != nil {
			return nil, err
		}
		defer rc.release()
		return ReadTasks(ctx, rc, req)
	}
	readers.Events = func(ctx context.Context, req recordrelations.Request) ([]recordrelations.EventsRow, error) {
		rc, err := getCtx(ctx)
		if err != nil {
			return nil, err
		}
		defer rc.release()
		return ReadEvents(ctx, rc, req)
	}
	readers.Requirements = func(ctx context.Context, req recordrelations.Request) ([]recordrelations.RequirementsRow, error) {
		rc, err := getCtx(ctx)
		if err != nil {
			return nil, err
		}
		defer rc.release()
		return ReadRequirements(ctx, rc, req)
	}
	readers.WorkerDetails = func(ctx context.Context, req recordrelations.Request) ([]recordrelations.WorkerDetailsRow, error) {
		rc, err := getCtx(ctx)
		if err != nil {
			return nil, err
		}
		defer rc.release()
		return ReadWorkerDetails(ctx, rc, req)
	}
	readers.ScanDetails = func(ctx context.Context, req recordrelations.Request) ([]recordrelations.ScanDetailsRow, error) {
		rc, err := getCtx(ctx)
		if err != nil {
			return nil, err
		}
		defer rc.release()
		return ReadScanDetails(ctx, rc, req)
	}
	readers.DecisionDetails = func(ctx context.Context, req recordrelations.Request) ([]recordrelations.DecisionDetailsRow, error) {
		rc, err := getCtx(ctx)
		if err != nil {
			return nil, err
		}
		defer rc.release()
		return ReadDecisionDetails(ctx, rc, req)
	}
	readers.Elapsed = func(ctx context.Context, req recordrelations.Request) ([]recordrelations.ElapsedRow, error) {
		rc, err := getCtx(ctx)
		if err != nil {
			return nil, err
		}
		defer rc.release()
		return ReadElapsed(rc), nil
	}
	readers.Calendar = func(ctx context.Context, req recordrelations.Request) ([]recordrelations.CalendarRow, error) {
		rc, err := getCtx(ctx)
		if err != nil {
			return nil, err
		}
		defer rc.release()
		return ReadCalendar(rc, req)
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
