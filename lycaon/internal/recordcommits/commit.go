package recordcommits

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"sync"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/recordrelations"
)

// Call is one tool call's use of the store. Every connection the call opens
// shares it, so end-of-call work runs once, after the last of them.
type Call struct {
	store     *Store
	sessionID string
	id        string
	principal string

	mu    sync.Mutex
	ended bool
	onEnd func(CallOutcomeNoticesResult)
}

// ErrCallRequired reports a record write that no tool call made. A record names
// the call that asked for it, so there is nothing to report such a write to.
var ErrCallRequired = errors.New("a record write needs a tool call")

// Begin opens a call. Its end-of-call requests wait for End.
func (s *Store) Begin(sessionID, toolCallID, principal string) *Call {
	s.mu.Lock()
	key := callKey{sessionID, toolCallID}
	if s.live[key] == nil {
		s.live[key] = &liveCall{positions: map[string]int64{}}
	}
	s.live[key].users++
	s.mu.Unlock()
	return &Call{store: s, sessionID: sessionID, id: toolCallID, principal: principal}
}

func (c *Call) next(operationID string) (Commit, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.sessionID == "" || c.id == "" || operationID == "" || c.ended {
		return Commit{}, ErrCallRequired
	}
	c.store.mu.Lock()
	defer c.store.mu.Unlock()
	call := c.store.live[callKey{c.sessionID, c.id}]
	if call == nil {
		return Commit{}, ErrCallRequired
	}
	call.wrote = true
	call.positions[operationID]++
	return Commit{Key: Key{c.sessionID, operationID, call.positions[operationID]}, ToolCallID: c.id, Principal: c.principal}, nil
}

// Proposal is a commit whose requests are complete and wait for approval. The
// rows that are approved are the rows that the store applies.
type Proposal struct {
	commit   Commit
	requests []recordrelations.WriteRequest
	admit    Admission
	// waited means that time passed since the requests were settled.
	waited bool
}

// Answered notes the approval that a person resolved and returns the requests,
// prepared again for the state the host is in by then.
type Answered func(ctx context.Context, approvalID string) ([]recordrelations.WriteRequest, error)

// Admission decides one commit by what the host's state is now. The store asks
// it before the commit and again after any wait, so it keeps what a person has
// already answered. A typed refusal refuses the commit.
type Admission struct {
	// Screen rewrites the text of the requests in place before anything else
	// reads them: a check, a service, a card or the store.
	Screen func(ctx context.Context, requests []recordrelations.WriteRequest) error
	// Admit judges the requests and returns the preparers of their services.
	Admit func(ctx context.Context, requests []recordrelations.WriteRequest) (map[string]Preparer, error)
	// Approve reviews the prepared requests and may wait for a person. It calls
	// answered with each approval that a person resolved, and judges the requests
	// that this returns.
	Approve func(ctx context.Context, requests []recordrelations.WriteRequest, answered Answered) error
}

// Requests returns a copy of the proposal's requests for the approval to show.
func (p *Proposal) Requests() []recordrelations.WriteRequest {
	out := make([]recordrelations.WriteRequest, len(p.requests))
	for i, r := range p.requests {
		out[i] = r.Clone()
	}
	return out
}

// running fails once the call has ended or its session was stopped.
func (c *Call) running() error {
	c.store.mu.Lock()
	defer c.store.mu.Unlock()
	call := c.store.live[callKey{c.sessionID, c.id}]
	switch {
	case call == nil:
		return ErrCallRequired
	case call.stopped:
		return ErrStopped
	}
	return nil
}

// Propose gives a commit its identity and completes its requests. It runs
// outside every main transaction. A service without a preparer takes its
// requests as the statements left them.
func (c *Call) Propose(ctx context.Context, operationID string, requests []recordrelations.WriteRequest, admit Admission) (*Proposal, error) {
	commit, err := c.next(operationID)
	if err != nil {
		return nil, err
	}
	p := &Proposal{commit: commit, requests: make([]recordrelations.WriteRequest, len(requests)), admit: admit}
	for i, r := range requests {
		p.requests[i] = r.Clone()
		p.requests[i].Position = i + 1
	}
	// Nobody is asked to approve requests that the call can no longer make.
	if err := c.judgeTurn(ctx, c.store.queries, p.requests); err != nil {
		return p, c.withdrawTurn(ctx, err)
	}
	_, err = p.settle(ctx)
	return p, err
}

