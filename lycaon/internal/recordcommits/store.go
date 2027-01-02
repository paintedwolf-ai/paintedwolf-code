// Package recordcommits applies the record requests of a SQL commit exactly
// once and keeps what became of them.
//
// A commit that changes only session records is one main-database transaction.
// A commit that also changes a root, or that asks for work at the end of the
// call, leaves a record between its steps, and recovery finishes it from there.
//
// Lock order is the root's writer lease, then a service's gate, then its hold on
// the session's rows, then the main database, in every path including recovery.
// A commit that changes a root keeps gate and hold until its requests are
// settled. Nothing here waits for another commit while it holds a gate or a
// main-database transaction.
package recordcommits

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/timelayout"
)

// HoldWait bounds how long a commit waits for an earlier one that has approved
// requests against the same service and has not finished.
const HoldWait = 5 * time.Second

// Service owns the rows of one or more writable relations. Validate and Apply run
// inside the store's transaction, and the store writes the outcome in the same
// transaction. A typed refusal (recordrelations.RequestInvalidError,
// HostOwnedError or RequestRefusedError) is a decision about the request. Any
// other error decides nothing.
//
// A request that was prepared carries its complete form. Validate and Apply may
// find that something changed since and refuse, and neither works it out again.
//
// A service with an effect outside the main database records the intent through
// tx, keyed on the commit, and delivers it afterwards.
type Service interface {
	// Act says what a person's approval rules judge a request as.
	Act(r recordrelations.WriteRequest) (Act, error)
	// Validate checks requests in statement order without changing a row. owed is
	// what the session's earlier commits have yet to apply through this service.
	Validate(ctx context.Context, tx *sql.Tx, c Commit, owed Owed, requests []recordrelations.WriteRequest) error
	// Apply changes the rows and returns one result for each request, in order.
	Apply(ctx context.Context, tx *sql.Tx, c Commit, requests []recordrelations.WriteRequest) ([]RowResult, error)
}

// Act is what a person's rules judge a request by. An answer holds for an equal act.
type Act struct {
	// Args say what the act does.
	Args map[string]any
	// Files are the files that the request reads or changes.
	Files []ActFile
}

// ActFile is one file of an act.
type ActFile struct {
	Path  string
	Write bool
	// Change is what a write does to the content, where the service has prepared
	// it. The person sees it, and an answer holds for this content alone.
	Change *ContentChange
}

// ContentChange is the whole content of a file before and after a write.
type ContentChange struct {
	Before []byte
	// Exists tells an empty file from an absent one.
	Exists bool
	// Size and SHA256 describe a file that is too large for Before. They are
	// empty where Before is the whole content.
	Size   int64
	SHA256 string
	After  []byte
}

// Owed is what earlier commits of a session still ask of one service.
type Owed struct {
	// Requests are in commit order.
	Requests []recordrelations.WriteRequest
	// Unreadable means that an earlier commit is owed whose requests cannot be
	// read, so Requests may be missing some.
	Unreadable bool
}

// Preparer completes requests, before they are approved and again after any wait
// before they are applied, so only the last form counts. It belongs to the
// tool call, whose session, mode and workspace decide what a request means.
type Preparer interface {
	// Prepare returns the complete form of each request, in order, and changes
	// nothing. A typed refusal refuses the whole commit.
	Prepare(ctx context.Context, c Commit, requests []recordrelations.WriteRequest) ([]json.RawMessage, error)
}

// Gated is a Service whose rows start work that a stop of the session ends.
// Enter takes the gate that such a stop closes, and may check what a main
// transaction cannot read. The store holds it from before the first change until
// the requests are settled, never while a commit waits or a person decides, and
// calls the service inside it, so the service must not take it again. A typed
// refusal decides the requests.
type Gated interface {
	Enter(ctx context.Context, c Commit, requests []recordrelations.WriteRequest) (leave func(), err error)
}

// Reserving is a Service whose rows also depend on something that the main
// transaction does not guard, such as the other files of a project. Reserve
// takes that and checks the requests against it, outside the transaction. The
// store holds it from before the first change until the requests are settled,
// and calls the service inside it, so the service must not take it again. A stop
// of the session does not end it. A typed refusal decides the requests.
type Reserving interface {
	Reserve(ctx context.Context, c Commit, requests []recordrelations.WriteRequest) (release func(), err error)
}

// Exclusive is a Service that judges a commit by the rows it leaves. Apply gets
// all of the service's requests in the commit at once, at the place of the first.
//
// Hold keeps every other writer of the session's rows waiting. The store takes
// it after the gates, for as long as it holds them, so that no writer comes
// between a root and the requests that belong to it. The service must not take it
// again.
type Exclusive interface {
	Hold(ctx context.Context, sessionID string) (release func(), err error)
}

// Notified is a Service that wakes what works on its rows once they are
// committed. A wake may be lost, so what is owed is a fact Apply wrote, and its
// owner picks it up again.
type Notified interface {
	Committed(ctx context.Context, c Commit, rows []RowResult)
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
	// Approval is the approval a person resolved for the commit. It is empty when
	// the rules asked nobody.
	Approval string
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
	// positions counts the commits of each operation, across every user.
	positions map[string]int64
	// wrote means the call has records for End to look at.
	wrote bool
	// stopped means the session was stopped while the call ran.
	stopped bool
	// turn is the relation of the row that ends or parks the call's turn.
	turn recordrelations.Name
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
	services := maps.Clone(opts.Services)
	if services == nil {
		services = map[string]Service{}
	}
	return &Store{
		db: handle, queries: queries, services: services, roots: opts.Roots, after: after,
		holder: uuid.NewString(), live: map[callKey]*liveCall{}, moved: make(chan struct{}),
	}
}

