package shell

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/lycaon/lycaon/internal/howl/internal/admit"
)

type transaction struct {
	affected int64
	dirty    bool
	deps     proof
	marks    []mark
	outer    bool
	requests []HostRequest
}
type mark struct {
	affected int64
	output   int
	name     string
	dirty    bool
	deps     proof
	requests int
}

// boundary runs a statement that opens, marks or ends a transaction. Once it
// has begun it runs to its end: the driver answers that the context ended even
// if the statement took effect, and the host must know which.
func (s *workspaceStore) boundary(ctx context.Context, sql string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	_, err := s.c.ExecContext(context.WithoutCancel(ctx), sql)
	return err
}

// rollback ends an open transaction, also when the context has ended.
func (s *workspaceStore) rollback(ctx context.Context) error {
	if s.autocommit() {
		return nil
	}
	return s.boundary(context.WithoutCancel(ctx), "ROLLBACK")
}

// transact runs work in the program's transaction, or in one of its own that
// ends with it. A later statement never runs in what a failed one left open.
func (s *session) transact(ctx context.Context, work func(own bool) error) (err error) {
	own := s.store.autocommit()
	if own {
		defer func() {
			if err != nil {
				err = s.takeBack(ctx, err)
			}
		}()
		if err := s.store.boundary(ctx, "BEGIN"); err != nil {
			return err
		}
	}
	if err := s.store.pin(ctx); err != nil {
		return err
	}
	if err := work(own); err != nil || !own {
		return err
	}
	return s.finish(ctx, "COMMIT")
}

// takeBack ends the transaction of a statement that failed with cause. SQLite
// has already ended it after some failures.
func (s *session) takeBack(ctx context.Context, cause error) error {
	if err := s.store.rollback(ctx); err != nil {
		return errors.Join(cause, err)
	}
	s.forget()
	return cause
}

// forget drops what the host kept for a transaction that did not commit.
func (s *session) forget() {
	s.discard(0)
	s.store.releaseWriter()
	s.store.tx = transaction{}
}

// takeWriter makes the open transaction the writer. One the statement opened
// starts again, so that it reads what earlier writers left.
func (s *session) takeWriter(ctx context.Context, own bool) error {
	if own {
		if err := s.store.boundary(ctx, "COMMIT"); err != nil {
			return err
		}
	}
	if err := s.store.acquireWriter(ctx); err != nil {
		return err
	}
	if own {
		if err := s.store.boundary(ctx, "BEGIN IMMEDIATE"); err != nil {
			return err
		}
	}
	return s.store.pin(ctx)
}

// admitWrite prepares the open transaction for the writes of p.
func (s *session) admitWrite(ctx context.Context, p *admit.Plan, deps proof, own bool) error {
	if !p.Persistent() {
		return nil
	}
	if s.store.in.OperationID == "" {
		return fail(Admission, "persistent SQL requires operation identity")
	}
	w, err := s.admit(ctx, p, deps)
	if err != nil {
		return err
	}
	if err := s.takeWriter(ctx, own); err != nil {
		return err
	}
	if len(s.result.Commits) == 0 && !s.store.tx.dirty {
		if err := s.checkDelivery(ctx); err != nil {
			return err
		}
	}
	if w.Destructive {
		if err := s.store.checkpoint(ctx, w); err != nil {
			return err
		}
	}
	if p.Intent == "" {
		s.store.tx.mark(deps)
	}
	return nil
}

func (tx *transaction) mark(deps proof) {
	if tx.deps == nil {
		tx.deps = proof{}
	}
	tx.deps.merge(deps)
	tx.dirty = true
}

func (s *session) stageHostRequest(ctx context.Context, req HostRequest) error {
	if s.store.in.ApplyRequests == nil {
		return fail(Admission, "host request owner unavailable")
	}
	frozen, ok := freezeHostRequest(req)
	if !ok {
		if err := s.copyState.CheckWrite(admit.Fold(req.Table), nil); err != nil {
			return s.takeBack(ctx, classify(RecordsCopyRefused, err))
		}
		return fail(Admission, "invalid host request payload")
	}
	if err := s.copyState.checkFrozenHostRequest(frozen, s.store.in.IsMintedID, nil); err != nil {
		return s.takeBack(ctx, classify(RecordsCopyRefused, err))
	}
	return s.transact(ctx, func(own bool) error {
		if own {
			if s.store.in.OperationID == "" {
				return fail(Admission, "persistent host request requires operation identity")
			}
			if err := s.takeWriter(ctx, own); err != nil {
				return err
			}
		}
		s.store.tx.requests = append(s.store.tx.requests, frozen)
		return nil
	})
}

