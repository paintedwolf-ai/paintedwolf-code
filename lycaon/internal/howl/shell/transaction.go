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
	output   int
	name     string
	dirty    bool
	deps     proof
	requests int
}

func (s *session) beginWrite(ctx context.Context, p *admit.Plan, deps proof) (bool, error) {
	if !p.Persistent() {
		auto := s.store.autocommit()
		if auto {
			if _, err := s.store.c.ExecContext(ctx, "BEGIN"); err != nil {
				return false, err
			}
		}
		return auto, s.store.pin(ctx)
	}
	if s.store.in.OperationID == "" {
		return false, fail(Admission, "persistent SQL requires operation identity")
	}
	auto := s.store.autocommit()
	if auto {
		if _, err := s.store.c.ExecContext(ctx, "BEGIN"); err != nil {
			return false, err
		}
	}
	if err := s.store.pin(ctx); err != nil {
		return false, err
	}
	w, err := s.admit(ctx, p, deps)
	if err != nil {
		return false, err
	}
	if auto {
		if _, err := s.store.c.ExecContext(ctx, "COMMIT"); err != nil {
			return false, err
		}
	}
	if err := s.store.acquireWriter(ctx); err != nil {
		return false, err
	}
	if auto {
		if _, err := s.store.c.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
			return false, err
		}
	}
	if err := s.store.pin(ctx); err != nil {
		return false, err
	}
	if len(s.result.Commits) == 0 && !s.store.tx.dirty {
		if err := s.checkDelivery(ctx); err != nil {
			return false, err
		}
	}
	if w.Destructive {
		if err := s.store.checkpoint(ctx, w); err != nil {
			return false, err
		}
	} else if !auto {
		if err := s.store.remember(ctx, p, w); err != nil {
			return false, err
		}
	}
	if p.Intent == "" {
		s.store.tx.mark(deps)
	}
	return auto, nil
}

func (tx *transaction) mark(deps proof) {
	if tx.deps == nil {
		tx.deps = proof{}
	}
	tx.deps.merge(deps)
	tx.dirty = true
}

// rollbackUncommitted drops work not yet committed and frees the writer.
func (s *session) rollbackUncommitted(ctx context.Context) error {
	if s == nil || s.store.c == nil {
		return nil
	}
	var err error
	if !s.store.autocommit() {
		_, err = s.store.c.ExecContext(context.WithoutCancel(ctx), "ROLLBACK")
	}
	s.discard(0)
	s.store.releaseWriter()
	s.store.tx = transaction{}
	return err
}

// settled runs one statement and ends the transaction it opened when it fails.
// A transaction that was open before stays with whoever opened it, unless
// SQLite already ended it because of the failure.
func (s *session) settled(ctx context.Context, run func() error) error {
	opened := s.store.autocommit()
	err := run()
	_, refused := s.copyState.Refused()
	if err != nil && (opened || refused || s.store.autocommit()) {
		return s.rollbackAfter(ctx, err)
	}
	return err
}

// rollbackAfter rolls back because of cause and keeps a failed rollback with it.
func (s *session) rollbackAfter(ctx context.Context, cause error) error {
	if err := s.rollbackUncommitted(ctx); err != nil {
		return errors.Join(cause, err)
	}
	return cause
}

