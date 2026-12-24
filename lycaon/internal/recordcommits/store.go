// Package recordcommits applies the record requests of a SQL commit exactly
// once and keeps what became of them.
//
// A commit that changes only session records is one main-database transaction.
// A commit that also changes a root, or that asks for work at the end of the
// call, leaves a record between its steps, and recovery finishes it from there.
//
// Lock order is the root's writer lease, then the main database, in every path
// including recovery. Nothing here waits for another commit or for a lease
// while it holds a main-database transaction.
package recordcommits

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/recordrelations"
)

// HoldWait bounds how long a commit waits for an earlier one that has approved
// requests against the same service and has not finished.
const HoldWait = 5 * time.Second

// Service owns the rows of one or more writable relations. Both methods run
// inside the store's transaction, and the store writes the outcome in the same
// transaction. A typed refusal (recordrelations.RequestInvalidError or
// HostOwnedError) is a decision about the request. Any other error decides
// nothing.
//
// A service with an effect outside the main database records the intent through
// tx, keyed on the commit, and delivers it afterwards.
type Service interface {
	// Validate checks requests in statement order without changing a row.
	Validate(ctx context.Context, tx *sql.Tx, c Commit, requests []recordrelations.WriteRequest) error
	// Apply changes the rows and returns how many it changed. Zero means the
	// rows already held what was asked for.
	Apply(ctx context.Context, tx *sql.Tx, c Commit, requests []recordrelations.WriteRequest) (int64, error)
}

// Key identifies one commit: the operation that ran the SQL and the commit's
// position within it.
type Key struct {
	SessionID   string
	OperationID string
	Position    int64
}

// Commit is the commit a service validates or applies requests for.
type Commit struct {
	Key
	ToolCallID string
	Principal  string
}

// RootVerdict is what a root's own history says about one commit.
type RootVerdict int

const (
	// RootUnknown means the root could not answer.
	RootUnknown RootVerdict = iota
	// RootCommitted means the root holds this operation's commit.
	RootCommitted
	// RootUntouched means the root's history covers the point and the commit is
	// not in it.
	RootUntouched
	// RootReplaced means the root's history does not cover the point.
	RootReplaced
)

// ErrRootBusy reports a root whose writer is live. The writer may still be
// between its root and its requests, so the record is left for a later recovery.
var ErrRootBusy = errors.New("root has a live writer")

// Roots opens the root files that records name.
type Roots interface {
	// HoldRoot takes the root's writer lease. It returns ErrRootBusy when
	// another writer has it.
	HoldRoot(ctx context.Context, sessionID, rootID string) (HeldRoot, error)
}

// HeldRoot is a root whose writer lease the caller holds.
type HeldRoot interface {
	Verdict(ctx context.Context, operationID string, generation int64) (RootVerdict, error)
	Release()
}

// After supplies a timer and its stop function.
type After func(time.Duration) (<-chan time.Time, func())

// Options bind the store to its host.
type Options struct {
	// Services are keyed by the name a relation's write declaration gives.
	Services map[string]Service
	Roots    Roots
	// After replaces the wall clock. Production leaves it nil.
	After After
}

// Store is the durable owner of record commits.
type Store struct {
	db       db.Handle
	queries  *db.Queries
	services map[string]Service
	roots    Roots
	after    After
	// holder names this host run. A record held by another run belongs to a run
	// that has ended, because one host at a time has the main database.
	holder string

	mu   sync.Mutex
	live map[callKey]*liveCall
	// moved is closed and replaced after every write that may end a hold. A write
	// whose answer was lost counts, because it may have taken effect.
	moved chan struct{}
}

type callKey struct{ session, call string }

// liveCall is one tool call that a command, or the programs it runs, still use.
type liveCall struct {
	users int
	// wrote means the call has records for End to look at.
	wrote bool
}

// New binds a store to the main database.
func New(handle db.Handle, queries *db.Queries, opts Options) *Store {
	after := opts.After
	if after == nil {
		after = func(d time.Duration) (<-chan time.Time, func()) {
			t := time.NewTimer(d)
			return t.C, func() { t.Stop() }
		}
	}
	return &Store{
		db: handle, queries: queries, services: opts.Services, roots: opts.Roots, after: after,
		holder: uuid.NewString(), live: map[callKey]*liveCall{}, moved: make(chan struct{}),
	}
}

// leaveToCall hands a record's end part to its call when that call is running.
func (s *Store) leaveToCall(session, call string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	running := s.live[callKey{session, call}]
	if running == nil {
		return false
	}
	running.wrote = true
	return true
}

func (s *Store) announce() {
	s.mu.Lock()
	defer s.mu.Unlock()
	close(s.moved)
	s.moved = make(chan struct{})
}

func (s *Store) movement() <-chan struct{} {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.moved
}

// ErrHeld reports a commit that waited for an earlier one on the same service
// and gave up. Nothing was applied.
var ErrHeld = errors.New("an earlier commit still holds these records")

// ErrOperationConflict reports an operation ID that already has a commit at the
// same position. Nothing was applied.
var ErrOperationConflict = errors.New("operation already recorded a commit here")

// ErrUncertain reports a commit whose outcome could not be read. Its record
// stays and recovery finishes it.
var ErrUncertain = errors.New("record commit outcome is not known")

// errStale reports a record another claim has taken over.
var errStale = errors.New("record commit was claimed elsewhere")

// ServiceError reports requests that name a service this host does not have.
type ServiceError struct{ Service string }

func (e *ServiceError) Error() string {
	return fmt.Sprintf("record service %q is unavailable", e.Service)
}

// Refused reports whether err is a service's typed decision.
func Refused(err error) bool {
	var invalid *recordrelations.RequestInvalidError
	var owned *recordrelations.HostOwnedError
	return errors.As(err, &invalid) || errors.As(err, &owned)
}

// transact runs fn in one transaction. answered is false when the commit was
// sent and its answer did not arrive.
func (s *Store) transact(ctx context.Context, fn func(q *db.Queries, tx *sql.Tx) error) (answered bool, err error) {
	reached := false
	err = db.InTx(ctx, s.db, s.queries, nil, func(q *db.Queries, tx *sql.Tx) error {
		if err := fn(q, tx); err != nil {
			return err
		}
		reached = true
		return nil
	})
	return err == nil || !reached, err
}
