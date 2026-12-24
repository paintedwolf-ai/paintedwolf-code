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

	mu        sync.Mutex
	positions map[string]int64
	ended     bool
}

// ErrCallRequired reports a record write that no tool call made. A record names
// the call that asked for it, so there is nothing to report such a write to.
var ErrCallRequired = errors.New("a record write needs a tool call")

// Begin opens a call. Its end-of-call requests wait for End.
func (s *Store) Begin(sessionID, toolCallID, principal string) *Call {
	s.mu.Lock()
	key := callKey{sessionID, toolCallID}
	if s.live[key] == nil {
		s.live[key] = &liveCall{}
	}
	s.live[key].users++
	s.mu.Unlock()
	return &Call{store: s, sessionID: sessionID, id: toolCallID, principal: principal, positions: map[string]int64{}}
}

func (c *Call) next(operationID string) (Commit, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.sessionID == "" || c.id == "" || operationID == "" || c.ended {
		return Commit{}, ErrCallRequired
	}
	c.store.mu.Lock()
	c.store.live[callKey{c.sessionID, c.id}].wrote = true
	c.store.mu.Unlock()
	c.positions[operationID]++
	return Commit{Key: Key{c.sessionID, operationID, c.positions[operationID]}, ToolCallID: c.id, Principal: c.principal}, nil
}

// Proposal is a commit whose requests are complete and wait for approval. What
// is approved is what the store applies.
type Proposal struct {
	commit   Commit
	requests []recordrelations.WriteRequest
}

// Requests returns a copy of the proposal's requests for the approval to show.
func (p *Proposal) Requests() []recordrelations.WriteRequest {
	out := make([]recordrelations.WriteRequest, len(p.requests))
	for i, r := range p.requests {
		out[i] = r.Clone()
	}
	return out
}