// settle prepares the requests and has them approved. A person takes time, so
// the requests are prepared again after each answer. It reports whether a
// person was asked.
func (p *Proposal) settle(ctx context.Context) (asked bool, err error) {
	p.waited = false
	if err := p.prepare(ctx); err != nil || p.admit.Approve == nil {
		return false, err
	}
	var changed error
	err = p.admit.Approve(ctx, p.Requests(), func(ctx context.Context, approvalID string) ([]recordrelations.WriteRequest, error) {
		p.commit.Approval, asked = approvalID, true
		if changed = p.prepare(ctx); changed != nil {
			return nil, changed
		}
		return p.Requests(), nil
	})
	if changed != nil {
		return asked, changed
	}
	return asked, err
}

// prepare screens and admits the requests and completes them for the state the
// host is in.
func (p *Proposal) prepare(ctx context.Context) error {
	if p.admit.Screen != nil {
		if err := p.admit.Screen(ctx, p.requests); err != nil {
			return err
		}
	}
	if p.admit.Admit == nil {
		return nil
	}
	preparers, err := p.admit.Admit(ctx, p.Requests())
	if err != nil {
		return err
	}
	for _, name := range servicesOf(p.requests) {
		preparer := preparers[name]
		if preparer == nil {
			continue
		}
		own := ofService(p.requests, name)
		prepared, err := preparer.Prepare(ctx, p.commit, own)
		if err != nil {
			return err
		}
		if len(prepared) != len(own) {
			return fmt.Errorf("record service %q prepared %d of %d requests", name, len(prepared), len(own))
		}
		for i, r := range own {
			p.requests[r.Position-1].Prepared = bytes.Clone(prepared[i])
		}
	}
	return nil
}

func ofService(requests []recordrelations.WriteRequest, name string) []recordrelations.WriteRequest {
	var own []recordrelations.WriteRequest
	for _, r := range requests {
		if r.Service == name {
			own = append(own, r.Clone())
		}
	}
	return own
}

// Commit applies a proposal that changed no root. A refusal rolls everything
// back and leaves no record.
func (c *Call) Commit(ctx context.Context, p *Proposal) (Record, error) {
	s := c.store
	r := newRecord(p.commit, p.requests)
	r.holder, r.fence = s.holder, 1
	leave, answered, err := s.whenFree(ctx, p, &r, func(q *db.Queries, tx *sql.Tx) error {
		if err := c.running(); err != nil {
			return err
		}
		if err := c.judgeTurn(ctx, q, r.requests()); err != nil {
			return err
		}
		if err := s.validate(ctx, tx, r.Commit, r.requests()); err != nil {
			return err
		}
		if r.commitPart {
			var err error
			if r.CommitOutcome, err = s.apply(ctx, tx, r.Commit, r.CommitRequests); err != nil {
				return err
			}
		}
		r.State = r.nextState()
		return insert(ctx, q, r)
	})
	leave()
	if answered {
		if err != nil {
			return Record{}, c.withdrawTurn(ctx, err)
		}
		s.noteTurn(r)
		s.wake(ctx, r.Commit, r.CommitRequests, r.CommitOutcome)
		return r, nil
	}
	r, err = s.answer(ctx, r, err)
	if err == nil {
		s.noteTurn(r)
		s.wake(ctx, r.Commit, r.CommitRequests, r.CommitOutcome)
	}
	return r, err
}

// answer reads the record when a commit's own answer was lost.
func (s *Store) answer(ctx context.Context, r Record, cause error) (Record, error) {
	stored, found, err := fetch(context.WithoutCancel(ctx), s.queries, r.Key)
	switch {
	case err != nil:
		return r, errors.Join(ErrUncertain, cause, err)
	case !found:
		return Record{}, cause
	}
	return stored, nil
}

// Pending is a commit whose requests are approved and whose root has not
// committed yet. It holds the gates of its services, so no stop comes between
// the root and its requests. Finish must follow, before the root's writer lease
// is released.
type Pending struct {
	store  *Store
	record Record
	leave  func()
}

// Release opens the gates. Finish does so too; a caller that may not reach
// Finish defers Release.
func (p *Pending) Release() {
	if p != nil {
		p.leave()
	}
}

// Prepare records and validates a proposal that also changes a root.
// generation is the one the root's commit creates.
func (c *Call) Prepare(ctx context.Context, p *Proposal, rootID string, generation int64) (*Pending, error) {
	s := c.store
	r := newRecord(p.commit, p.requests)
	r.State, r.RootID, r.RootGeneration, r.holder, r.fence = Prepared, rootID, generation, s.holder, 1
	leave, answered, err := s.whenFree(ctx, p, &r, func(q *db.Queries, tx *sql.Tx) error {
		if err := c.running(); err != nil {
			return err
		}
		if err := c.judgeTurn(ctx, q, r.requests()); err != nil {
			return err
		}
		if err := s.validate(ctx, tx, r.Commit, r.requests()); err != nil {
			return err
		}
		return insert(ctx, q, r)
	})
	if err == nil {
		return &Pending{store: s, record: r, leave: leave}, nil
	}
	if !answered {
		// The root has not committed, so the record may only be withdrawn.
		if left := s.withdraw(ctx, r); left != nil && !errors.Is(left, errStale) {
			err = errors.Join(ErrUncertain, err, left)
		}
	}
	return nil, c.withdrawTurn(ctx, err)
}