func (s *session) stageHostRequest(ctx context.Context, req HostRequest) error {
	if s.store.in.ApplyRequests == nil {
		return fail(Admission, "host request owner unavailable")
	}
	frozen, ok := freezeHostRequest(req)
	if !ok {
		if err := s.copyState.CheckWrite(admit.Fold(req.Table), nil); err != nil {
			return s.rollbackAfter(ctx, classify(RecordsCopyRefused, err))
		}
		return fail(Admission, "invalid host request payload")
	}
	if err := s.copyState.checkFrozenHostRequest(frozen, s.store.in.IsMintedID, nil); err != nil {
		return s.rollbackAfter(ctx, classify(RecordsCopyRefused, err))
	}
	if s.store.autocommit() {
		if s.store.in.OperationID == "" {
			return fail(Admission, "persistent host request requires operation identity")
		}
		if err := s.store.acquireWriter(ctx); err != nil {
			return err
		}
		if _, err := s.store.c.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
			s.store.releaseWriter()
			return err
		}
		if err := s.store.pin(ctx); err != nil {
			return s.rollbackAfter(ctx, err)
		}
		s.store.tx.requests = append(s.store.tx.requests, frozen)
		if err := s.finish(ctx, "COMMIT"); err != nil {
			return s.rollbackAfter(ctx, err)
		}
		return nil
	}
	s.store.tx.requests = append(s.store.tx.requests, frozen)
	return nil
}

func (s *session) finish(ctx context.Context, sql string) error {
	if ref, refused := s.copyState.Refused(); refused {
		return s.rollbackAfter(ctx, classify(RecordsCopyRefused, ref))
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
		if _, err := s.store.c.ExecContext(ctx, sql); err != nil {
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
	if err != nil {
		return err
	}
	if n != 1 {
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
		if err := ctx.Err(); err != nil {
			return err
		}
		// Commit is now the point of no return. Do not obscure a successful
		// commit with a late cancellation from the caller.
		_, err := s.store.c.ExecContext(context.WithoutCancel(ctx), sql)
		if err == nil {
			s.store.generations["main"] = commit.Generation
			s.result.Commits = append(s.result.Commits, commit)
			s.result.IncompleteEvidence = s.result.IncompleteEvidence || commit.Partial
			s.store.tx = transaction{}
			return nil
		}
		return commitFailure(err)
	})
	if err != nil {
		return fmt.Errorf("workspace publication: %w", err)
	}
	s.store.releaseWriter()
	if commit.Partial {
		fmt.Fprintf(s.store.in.Stderr, "sqlite3: partial=true committed_generation=%d\n", commit.Generation)
	}
	return errors.Join(s.flush(ctx), s.store.deliverIntents(ctx))
}

// commitFailure separates a commit that did not happen from one whose result
// is unknown. Only a storage failure can leave the second.
func commitFailure(err error) error {
	if storageKind(err) == Unreadable {
		return classify(Uncertain, err)
	}
	return err
}

func (s *session) control(ctx context.Context, p *admit.Plan) error {
	tx := &s.store.tx
	if p.Control == "COMMIT" {
		return s.finish(ctx, p.SQL)
	}
	if p.Control == "BEGIN" && !s.store.policy.ReadOnly && len(p.Tokens) > 1 && (strings.EqualFold(p.Tokens[1], "immediate") || strings.EqualFold(p.Tokens[1], "exclusive")) {
		if err := s.store.acquireWriter(ctx); err != nil {
			return err
		}
	}
	outer := s.store.autocommit()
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
	if _, err := s.store.c.ExecContext(ctx, p.SQL); err != nil {
		return err
	}
	switch p.Control {
	case "SAVEPOINT BEGIN":
		if outer {
			tx.outer = true
		}
		saved := proof{}
		saved.merge(tx.deps)
		tx.marks = append(tx.marks, mark{saved: tx.saved, covered: tx.covered, affected: tx.affected, name: p.Savepoint, dirty: tx.dirty, deps: saved, output: len(s.pending), requests: len(tx.requests)})
	case "SAVEPOINT ROLLBACK":
		m := tx.marks[index]
		tx.affected = m.affected
		s.discard(m.output)
		tx.dirty = m.dirty
		tx.saved, tx.covered = m.saved, m.covered
		tx.deps = proof{}
		tx.deps.merge(m.deps)
		tx.requests = tx.requests[:m.requests]
		tx.marks = tx.marks[:index+1]
	case "SAVEPOINT RELEASE":
		tx.marks = tx.marks[:index]
	case "ROLLBACK":
		s.discard(0)
		s.store.releaseWriter()
		*tx = transaction{}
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