// Propose gives a commit its identity and completes its requests. It runs
// outside every main transaction. A service without a preparer takes its
// requests as the statements left them.
func (c *Call) Propose(ctx context.Context, operationID string, requests []recordrelations.WriteRequest, preparers map[string]Preparer) (*Proposal, error) {
	commit, err := c.next(operationID)
	if err != nil {
		return nil, err
	}
	p := &Proposal{commit: commit, requests: make([]recordrelations.WriteRequest, len(requests))}
	for i, r := range requests {
		p.requests[i] = r.Clone()
		p.requests[i].Position = i + 1
	}
	for _, name := range servicesOf(p.requests) {
		preparer := preparers[name]
		if preparer == nil {
			continue
		}
		own := ofService(p.requests, name)
		prepared, err := preparer.Prepare(ctx, commit, own)
		if err != nil {
			return nil, err
		}
		if len(prepared) != len(own) {
			return nil, fmt.Errorf("record service %q prepared %d of %d requests", name, len(prepared), len(own))
		}
		for i, r := range own {
			p.requests[r.Position-1].Prepared = bytes.Clone(prepared[i])
		}
	}
	return p, nil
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
	commit := p.commit
	s := c.store
	r := newRecord(commit, p.requests)
	r.holder, r.fence = s.holder, 1
	answered, err := s.whenFree(ctx, r, servicesOf(r.CommitRequests), func(q *db.Queries, tx *sql.Tx) error {
		if err := s.validate(ctx, tx, commit, r.requests()); err != nil {
			return err
		}
		if r.commitPart {
			var err error
			if r.CommitOutcome, err = s.apply(ctx, tx, commit, r.CommitRequests); err != nil {
				return err
			}
		}
		r.State = r.nextState()
		return insert(ctx, q, r)
	})
	if answered {
		if err != nil {
			return Record{}, err
		}
		s.wake(ctx, commit, r.CommitRequests, r.CommitOutcome)
		return r, nil
	}
	r, err = s.answer(ctx, r, err)
	if err == nil {
		s.wake(ctx, commit, r.CommitRequests, r.CommitOutcome)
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
// committed yet. Finish must follow, before the root's writer lease is
// released.
type Pending struct {
	store  *Store
	record Record
}

// Prepare records and validates a proposal that also changes a root.
// generation is the one the root's commit creates.
func (c *Call) Prepare(ctx context.Context, p *Proposal, rootID string, generation int64) (*Pending, error) {
	commit := p.commit
	s := c.store
	r := newRecord(commit, p.requests)
	r.State, r.RootID, r.RootGeneration, r.holder, r.fence = Prepared, rootID, generation, s.holder, 1
	answered, err := s.whenFree(ctx, r, nil, func(q *db.Queries, tx *sql.Tx) error {
		if err := s.validate(ctx, tx, commit, r.requests()); err != nil {
			return err
		}
		return insert(ctx, q, r)
	})
	if err == nil {
		return &Pending{store: s, record: r}, nil
	}
	if !answered {
		// The root has not committed, so the record may only be withdrawn.
		if left := s.withdraw(ctx, r); left != nil && !errors.Is(left, errStale) {
			err = errors.Join(ErrUncertain, err, left)
		}
	}
	return nil, err
}

// Finish follows the root. It applies the requests when the root committed and
// withdraws them when it did not. When the root could not answer, the record
// stays for recovery.
func (p *Pending) Finish(ctx context.Context, verdict RootVerdict) (Record, error) {
	ctx = context.WithoutCancel(ctx)
	switch verdict {
	case RootCommitted:
		r, err := p.store.decideCommit(ctx, p.record)
		if err != nil {
			return p.record, errors.Join(ErrUncertain, err)
		}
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
		return nil, errors.Join(ErrUncertain, err)
	}
	var out []Record
	var errs []error
	for _, row := range rows {
		r := readRecord(row)
		if r.State != Committed || r.holder != s.holder {
			continue
		}
		settled, err := s.decideEnd(ctx, r)
		if err != nil {
			errs = append(errs, ErrUncertain, err)
			settled = r
		}
		out = append(out, settled)
	}
	return out, errors.Join(errs...)
}

// decideCommit applies a prepared record's commit part and records the outcome,
// in one transaction.
func (s *Store) decideCommit(ctx context.Context, r Record) (Record, error) {
	next, err := s.decidePart(ctx, r, r.CommitRequests, func(tx *sql.Tx, next *Record) (err error) {
		if r.commitPart {
			next.CommitOutcome, err = s.settlePart(ctx, tx, r.Commit, r.requests(), r.CommitRequests)
			if err != nil {
				return err
			}
			if next.CommitOutcome.Status == StatusRefused && r.endPart {
				next.EndOutcome = &Outcome{Status: StatusRefused, Relation: next.CommitOutcome.Relation, Reason: reasonCommitRefused}
			}
		}
		next.State = next.nextState()
		return nil
	})
	if err == nil {
		s.wake(ctx, r.Commit, r.CommitRequests, next.CommitOutcome)
	}
	return next, err
}

// decideEnd applies a committed record's end part in the same way.
func (s *Store) decideEnd(ctx context.Context, r Record) (Record, error) {
	next, err := s.decidePart(ctx, r, r.EndRequests, func(tx *sql.Tx, next *Record) (err error) {
		next.EndOutcome, err = s.settlePart(ctx, tx, r.Commit, r.EndRequests, r.EndRequests)
		next.State = Settled
		return err
	})
	if err == nil {
		s.wake(ctx, r.Commit, r.EndRequests, next.EndOutcome)
	}
	return next, err
}

func (s *Store) decidePart(ctx context.Context, r Record, part []recordrelations.WriteRequest, settle func(tx *sql.Tx, next *Record) error) (Record, error) {
	defer s.announce()
	next := r
	next.SetAside = ""
	answered, err := s.transactGated(ctx, r.Commit, servicesOf(part), func(q *db.Queries, tx *sql.Tx) error {
		if err := settle(tx, &next); err != nil {
			return err
		}
		return decide(ctx, q, r, next)
	})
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
	for _, name := range servicesOf(requests) {
		service := s.services[name]
		if service == nil {
			return &ServiceError{Service: name}
		}
		if err := service.Validate(ctx, tx, c, ofService(requests, name)); err != nil {
			return err
		}
	}
	return nil
}

// apply keeps statement order across services.
func (s *Store) apply(ctx context.Context, tx *sql.Tx, c Commit, requests []recordrelations.WriteRequest) (*Outcome, error) {
	out := &Outcome{Status: StatusUnchanged}
	for start := 0; start < len(requests); {
		name := requests[start].Service
		var run []recordrelations.WriteRequest
		for ; start < len(requests) && requests[start].Service == name; start++ {
			run = append(run, requests[start].Clone())
		}
		service := s.services[name]
		if service == nil {
			return nil, &ServiceError{Service: name}
		}
		rows, err := service.Apply(ctx, tx, c, run)
		if err != nil {
			return nil, err
		}
		if len(rows) != len(run) {
			return nil, fmt.Errorf("record service %q answered %d of %d requests", name, len(rows), len(run))
		}
		for i := range rows {
			rows[i].Relation = run[i].Relation
			if rows[i].Changed {
				out.Status = StatusApplied
			}
		}
		out.Rows = append(out.Rows, rows...)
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
// a record to move and then looks again. HoldWait is only its deadline. gated
// are the services whose gates each attempt holds.
func (s *Store) whenFree(ctx context.Context, r Record, gated []string, fn func(q *db.Queries, tx *sql.Tx) error) (answered bool, err error) {
	services := servicesOf(r.requests())
	expired, stop := s.after(HoldWait)
	defer stop()
	for {
		moved := s.movement()
		answered, err = s.transactGated(ctx, r.Commit, gated, func(q *db.Queries, tx *sql.Tx) error {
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
			return answered, err
		}
		select {
		case <-moved:
		case <-expired:
			return true, ErrHeld
		case <-ctx.Done():
			return true, ctx.Err()
		}
	}
}

// holds reports whether r keeps other commits away from services. A record that
// was set aside does not: its requests are validated again when it settles.
func (r Record) holds(services []string) bool {
	return r.State == Prepared && r.SetAside == "" && slices.ContainsFunc(servicesOf(r.requests()), func(name string) bool {
		return slices.Contains(services, name)
	})
}