// Finish follows the root. It applies the requests when the root committed and
// withdraws them when it did not. When the root could not answer, the record
// stays for recovery.
func (p *Pending) Finish(ctx context.Context, verdict RootVerdict) (Record, error) {
	ctx = context.WithoutCancel(ctx)
	defer p.leave()
	switch verdict {
	case RootCommitted:
		r, err := p.store.decideCommit(ctx, p.record, p.leave)
		if err != nil {
			return p.record, errors.Join(ErrUncertain, err)
		}
		p.store.noteTurn(r)
		return r, nil
	case RootUntouched:
		if err := p.store.withdraw(ctx, p.record); err != nil {
			return p.record, errors.Join(ErrUncertain, err)
		}
		return Record{}, nil
	default:
		return p.record, ErrUncertain
	}
}

func (s *Store) withdraw(ctx context.Context, r Record) error {
	defer s.announce()
	return one(s.queries.DeletePreparedRecordCommit(context.WithoutCancel(ctx), db.DeletePreparedRecordCommitParams{
		SessionID: r.SessionID, OperationID: r.OperationID, Position: r.Position, Fence: r.fence,
	}))
}

// End settles the work the tool call left for its end, once its last user has
// ended, and returns what became of it.
func (c *Call) End(ctx context.Context) ([]Record, error) {
	c.mu.Lock()
	ended := c.ended
	c.ended = true
	c.mu.Unlock()
	if ended {
		return nil, nil
	}
	s, key := c.store, callKey{c.sessionID, c.id}
	s.mu.Lock()
	call := s.live[key]
	if call.users > 1 {
		call.users--
		s.mu.Unlock()
		return nil, nil
	}
	wrote := call.wrote
	s.mu.Unlock()
	// The call stays live while it settles, so recovery leaves it alone.
	defer func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		if call.users--; call.users == 0 {
			delete(s.live, key)
		}
	}()
	if !wrote {
		return nil, nil
	}
	ctx = context.WithoutCancel(ctx)
	rows, err := s.queries.ListRecordCommitsForCall(ctx, db.ListRecordCommitsForCallParams{SessionID: c.sessionID, ToolCallID: c.id})
	if err != nil {
		c.notifyEnd(CallOutcomeNoticesResult{State: OutcomeNoticesUnknown})
		return nil, errors.Join(ErrUncertain, err)
	}
	var out []Record
	var all []Record
	var errs []error
	for _, row := range rows {
		r := readRecord(row)
		if r.State == Committed && r.holder == s.holder {
			settled, err := s.decideEnd(ctx, r)
			if err != nil {
				errs = append(errs, ErrUncertain, err)
				settled = r
			}
			out = append(out, settled)
			all = append(all, settled)
			continue
		}
		all = append(all, r)
	}
	c.notifyEnd(collectOutcomeNotices(all))
	return out, errors.Join(errs...)
}

// part is one half of a record: how it is settled and where its outcome goes.
type part struct {
	check, apply []recordrelations.WriteRequest
	// leave opens gates that are already held. Without it the part takes them.
	leave func()
	// endsAtStop means a stop of the session refuses the part.
	endsAtStop bool
	// place records the outcome and moves the record on. A record without this
	// half places no outcome.
	place   func(next *Record, outcome *Outcome)
	outcome func(Record) *Outcome
}

// decideCommit applies a prepared record's commit part and records the outcome,
// in one transaction. leave opens the gates that a live commit holds. Recovery
// holds none and passes nil.
func (s *Store) decideCommit(ctx context.Context, r Record, leave func()) (Record, error) {
	return s.decidePart(ctx, r, part{
		check: r.requests(), apply: r.CommitRequests, leave: leave, endsAtStop: s.gated(r.CommitRequests),
		place: func(next *Record, outcome *Outcome) {
			next.CommitOutcome = outcome
			if outcome != nil && outcome.Status == StatusRefused && r.endPart {
				next.EndOutcome = &Outcome{Status: StatusRefused, Relation: outcome.Relation, Reason: reasonCommitRefused}
			}
			next.State = next.nextState()
		},
		outcome: func(r Record) *Outcome { return r.CommitOutcome },
	})
}