// Bind adds the service that applies a relation's writes. It belongs to the
// host's assembly, before anything commits or recovers.
func (s *Store) Bind(name string, service Service) error {
	if name == "" || service == nil {
		return errors.New("a record service needs a name")
	}
	if _, bound := s.services[name]; bound {
		return fmt.Errorf("record service %s is bound twice", name)
	}
	s.services[name] = service
	return nil
}

// Services returns the names of the bound services, sorted.
func (s *Store) Services() []string { return slices.Sorted(maps.Keys(s.services)) }

// Serves reports whether the service of that name is bound.
func (s *Store) Serves(name string) bool { return s.services[name] != nil }

// Act returns what approval rules judge a request by. Only a request whose
// operation is declared as unjudged has none.
func (s *Store) Act(r recordrelations.WriteRequest) (Act, error) {
	service, ok := s.services[r.Service]
	if !ok {
		return Act{}, &ServiceError{Service: r.Service}
	}
	act, err := service.Act(r)
	if err == nil && act.Args == nil {
		err = fmt.Errorf("the service of %s does not say what the act is", r.Operation)
	}
	return act, err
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

// ErrStopped reports a commit of a call whose session was stopped. Nothing was
// applied.
var ErrStopped = errors.New("the session was stopped during this call")

// ErrPreparedUnreadable reports a prepared value that this version of its
// service cannot read. The record is set aside and never worked out again.
var ErrPreparedUnreadable = errors.New("prepared record request is unreadable")

// errStale reports a record another claim has taken over.
var errStale = errors.New("record commit was claimed elsewhere")

// ServiceError reports requests that name a service this host does not have.
type ServiceError struct{ Service string }

func (e *ServiceError) Error() string {
	return fmt.Sprintf("record service %q is unavailable", e.Service)
}

// enter takes the gates of the services that requests name, then what those
// services reserve. leave may be called more than once.
func (s *Store) enter(ctx context.Context, c Commit, requests []recordrelations.WriteRequest) (leave func(), err error) {
	var held []func()
	leave = func() {
		for _, release := range slices.Backward(held) {
			release()
		}
		held = nil
	}
	// One order for every commit, so two of them cannot wait for each other.
	for _, name := range slices.Sorted(slices.Values(servicesOf(requests))) {
		gated, ok := s.services[name].(Gated)
		if !ok {
			continue
		}
		release, err := gated.Enter(ctx, c, ofService(requests, name))
		if err != nil {
			leave()
			return leave, err
		}
		held = append(held, release)
	}
	for _, name := range slices.Sorted(slices.Values(servicesOf(requests))) {
		reserving, ok := s.services[name].(Reserving)
		if !ok {
			continue
		}
		release, err := reserving.Reserve(ctx, c, ofService(requests, name))
		if err != nil {
			leave()
			return leave, err
		}
		held = append(held, release)
	}
	for _, name := range slices.Sorted(slices.Values(servicesOf(requests))) {
		exclusive, ok := s.services[name].(Exclusive)
		if !ok {
			continue
		}
		release, err := exclusive.Hold(ctx, c.SessionID)
		if err != nil {
			leave()
			return leave, err
		}
		held = append(held, release)
	}
	return leave, nil
}

func (s *Store) gated(requests []recordrelations.WriteRequest) bool {
	return slices.ContainsFunc(servicesOf(requests), func(name string) bool {
		_, ok := s.services[name].(Gated)
		return ok
	})
}

// Stop keeps what the sessions' commits still owe from starting work. Calls that
// are still running commit nothing more. The fact is stored, so it also holds
// for a host that starts later.
func (s *Store) Stop(ctx context.Context, sessions []string) error {
	// The flag comes first. A commit that did not see it wrote its record before
	// the update below.
	s.mu.Lock()
	for key, call := range s.live {
		if slices.Contains(sessions, key.session) {
			call.stopped = true
		}
	}
	s.mu.Unlock()
	at := timelayout.Format(time.Now())
	_, err := s.transact(ctx, func(q *db.Queries, _ *sql.Tx) error {
		for _, id := range sessions {
			if err := q.StopRecordCommits(ctx, db.StopRecordCommitsParams{StoppedAt: at, SessionID: id}); err != nil {
				return err
			}
		}
		return nil
	})
	return err
}

// wake tells each service which of its rows changed.
func (s *Store) wake(ctx context.Context, c Commit, requests []recordrelations.WriteRequest, outcome *Outcome) {
	if outcome == nil || outcome.Status != StatusApplied || len(outcome.Rows) != len(requests) {
		return
	}
	for _, name := range servicesOf(requests) {
		service, ok := s.services[name].(Notified)
		if !ok {
			continue
		}
		var rows []RowResult
		for i, row := range outcome.Rows {
			if requests[i].Service == name && row.Changed {
				rows = append(rows, row)
			}
		}
		if len(rows) > 0 {
			service.Committed(context.WithoutCancel(ctx), c, rows)
		}
	}
}

// Refused reports whether err is a service's typed decision.
func Refused(err error) bool {
	var invalid *recordrelations.RequestInvalidError
	var owned *recordrelations.HostOwnedError
	var coded *recordrelations.RequestRefusedError
	return errors.As(err, &invalid) || errors.As(err, &owned) || errors.As(err, &coded)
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
