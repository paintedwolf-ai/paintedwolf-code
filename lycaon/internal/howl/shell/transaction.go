package shell

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"strings"

	"github.com/lycaon/lycaon/internal/howl/internal/admit"
	"github.com/lycaon/lycaon/internal/howl/internal/sqlconn"
	"github.com/lycaon/lycaon/internal/recordcommits"
)

type transaction struct {
	affected int64
	writes   int
	dirty    bool
	deps     proof
	dropped  map[string]bool
	marks    []mark
	outer    bool
	// Copy-on-write lets each savepoint retain the temporary table state.
	tempFilled map[string]bool
}
type mark struct {
	tempFilled map[string]bool
	affected   int64
	writes     int
	output     int
	name       string
	dirty      bool
	deps       proof
	dropped    map[string]bool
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
		s.store.tx.tempFilled = s.connected.tempFilled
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
		s.store.unsettled = errors.Join(cause, err)
		return s.store.usable()
	}
	s.forget()
	return cause
}

// forget drops what the host kept for a transaction that did not commit.
func (s *session) forget() {
	if s.records != nil {
		s.records.DiscardStaged()
	}
	if s.module != nil {
		s.module.DiscardStaged()
	}
	s.discard(0)
	s.store.releaseWriter()
	s.store.tx = transaction{}
}

