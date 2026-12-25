package shell

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"strings"

	"github.com/lycaon/lycaon/internal/howl/internal/admit"
	"github.com/lycaon/lycaon/internal/howl/internal/sqlconn"
)

type transaction struct {
	affected int64
	writes   int
	dirty    bool
	deps     proof
	dropped  map[string]bool
	marks    []mark
	outer    bool
	// saved is how tables were committed before this transaction added to
	// them. covered are the tables it made or already copied for an undo.
	// Both are replaced, never changed, so a mark can keep them.
	saved   map[string]*committed
	covered map[string]bool
}
type mark struct {
	saved    map[string]*committed
	covered  map[string]bool
	affected int64
	writes   int
	output   int
	name     string
	dirty    bool
	deps     proof
	dropped  map[string]bool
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
// that itself, as it does for an interrupted write or a full disk. A
// transaction of the program that is still open stays.
func (s *session) settle(ctx context.Context, own bool, cause error) error {
	if cause == nil || !own && !s.store.autocommit() {
		return cause
	}
	return s.takeBack(ctx, cause)
}

// takeBack ends the open transaction, the program's too, and returns the cause.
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

// admitWrite prepares the open transaction for the writes of p.
func (s *session) admitWrite(ctx context.Context, p *admit.Plan, deps proof, own bool) error {
	if !p.Persistent() {
		return nil
	}
	if s.store.isStaged() {
		return s.admitStaged(ctx, deps, own)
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
	} else if !own {
		if err := rememberAppends(ctx, &s.store, p, w); err != nil {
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

func (s *session) finish(ctx context.Context, sql string) error {
	if !s.store.tx.dirty {
		if err := sqlconn.Change(ctx, s.store.c, sql); err != nil {
			return err
		}
		s.store.tx = transaction{}
		s.store.releaseWriter()
		return nil
	}
	if s.store.isStaged() {
		return s.finishStaged(ctx, sql)
	}
	if err := s.store.validateSchema(ctx, "main"); err != nil {
		return err
	}
	current := s.store.generations["main"]
	inputs, err := s.store.receiptInputs()
	if err != nil {
		return err
	}
	commit := Commit{Affected: s.store.tx.affected, inputs: inputs, Ordinal: len(s.result.Commits) + 1, OperationID: s.store.in.OperationID, Generation: current + 1, Partial: s.store.tx.deps.incomplete()}
	r, err := s.store.c.ExecContext(ctx, "UPDATE howl_owner SET generation=generation+1 WHERE generation=?", current)
	if err != nil {
		return err
	}
	n, err := r.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return fail(Stale, "stale generation")
	}
	if _, err := s.store.c.ExecContext(ctx, "INSERT INTO howl_commits VALUES(?,?,?,?,?,?,?)", commit.OperationID, commit.Ordinal, commit.Generation, commit.Partial, s.store.in.Binding, commit.inputs, commit.Affected); err != nil {
		return err
	}
	if err := s.commit(ctx, sql, func() {
		s.store.generations["main"] = commit.Generation
		s.result.Commits = append(s.result.Commits, commit)
		s.result.IncompleteEvidence = s.result.IncompleteEvidence || commit.Partial
	}); err != nil {
		return err
	}
	s.store.releaseWriter()
	if commit.Partial {
		fmt.Fprintf(s.store.in.Stderr, "sqlite3: partial=true committed_generation=%d\n", commit.Generation)
	}
	// A proposal analyzes the source twice. It gets the room that the saved
	// statement no longer needs.
	return errors.Join(s.flush(ctx), s.settleTemp(context.WithoutCancel(ctx)), s.store.deliverIntents(ctx))
}

// commit is the one way a transaction that wrote is saved, in the database
// itself or in a program's staged copy. After a refused copy it saves nothing
// and takes the transaction back.
func (s *session) commit(ctx context.Context, sql string, saved func()) error {
	ids := s.store.tx.deps.roots(s.store.leases["main"].RootID)
	err := s.store.publish(ctx, ids, func() error {
		if err := s.copyState.Commit(func() error { return sqlconn.Change(ctx, s.store.c, sql) }); err != nil {
			return commitFailure(err)
		}
		saved()
		s.store.tx = transaction{}
		return nil
	})
	if Kind(err) == RecordsCopyRefused {
		return s.takeBack(ctx, err)
	}
	if err != nil {
		return fmt.Errorf("workspace publication: %w", err)
	}
	return nil
}

// commitFailure separates a commit that did not happen from one whose result
// is unknown. Only a storage failure can leave the second.
func commitFailure(err error) error {
	if storageKind(err) == Unreadable {
		return classify(Uncertain, err)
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
	if err := sqlconn.Change(ctx, s.store.c, p.SQL); err != nil {
		return err
	}
	switch p.Control {
	case "SAVEPOINT BEGIN":
		if outer {
			tx.outer = true
		}
		saved := proof{}
		saved.merge(tx.deps)
		tx.marks = append(tx.marks, mark{saved: tx.saved, covered: tx.covered, affected: tx.affected, writes: tx.writes, name: p.Savepoint, dirty: tx.dirty, deps: saved, dropped: maps.Clone(tx.dropped), output: len(s.pending)})
	case "SAVEPOINT ROLLBACK":
		m := tx.marks[index]
		tx.affected = m.affected
		tx.writes = m.writes
		s.discard(m.output)
		tx.dirty = m.dirty
		tx.saved, tx.covered = m.saved, m.covered
		tx.deps = proof{}
		tx.deps.merge(m.deps)
		tx.dropped = maps.Clone(m.dropped)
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
	rows, err := s.c.QueryContext(ctx, "SELECT ordinal,generation,partial,binding,inputs,affected FROM main.howl_commits WHERE operation=? ORDER BY ordinal", s.in.OperationID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var prior []Commit
	deps := proof{}
	for rows.Next() {
		c := Commit{OperationID: s.in.OperationID}
		var binding string
		if err := rows.Scan(&c.Ordinal, &c.Generation, &c.Partial, &binding, &c.inputs, &c.Affected); err != nil {
			return nil, err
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
// A staged main image is private to this invocation and verified at open, so
// TEMP-only transactions never take a SQLite read lock on main.
func (s *workspaceStore) pin(ctx context.Context) error {
	for alias, l := range s.leases {
		if err := l.Validate(ctx); err != nil {
			return err
		}
		if alias == "main" && s.isStaged() {
			continue
		}
		if err := s.identity(ctx, alias); err != nil {
			return err
		}
	}
	return nil
}