// decideEnd applies a committed record's end part in the same way.
func (s *Store) decideEnd(ctx context.Context, r Record) (Record, error) {
	return s.decidePart(ctx, r, part{
		check: r.EndRequests, apply: r.EndRequests, endsAtStop: true,
		place: func(next *Record, outcome *Outcome) {
			next.EndOutcome, next.State = outcome, Settled
		},
		outcome: func(r Record) *Outcome { return r.EndOutcome },
	})
}

func (s *Store) decidePart(ctx context.Context, r Record, p part) (Record, error) {
	defer s.announce()
	var next Record
	place := func(ctx context.Context, q *db.Queries, outcome *Outcome) error {
		next = r
		next.SetAside = ""
		p.place(&next, outcome)
		return decide(ctx, q, r, next)
	}
	leave, answered := p.leave, true
	var err error
	if leave == nil {
		leave, err = s.enter(ctx, r.Commit, p.apply)
	}
	defer leave()
	if err == nil {
		answered, err = s.transact(ctx, func(q *db.Queries, tx *sql.Tx) error {
			if len(p.apply) == 0 {
				return place(ctx, q, nil)
			}
			// The session may have been stopped since r was read.
			current, found, err := fetch(ctx, q, r.Key)
			if err != nil {
				return err
			}
			if !found {
				return errStale
			}
			if current.stopped && p.endsAtStop {
				return place(ctx, q, &Outcome{Status: StatusRefused, Relation: string(p.apply[0].Relation), Reason: ReasonStopped})
			}
			outcome, err := s.settlePart(ctx, tx, r.Commit, p.check, p.apply)
			if err != nil {
				return err
			}
			return place(ctx, q, outcome)
		})
	}
	if refused := refusal(err); answered && refused != nil {
		answered, err = s.transact(ctx, func(q *db.Queries, _ *sql.Tx) error { return place(ctx, q, refused) })
	}
	if err != nil && (!answered || errors.Is(err, errStale)) {
		stored, readErr := s.answer(ctx, r, err)
		if readErr != nil {
			return r, readErr
		}
		if stored.State == r.State {
			return r, err
		}
		next, err = stored, nil
	}
	if err != nil {
		return r, err
	}
	leave()
	s.wake(ctx, r.Commit, p.apply, p.outcome(next))
	return next, nil
}

// settlePart validates and applies one part. A typed refusal undoes the part and
// becomes its outcome.
func (s *Store) settlePart(ctx context.Context, tx *sql.Tx, c Commit, check, apply []recordrelations.WriteRequest) (*Outcome, error) {
	if _, err := tx.ExecContext(ctx, "SAVEPOINT record_part"); err != nil {
		return nil, err
	}
	var outcome *Outcome
	err := s.validate(ctx, tx, c, check)
	if err == nil {
		outcome, err = s.apply(ctx, tx, c, apply)
	}
	if err != nil {
		if outcome = refusal(err); outcome == nil {
			return nil, err
		}
		if _, err := tx.ExecContext(ctx, "ROLLBACK TO record_part"); err != nil {
			return nil, err
		}
	}
	if _, err := tx.ExecContext(ctx, "RELEASE record_part"); err != nil {
		return nil, err
	}
	return outcome, nil
}

// validate shows each service all of its requests in the commit, in order.
func (s *Store) validate(ctx context.Context, tx *sql.Tx, c Commit, requests []recordrelations.WriteRequest) error {
	rows, err := s.queries.WithTx(tx).ListUnsettledRecordCommits(ctx, c.SessionID)
	if err != nil {
		return err
	}
	var earlier []Record
	for _, row := range rows {
		r := readRecord(row)
		if r.Key == c.Key {
			break
		}
		earlier = append(earlier, r)
	}
	for _, name := range servicesOf(requests) {
		service := s.services[name]
		if service == nil {
			return &ServiceError{Service: name}
		}
		if err := service.Validate(ctx, tx, c, s.owedBy(earlier, name), ofService(requests, name)); err != nil {
			return err
		}
	}
	return nil
}

// owedBy collects what records have yet to apply through a service. What a stop
// of the session already refused is not owed, nor what waits on a root whose
// history is gone.
func (s *Store) owedBy(records []Record, service string) Owed {
	var out Owed
	for _, r := range records {
		if r.SetAside == RootWasReplaced {
			continue
		}
		if r.unreadable || r.SetAside == RequestsUnreadable {
			out.Unreadable = true
			continue
		}
		if r.State == Prepared && !(r.stopped && s.gated(r.CommitRequests)) {
			out.Requests = append(out.Requests, ofService(r.CommitRequests, service)...)
		}
		if !r.stopped {
			out.Requests = append(out.Requests, ofService(r.EndRequests, service)...)
		}
	}
	return out
}