func (s *session) finish(ctx context.Context, sql string) error {
	if ref, refused := s.copyState.Refused(); refused {
		return s.takeBack(ctx, classify(RecordsCopyRefused, ref))
	}
	reqs := cloneHostRequests(s.store.tx.requests)
	if len(reqs) > 0 {
		if s.store.in.ApplyRequests == nil {
			return fail(Admission, "host request owner unavailable")
		}
		if s.store.in.OperationID == "" {
			return fail(Admission, "persistent host request requires operation identity")
		}
		if s.store.in.ValidateRequests != nil {
			if err := s.store.in.ValidateRequests(ctx, cloneHostRequests(reqs)); err != nil {
				return err
			}
		}
		if err := s.store.acquireWriter(ctx); err != nil {
			return err
		}
		if !s.store.tx.dirty {
			if len(s.result.Commits) == 0 {
				if err := s.checkDelivery(ctx); err != nil {
					return err
				}
			}
			s.store.tx.mark(proof{})
		}
	}
	if !s.store.tx.dirty {
		if err := s.store.boundary(ctx, sql); err != nil {
			return err
		}
		s.store.tx = transaction{}
		s.store.releaseWriter()
		return nil
	}
	if err := s.store.validateSchema(ctx, "main"); err != nil {
		return err
	}
	current := s.store.generations["main"]
	inputs, err := s.store.receiptInputs()
	if err != nil {
		return err
	}
	commit := Commit{AffectedKnown: true, Affected: s.store.tx.affected, inputs: inputs, Ordinal: len(s.result.Commits) + 1, OperationID: s.store.in.OperationID, Generation: current + 1, Partial: s.store.tx.deps.incomplete()}
	r, err := s.store.c.ExecContext(ctx, "UPDATE howl_owner SET generation=generation+1 WHERE generation=?", current)
	if err != nil {
		return err
	}
	n, err := r.RowsAffected()
	if err != nil || n != 1 {
		return fail(Stale, "stale generation")
	}
	if _, err := s.store.c.ExecContext(ctx, "INSERT INTO howl_commits VALUES(?,?,?,?,?,?)", commit.OperationID, commit.Ordinal, commit.Generation, commit.Partial, s.store.in.Binding, commit.inputs); err != nil {
		return err
	}
	if _, err := s.store.c.ExecContext(ctx, "INSERT INTO main.howl_affected VALUES(?,?)", commit.Generation, commit.Affected); err != nil {
		return err
	}
	if len(reqs) > 0 {
		outboxID, outboxPayload, err := encodeHostRequestOutbox(s.store.leases["main"].RootID, commit.OperationID, commit.Ordinal, reqs)
		if err != nil {
			return err
		}
		if _, err := s.store.c.ExecContext(ctx, "INSERT INTO main.howl_outbox VALUES(?,?)", outboxID, string(outboxPayload)); err != nil {
			return err
		}
	}
	ids := s.store.tx.deps.roots(s.store.leases["main"].RootID)
	err = s.store.publish(ctx, ids, func() error {
		err := s.copyState.Commit(func() error { return s.store.boundary(ctx, sql) })
		if err == nil {
			s.store.generations["main"] = commit.Generation
			s.result.Commits = append(s.result.Commits, commit)
			s.result.IncompleteEvidence = s.result.IncompleteEvidence || commit.Partial
			s.store.tx = transaction{}
		}
		return err
	})
	if Kind(err) == RecordsCopyRefused {
		return s.takeBack(ctx, err)
	}
	if err != nil {
		return fmt.Errorf("workspace publication: %w", err)
	}
	s.store.releaseWriter()
	if commit.Partial {
		fmt.Fprintf(s.store.in.Stderr, "sqlite3: partial=true committed_generation=%d\n", commit.Generation)
	}
	return errors.Join(s.flush(ctx), s.store.deliverIntents(ctx))
}
func (s *session) control(ctx context.Context, p *admit.Plan) (err error) {
	tx := &s.store.tx
	outer := s.store.autocommit()
	defer func() {
		if err != nil && outer {
			err = s.takeBack(ctx, err)
		}
	}()
	if p.Control == "COMMIT" {
		return s.finish(ctx, p.SQL)
	}
	if p.Control == "BEGIN" && !s.store.policy.ReadOnly && len(p.Tokens) > 1 && (strings.EqualFold(p.Tokens[1], "immediate") || strings.EqualFold(p.Tokens[1], "exclusive")) {
		if err := s.store.acquireWriter(ctx); err != nil {
			return err
		}
	}
	index := -1
	if p.Control == "SAVEPOINT RELEASE" || p.Control == "SAVEPOINT ROLLBACK" {
		for i := len(tx.marks) - 1; i >= 0; i-- {
			if tx.marks[i].name == p.Savepoint {
				index = i
				break
			}
		}
		if index < 0 {
			return errors.New("unknown savepoint")
		}
		if tx.outer && index == 0 && p.Control == "SAVEPOINT RELEASE" {
			return s.finish(ctx, p.SQL)
		}
	}
	if err := s.store.boundary(ctx, p.SQL); err != nil {
		return err
	}
	switch p.Control {
	case "SAVEPOINT BEGIN":
		if outer {
			tx.outer = true
		}
		saved := proof{}
		saved.merge(tx.deps)
		tx.marks = append(tx.marks, mark{affected: tx.affected, name: p.Savepoint, dirty: tx.dirty, deps: saved, output: len(s.pending), requests: len(tx.requests)})
	case "SAVEPOINT ROLLBACK":
		m := tx.marks[index]
		tx.affected = m.affected
		s.discard(m.output)
		tx.dirty = m.dirty
		tx.deps = proof{}
		tx.deps.merge(m.deps)
		tx.requests = tx.requests[:m.requests]
		tx.marks = tx.marks[:index+1]
	case "SAVEPOINT RELEASE":
		tx.marks = tx.marks[:index]
	case "ROLLBACK":
		s.forget()
	case "BEGIN":
	default:
		return fmt.Errorf("unsupported control %s", strings.ToLower(p.Control))
	}
	return nil
}

