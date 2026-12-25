package shell

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/lycaon/lycaon/internal/howl/internal/admit"
	"github.com/lycaon/lycaon/internal/howl/internal/sqlconn"
	"github.com/lycaon/lycaon/internal/recordcommits"
)

type transaction struct {
	affected int64
	dirty    bool
	deps     proof
	marks    []mark
	outer    bool
}
type mark struct {
	affected int64
	output   int
	name     string
	dirty    bool
	deps     proof
}

// rollback ends an open transaction, also when the context has ended.
func (s *workspaceStore) rollback(ctx context.Context) error {
	if s.autocommit() {
		return nil
	}
	return sqlconn.Change(context.WithoutCancel(ctx), s.c, "ROLLBACK")
}

// transact runs work in the program's transaction, or in one of its own that
// ends with it. A later statement never runs in what a failed one left open.
func (s *session) transact(ctx context.Context, work func(own bool) error) (err error) {
	own := s.store.autocommit()
	defer func() { err = s.settle(ctx, own, err) }()
	if own {
		if err := sqlconn.Change(ctx, s.store.c, "BEGIN"); err != nil {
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

// settle takes back what a statement that failed with cause left: its own
// transaction, or what the host kept for the program's where SQLite has ended
// that itself, as it does for an interrupted write or a full disk. A refused copy
// ends the program's transaction too; any other failure leaves it open.
func (s *session) settle(ctx context.Context, own bool, cause error) error {
	if cause == nil || !own && !s.store.autocommit() && Kind(cause) != RecordsCopyRefused {
		return cause
	}
	return s.takeBack(ctx, cause)
}

// takeBack ends the transaction of a statement that failed with cause, or
// what is left of it.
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
	s.settled()
}

// settled starts afresh after a transaction that has ended.
func (s *session) settled() {
	s.records.DiscardStaged()
	s.store.releaseWriter()
	s.store.tx = transaction{}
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
	if own {
		if err := sqlconn.Change(ctx, s.store.c, "COMMIT"); err != nil {
			return err
		}
	}
	if err := s.store.acquireWriter(ctx); err != nil {
		return err
	}
	if own {
		if err := sqlconn.Change(ctx, s.store.c, "BEGIN IMMEDIATE"); err != nil {
			return err
		}
	}
	if err := s.store.pin(ctx); err != nil {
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

// savepoint returns the position of the innermost savepoint of that name, or -1.
func (tx *transaction) savepoint(name string) int {
	for i := len(tx.marks) - 1; i >= 0; i-- {
		if tx.marks[i].name == name {
			return i
		}
	}
	return -1
}

func (tx *transaction) push(name string, output int) {
	saved := proof{}
	saved.merge(tx.deps)
	tx.marks = append(tx.marks, mark{affected: tx.affected, name: name, dirty: tx.dirty, deps: saved, output: output})
}

// rollbackTo restores what the transaction held at a savepoint, which stays
// open, and returns how much output was pending there.
func (tx *transaction) rollbackTo(index int) int {
	m := tx.marks[index]
	tx.affected, tx.dirty = m.affected, m.dirty
	tx.deps = proof{}
	tx.deps.merge(m.deps)
	tx.marks = tx.marks[:index+1]
	return m.output
}

func (tx *transaction) mark(deps proof) {
	if tx.deps == nil {
		tx.deps = proof{}
	}
	tx.deps.merge(deps)
	tx.dirty = true
}

func (s *session) finish(ctx context.Context, sql string) error {
	proposal, err := s.approvedRequests(ctx)
	if err != nil {
		return s.takeBack(ctx, err)
	}
	if !s.store.tx.dirty {
		return s.finishRequestsOnly(ctx, sql, proposal)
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
	if err := s.store.recordCommit(ctx, commit); err != nil {
		return err
	}
	ids := s.store.tx.deps.roots(s.store.leases["main"].RootID)
	pending, err := s.store.prepareRequests(ctx, commit.Generation, proposal)
	if err != nil {
		return s.takeBack(ctx, err)
	}
	defer pending.Release()
	committed := false
	err = s.store.publish(ctx, ids, func() error {
		err := s.copyState.Commit(func() error { return sqlconn.Change(ctx, s.store.c, sql) })
		if err == nil {
			committed = true
			s.store.generations["main"] = commit.Generation
			s.result.Commits = append(s.result.Commits, commit)
			s.result.IncompleteEvidence = s.result.IncompleteEvidence || commit.Partial
			s.store.tx = transaction{}
		}
		return err
	})
	requestErr := s.keepRecord(s.store.finishRequests(ctx, pending, committed, commit.Generation))
	if err != nil && (pending != nil || Kind(err) == RecordsCopyRefused) {
		return s.takeBack(ctx, errors.Join(requestErr, err))
	}
	if err != nil {
		return fmt.Errorf("workspace publication: %w", err)
	}
	s.settled()
	if commit.Partial {
		fmt.Fprintf(s.store.in.Stderr, "sqlite3: partial=true committed_generation=%d\n", commit.Generation)
	}
	return errors.Join(requestErr, s.flush(ctx), s.store.deliverIntents(ctx))
}

// finishRequestsOnly ends a transaction that changed no root. SQLite commits
// first, because a deferred constraint on a TEMP table can still refuse it.
func (s *session) finishRequestsOnly(ctx context.Context, sql string, proposal *recordcommits.Proposal) error {
	if proposal == nil {
		if err := sqlconn.Change(ctx, s.store.c, sql); err != nil {
			return err
		}
		s.settled()
		return nil
	}
	err := s.copyState.Commit(func() error {
		if err := sqlconn.Change(ctx, s.store.c, sql); err != nil {
			return err
		}
		s.settled()
		return s.keepRecord(s.store.commitRequests(ctx, proposal))
	})
	if Kind(err) == RecordsCopyRefused {
		return s.takeBack(ctx, err)
	}
	return err
}

func (s *session) control(ctx context.Context, p *admit.Plan) (err error) {
	tx := &s.store.tx
	outer := s.store.autocommit()
	defer func() { err = s.settle(ctx, outer, err) }()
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
		if index = tx.savepoint(p.Savepoint); index < 0 {
			return errors.New("unknown savepoint")
		}
		if tx.outer && index == 0 && p.Control == "SAVEPOINT RELEASE" {
			return s.finish(ctx, p.SQL)
		}
	}
	if err := sqlconn.Change(ctx, s.store.c, p.SQL); err != nil {
		return err
	}
	switch p.Control {
	case "SAVEPOINT BEGIN":
		tx.outer = tx.outer || outer
		tx.push(p.Savepoint, len(s.pending))
		s.records.PushSavepoint(p.Savepoint)
	case "SAVEPOINT ROLLBACK":
		s.discard(tx.rollbackTo(index))
		s.records.RollbackSavepoint(p.Savepoint)
	case "SAVEPOINT RELEASE":
		tx.marks = tx.marks[:index]
		s.records.ReleaseSavepoint(p.Savepoint)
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

// recordCommit writes a commit's receipt, which priorCommits reads back.
func (s *workspaceStore) recordCommit(ctx context.Context, commit Commit) error {
	r, err := s.c.ExecContext(ctx, "UPDATE howl_owner SET generation=generation+1 WHERE generation=?", commit.Generation-1)
	if err != nil {
		return err
	}
	n, err := r.RowsAffected()
	if err != nil || n != 1 {
		return fail(Stale, "stale generation")
	}
	if _, err := s.c.ExecContext(ctx, "INSERT INTO howl_commits VALUES(?,?,?,?,?,?)", commit.OperationID, commit.Ordinal, commit.Generation, commit.Partial, s.in.Binding, commit.inputs); err != nil {
		return err
	}
	if _, err := s.c.ExecContext(ctx, "INSERT INTO main.howl_affected VALUES(?,?)", commit.Generation, commit.Affected); err != nil {
		return err
	}
	return nil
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