// admitWrite prepares the open transaction for the writes of p.
func (s *session) admitWrite(ctx context.Context, p *admit.Plan, deps proof, own bool) error {
	if !p.Persistent() {
		return nil
	}
	if s.module != nil && s.module.HasStagedEdits() {
		return mixedTransactionErr()
	}
	if s.store.isStaged() {
		return s.admitStaged(ctx, deps, own)
	}
	if s.store.in.OperationID == "" {
		return fail(Admission, "persistent SQL requires operation identity")
	}
	all := proof{}
	all.merge(s.store.tx.deps)
	all.merge(deps)
	if err := s.store.authorize(ctx, all); err != nil {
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
	// Hold output from RETURNING until this transaction commits.
	s.store.tx.mark(deps)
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

func (tx *transaction) mark(deps proof) {
	if tx.deps == nil {
		tx.deps = proof{}
	}
	tx.deps.merge(deps)
	tx.dirty = true
}

// usable refuses work on a connection whose last transaction has no known end.
func (s *workspaceStore) usable() error {
	if s.unsettled == nil {
		return nil
	}
	return classify(Uncertain, s.unsettled)
}

func (s *session) finish(ctx context.Context, sql string) error {
	if s.store.tx.dirty || (s.records != nil && len(s.records.StagedRequests()) > 0) {
		if ref, refused := s.copyState.Refused(); refused {
			return s.takeBack(ctx, classify(RecordsCopyRefused, ref))
		}
	}
	codeEdits := s.module.StagedEdits()
	if len(codeEdits) > 0 && s.store.tx.dirty {
		return s.takeBack(ctx, mixedTransactionErr())
	}
	requests := s.records.StagedRequests()
	s.result.ask(requests)
	proposal, err := s.store.in.Records.approved(ctx, s.store.in.OperationID, requests)
	if err != nil {
		return s.takeBack(ctx, err)
	}
	if !s.store.tx.dirty {
		if err := sqlconn.Change(ctx, s.store.c, sql); err != nil {
			return err
		}
		s.connected.tempFilled = s.store.tx.tempFilled
		if s.records != nil {
			s.records.DiscardStaged()
		}
		if s.module != nil {
			s.module.DiscardStaged()
		}
		s.store.tx = transaction{}
		s.store.releaseWriter()
		if len(codeEdits) > 0 && s.store.in.Code != nil && s.store.in.Code.Commit != nil {
			if err := s.store.in.Code.Commit(ctx, codeEdits); err != nil {
				return err
			}
		}
		return s.keepRecord(s.store.commitRequests(ctx, proposal))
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
	commit := Commit{inputs: inputs, Ordinal: len(s.result.Commits) + 1, OperationID: s.store.in.OperationID, Generation: current + 1, Partial: s.store.tx.deps.incomplete()}
	r, err := s.store.c.ExecContext(ctx, "UPDATE howl_identity SET generation=generation+1 WHERE generation=?", current)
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
	if _, err := s.store.c.ExecContext(ctx, "INSERT INTO howl_commits VALUES(?,?,?,?,?)", commit.OperationID, commit.Ordinal, commit.Generation, commit.Partial, commit.inputs); err != nil {
		return err
	}
	requestErr, err := s.commit(ctx, sql, commit.Generation, proposal, func() {
		s.store.generations["main"] = commit.Generation
		s.result.Commits = append(s.result.Commits, commit)
		s.result.IncompleteEvidence = s.result.IncompleteEvidence || commit.Partial
	})
	if err != nil {
		return err
	}
	s.store.releaseWriter()
	if commit.Partial {
		fmt.Fprintf(s.store.in.Stderr, "sqlite3: partial=true committed_generation=%d\n", commit.Generation)
	}
	return errors.Join(requestErr, s.flush(ctx))
}

// commit is the one way a transaction that wrote is saved, in the database
// itself or in a program's staged copy. After a refused copy it saves nothing
// and takes the transaction back. requestErr is why the transaction's record
// requests did not settle although the database did.
func (s *session) commit(ctx context.Context, sql string, generation int64, proposal *recordcommits.Proposal, saved func()) (requestErr, err error) {
	ids := s.store.tx.deps.roots(s.store.leases["main"].RootID)
	pending, err := s.store.prepareRequests(ctx, generation, proposal)
	if err != nil {
		return nil, s.takeBack(ctx, err)
	}
	defer pending.Release()
	committed := false
	err = s.store.publish(ctx, ids, func() error {
		err := s.copyState.Commit(func() error { return sqlconn.Change(ctx, s.store.c, sql) })
		if err == nil {
			committed = true
			saved()
			s.connected.tempFilled = s.store.tx.tempFilled
			s.store.tx = transaction{}
			s.records.DiscardStaged()
			return nil
		}
		return commitFailure(err)
	})
	requestErr = s.keepRecord(s.store.finishRequests(ctx, pending, committed, generation))
	if err != nil {
		failed := errors.Join(requestErr, fmt.Errorf("workspace publication: %w", err))
		if pending != nil || Kind(err) == RecordsCopyRefused {
			return nil, s.takeBack(ctx, failed)
		}
		return nil, failed
	}
	return requestErr, nil
}

func (s *session) control(ctx context.Context, p *admit.Plan) (err error) {
	tx := &s.store.tx
	outer := s.store.autocommit()
	defer func() { err = s.settle(ctx, outer, err) }()
	if p.Control == "COMMIT" {
		s.result.Ran = true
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
	s.result.Ran = true
	if err := sqlconn.Change(ctx, s.store.c, p.SQL); err != nil {
		return err
	}
	switch p.Control {
	case "SAVEPOINT BEGIN":
		if outer {
			tx.outer = true
			tx.tempFilled = s.connected.tempFilled
		}
		saved := proof{}
		saved.merge(tx.deps)
		tx.marks = append(tx.marks, mark{tempFilled: tx.tempFilled, affected: tx.affected, writes: tx.writes, name: p.Savepoint, dirty: tx.dirty, deps: saved, dropped: maps.Clone(tx.dropped), output: len(s.pending)})
		if s.records != nil {
			s.records.PushSavepoint(p.Savepoint)
		}
		if s.module != nil {
			s.module.PushSavepoint(p.Savepoint)
		}
	case "SAVEPOINT ROLLBACK":
		m := tx.marks[index]
		s.discard(m.output)
		tx.dirty = m.dirty
		tx.tempFilled = m.tempFilled
		tx.deps = proof{}
		tx.deps.merge(m.deps)
		tx.dropped = maps.Clone(m.dropped)
		tx.marks = tx.marks[:index+1]
		if s.records != nil {
			s.records.RollbackSavepoint(p.Savepoint)
		}
		if s.module != nil {
			s.module.RollbackSavepoint(p.Savepoint)
		}
	case "SAVEPOINT RELEASE":
		tx.marks = tx.marks[:index]
		if s.records != nil {
			s.records.ReleaseSavepoint(p.Savepoint)
		}
		if s.module != nil {
			s.module.ReleaseSavepoint(p.Savepoint)
		}
	case "ROLLBACK":
		s.forget()
	case "BEGIN":
		tx.tempFilled = s.connected.tempFilled
	default:
		return fmt.Errorf("unsupported control %s", strings.ToLower(p.Control))
	}
	return nil
}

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

// recordCommit writes a commit's receipt with it.
// priorCommits reads the receipt back.
func (s *workspaceStore) priorCommits(ctx context.Context) ([]Commit, error) {
	if s.in.OperationID == "" {
		return nil, nil
	}
	rows, err := s.c.QueryContext(ctx, "SELECT ordinal,generation,partial,inputs FROM main.howl_commits WHERE operation=? ORDER BY ordinal", s.in.OperationID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var prior []Commit
	deps := proof{}
	for rows.Next() {
		c := Commit{OperationID: s.in.OperationID}
		if err := rows.Scan(&c.Ordinal, &c.Generation, &c.Partial, &c.inputs); err != nil {
			return nil, err
		}
		if err := s.addReceiptInputs(deps, c); err != nil {
			return nil, err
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

// commitFailure separates a commit that did not happen from one whose result
// is unknown. Only a storage failure can leave the second.
func commitFailure(err error) error {
	if storageKind(err) == Unreadable {
		return classify(Uncertain, err)
	}
	return err
}