// ErrOperationConflict reports that an operation_id was already committed with
// a different request binding.
var ErrOperationConflict = errors.New("operation identity conflict")

// AlreadyCommittedError prevents a delivery retry from replaying even a
// prefix. Result.Commits contains the complete durable receipt sequence.
type AlreadyCommittedError struct{ OperationID string }

func (*AlreadyCommittedError) Error() string { return "operation already committed" }

func (s *session) checkDelivery(ctx context.Context) error {
	prior, err := s.store.priorCommits(ctx)
	if err != nil || len(prior) == 0 {
		return err
	}
	s.result.Commits = prior
	for _, c := range prior {
		s.result.IncompleteEvidence = s.result.IncompleteEvidence || c.Partial
	}
	return &AlreadyCommittedError{s.store.in.OperationID}
}

// priorCommits returns what this operation already committed, once the caller
// may still read every root those commits rest on.
func (s *workspaceStore) priorCommits(ctx context.Context) ([]Commit, error) {
	if s.in.OperationID == "" {
		return nil, nil
	}
	count := "NULL"
	if s.catalog == catalogVersion {
		count = "(SELECT rows FROM main.howl_affected AS a WHERE a.generation=c.generation)"
	}
	rows, err := s.c.QueryContext(ctx, "SELECT ordinal,generation,partial,binding,inputs,"+count+" FROM main.howl_commits AS c WHERE operation=? ORDER BY ordinal", s.in.OperationID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var prior []Commit
	deps := proof{}
	for rows.Next() {
		c := Commit{OperationID: s.in.OperationID}
		var binding string
		var affected *int64
		if err := rows.Scan(&c.Ordinal, &c.Generation, &c.Partial, &binding, &c.inputs, &affected); err != nil {
			return nil, err
		}
		if affected != nil {
			c.Affected = *affected
			c.AffectedKnown = true
		}
		if binding != s.in.Binding {
			return nil, classify(Stale, ErrOperationConflict)
		}
		inputs := c.InputGenerations()
		if gen, ok := inputs[s.leases["main"].RootID]; !ok || gen != c.Generation-1 {
			return nil, fail(Recovery, "invalid receipt identity")
		}
		for id, g := range inputs {
			if id == "" || g < -1 {
				return nil, fail(Recovery, "invalid receipt generation")
			}
			deps.add(Source{Root: id, Relation: "workspace"})
		}
		if c.Ordinal != len(prior)+1 || c.Generation <= 0 || c.Generation > s.generations["main"] || len(prior) >= MaxStatements {
			return nil, fail(Recovery, "invalid operation receipt")
		}
		prior = append(prior, c)
	}
	if err := rows.Err(); err != nil || len(prior) == 0 {
		return nil, err
	}
	return prior, s.authorize(ctx, deps)
}

// Assert the generation vector while SQLite holds the read locks. A change
// between dependency discovery and this point invalidates the whole plan.
func (s *workspaceStore) pin(ctx context.Context) error {
	for alias, l := range s.leases {
		if err := l.Validate(ctx); err != nil {
			return err
		}
		if err := s.identity(ctx, alias); err != nil {
			return err
		}
	}
	return nil
}