// apply keeps statement order across services. An exclusive service gets all of
// its requests when the first is due.
func (s *Store) apply(ctx context.Context, tx *sql.Tx, c Commit, requests []recordrelations.WriteRequest) (*Outcome, error) {
	out := &Outcome{Status: StatusUnchanged, Rows: make([]RowResult, len(requests))}
	applied := make([]bool, len(requests))
	for start := range requests {
		if applied[start] {
			continue
		}
		name := requests[start].Service
		service := s.services[name]
		if service == nil {
			return nil, &ServiceError{Service: name}
		}
		_, whole := service.(Exclusive)
		var run []recordrelations.WriteRequest
		var at []int
		for i := start; i < len(requests); i++ {
			if requests[i].Service == name {
				run, at = append(run, requests[i].Clone()), append(at, i)
			} else if !whole {
				break
			}
		}
		rows, err := service.Apply(ctx, tx, c, run)
		if err != nil {
			return nil, err
		}
		if len(rows) != len(run) {
			return nil, fmt.Errorf("record service %q answered %d of %d requests", name, len(rows), len(run))
		}
		for i, row := range rows {
			row.Relation = run[i].Relation
			if row.Changed {
				out.Status = StatusApplied
			}
			out.Rows[at[i]], applied[at[i]] = row, true
		}
	}
	return out, nil
}

func servicesOf(requests []recordrelations.WriteRequest) []string {
	var names []string
	for _, r := range requests {
		if !slices.Contains(names, r.Service) {
			names = append(names, r.Service)
		}
	}
	return names
}

// whenFree runs fn in a transaction that found no earlier commit holding the
// same services in this session. A held commit waits outside the transaction for
// a record to move and then looks again. HoldWait is only its deadline, and the
// time that a person takes to answer does not count toward it. Each attempt
// takes the gates of the commit part and opens them before it waits. On success
// they stay closed until the caller calls leave.
//
// Requests that waited for a record are settled again before the attempt, so
// nothing is applied by what was true before the wait.
func (s *Store) whenFree(ctx context.Context, p *Proposal, r *Record, fn func(q *db.Queries, tx *sql.Tx) error) (leave func(), answered bool, err error) {
	services := servicesOf(r.requests())
	expired, stop := s.after(HoldWait)
	defer func() { stop() }()
	for {
		moved := s.movement()
		if p.waited {
			asked, err := p.settle(ctx)
			if err != nil {
				return func() {}, true, err
			}
			if asked {
				stop()
				expired, stop = s.after(HoldWait)
			}
			r.Approval = p.commit.Approval
			r.place(p.requests)
		}
		leave, answered, err = s.attempt(ctx, *r, func(q *db.Queries, tx *sql.Tx) error {
			if _, found, err := fetch(ctx, q, r.Key); err != nil {
				return err
			} else if found {
				return ErrOperationConflict
			}
			rows, err := q.ListUnsettledRecordCommits(ctx, r.SessionID)
			if err != nil {
				return err
			}
			for _, row := range rows {
				if other := readRecord(row); other.holds(services) {
					return ErrHeld
				}
			}
			return fn(q, tx)
		})
		if !errors.Is(err, ErrHeld) {
			return leave, answered, err
		}
		select {
		case <-moved:
		case <-expired:
			return leave, true, ErrHeld
		case <-ctx.Done():
			return leave, true, ctx.Err()
		}
		p.waited = true
	}
}

// attempt runs fn in one transaction behind the gates of r's commit part, and
// keeps them closed when it succeeds.
func (s *Store) attempt(ctx context.Context, r Record, fn func(q *db.Queries, tx *sql.Tx) error) (leave func(), answered bool, err error) {
	leave, err = s.enter(ctx, r.Commit, r.CommitRequests)
	if err != nil {
		return leave, true, err
	}
	keep := false
	defer func() {
		if !keep {
			leave()
		}
	}()
	answered, err = s.transact(ctx, fn)
	keep = err == nil
	return leave, answered, err
}

// holds reports whether r keeps other commits away from services. A record that
// was set aside does not: its requests are validated again when it settles.
func (r Record) holds(services []string) bool {
	return r.State == Prepared && r.SetAside == "" && slices.ContainsFunc(servicesOf(r.requests()), func(name string) bool {
		return slices.Contains(services, name)
	})
}
