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
	}
	if p.Intent == "" {
		s.store.tx.mark(deps)
	}
	return auto, nil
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
	tx.marks = append(tx.marks, mark{affected: tx.affected, name: name, dirty: tx.dirty, deps: saved, output: output, requests: len(tx.requests)})
}

// rollbackTo restores what the transaction held at a savepoint, which stays
// open, and returns how much output was pending there.
func (tx *transaction) rollbackTo(index int) int {
	m := tx.marks[index]
	tx.affected, tx.dirty = m.affected, m.dirty
	tx.deps = proof{}
	tx.deps.merge(m.deps)
	tx.requests, tx.marks = tx.requests[:m.requests], tx.marks[:index+1]
	return m.output
}

func (tx *transaction) mark(deps proof) {
	if tx.deps == nil {
		tx.deps = proof{}
	}
	tx.deps.merge(deps)
	tx.dirty = true
}

// rollbackUncommitted drops work not yet committed. When SQLite cannot end the
// transaction, the session takes no further statement and holds the writer
// until it closes.
func (s *session) rollbackUncommitted(ctx context.Context) error {
	if s == nil {
		return nil
	}
	if s.records != nil {
		s.records.DiscardStaged()
	}
	s.discard(0)
	if s.inStep {
		s.pendingRollback = true
		s.store.tx.requests = nil
		return nil
	}
	s.store.tx = transaction{}
	err := s.store.endTransaction(ctx)
	if err == nil {
		s.store.releaseWriter()
	}
	return err
}

// endTransaction rolls back a transaction that is still open.
func (s *workspaceStore) endTransaction(ctx context.Context) error {
	if s.c != nil && !s.autocommit() {
		if _, err := s.c.ExecContext(context.WithoutCancel(ctx), "ROLLBACK"); err != nil && !s.autocommit() {
			s.unsettled = err
			return err
		}
	}
	return nil
}

// usable refuses work on a connection whose last transaction has no known end.
func (s *workspaceStore) usable() error {
	if s.unsettled == nil {
		return nil
	}
	return classify(Uncertain, s.unsettled)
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
			return classify(RecordsCopyRefused, err)
		}
		return fail(Admission, "invalid host request payload")
	}
	if err := s.copyState.checkFrozenHostRequest(frozen, s.store.in.IsMintedID, nil); err != nil {
		return classify(RecordsCopyRefused, err)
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

func (s *session) finish(ctx context.Context, sql string) (err error) {
	if ref, refused := s.copyState.Refused(); refused {
		return s.rollbackAfter(ctx, classify(RecordsCopyRefused, ref))
	}
	proposal, err := s.store.in.Records.approved(ctx, s.store.in.OperationID, s.records.StagedRequests())
	if err != nil {
		return s.rollbackAfter(ctx, err)
	}
	reqs := cloneHostRequests(s.store.tx.requests)
	if len(reqs) > 0 {
		if err := s.store.checkHostRequests(ctx, reqs); err != nil {
			return err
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
		if s.records != nil {
			s.records.DiscardStaged()
		}
		s.store.tx = transaction{}
		s.store.releaseWriter()
		return s.keepRecord(s.store.commitRequests(ctx, proposal))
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
	if err := s.store.recordCommit(ctx, commit, reqs); err != nil {
		return err
	}
	ids := s.store.tx.deps.roots(s.store.leases["main"].RootID)
	pending, err := s.store.prepareRequests(ctx, commit.Generation, proposal)
	if err != nil {
		return s.rollbackAfter(ctx, err)
	}
	defer pending.Release()
	committed := false
	err = s.store.publish(ctx, ids, func() error {
		if err := ctx.Err(); err != nil {
			return err
		}
		// Commit is now the point of no return. Do not obscure a successful
		// commit with a late cancellation from the caller.
		_, err := s.store.c.ExecContext(context.WithoutCancel(ctx), sql)
		if err == nil {
			committed = true
			s.store.generations["main"] = commit.Generation
			s.result.Commits = append(s.result.Commits, commit)
			s.result.IncompleteEvidence = s.result.IncompleteEvidence || commit.Partial
			s.store.tx = transaction{}
			s.records.DiscardStaged()
		}
		return err
	})
	requestErr := s.keepRecord(s.store.finishRequests(ctx, pending, committed, commit.Generation))
	if err != nil {
		failed := errors.Join(requestErr, fmt.Errorf("workspace publication: %w", err))
		if pending != nil {
			return s.rollbackAfter(ctx, failed)
		}
		return failed
	}
	s.store.releaseWriter()
	if commit.Partial {
		fmt.Fprintf(s.store.in.Stderr, "sqlite3: partial=true committed_generation=%d\n", commit.Generation)
	}
	return errors.Join(requestErr, s.flush(ctx), s.store.deliverIntents(ctx))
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
		if index = tx.savepoint(p.Savepoint); index < 0 {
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
		tx.outer = tx.outer || outer
		tx.push(p.Savepoint, len(s.pending))
		if s.records != nil {
			s.records.PushSavepoint(p.Savepoint)
		}
	case "SAVEPOINT ROLLBACK":
		s.discard(tx.rollbackTo(index))
		if s.records != nil {
			s.records.RollbackSavepoint(p.Savepoint)
		}
	case "SAVEPOINT RELEASE":
		tx.marks = tx.marks[:index]
		if s.records != nil {
			s.records.ReleaseSavepoint(p.Savepoint)
		}
	case "ROLLBACK":
		s.discard(0)
		if s.records != nil {
			s.records.DiscardStaged()
		}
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

// checkHostRequests refuses a commit whose host requests nobody can apply.
func (s *workspaceStore) checkHostRequests(ctx context.Context, reqs []HostRequest) error {
	if s.in.ApplyRequests == nil {
		return fail(Admission, "host request owner unavailable")
	}
	if s.in.OperationID == "" {
		return fail(Admission, "persistent host request requires operation identity")
	}
	if s.in.ValidateRequests == nil {
		return nil
	}
	return s.in.ValidateRequests(ctx, cloneHostRequests(reqs))
}

// recordCommit writes a commit's receipt and its host requests with it.
// priorCommits reads the receipt back.
func (s *workspaceStore) recordCommit(ctx context.Context, commit Commit, reqs []HostRequest) error {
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
	if len(reqs) > 0 {
		outboxID, outboxPayload, err := encodeHostRequestOutbox(s.leases["main"].RootID, commit.OperationID, commit.Ordinal, reqs)
		if err != nil {
			return err
		}
		if _, err := s.c.ExecContext(ctx, "INSERT INTO main.howl_outbox VALUES(?,?)", outboxID, string(outboxPayload)); err != nil {
			return err
		}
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
