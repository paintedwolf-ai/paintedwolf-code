package shell

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"slices"

	"github.com/lycaon/lycaon/internal/howl/internal/admit"
	"github.com/lycaon/lycaon/internal/howl/internal/sqlconn"
	"github.com/lycaon/lycaon/internal/howl/schema"
	"modernc.org/sqlite"
	lib "modernc.org/sqlite/lib"
)

// A staged lease is a private copy of a committed root. Review, checkpoints,
// receipts and the generation belong to publication, so statements here
// commit only to the copy and keep the base generation.

// recordChanges records the tables the authorizer lets an agent write.
// Host-owned objects are never part of a staged change set.
func (s *workspaceStore) recordChanges(ctx context.Context) error {
	schema, err := s.agentSchema(ctx)
	if err != nil {
		return err
	}
	seq, err := s.agentSequences(ctx)
	if err != nil {
		return err
	}
	s.stagedSchema = schema
	s.stagedSeq = seq
	s.stagedDropped = map[string]bool{}
	if err := s.leases["main"].Staged(StagedClose{Opened: schema, Closed: schema}); err != nil {
		return err
	}
	return sqlconn.Access(s.c, func(raw sqlconn.Control) error {
		session, err := raw.NewSession("main", func(table string) bool { return !s.policy.Reserved(table) })
		s.staged = session
		return err
	})
}

// check authorizes one statement on a recording connection. The change
// session reads the columns of each table the statement writes, and
// evaluates column defaults after ALTER TABLE ADD COLUMN, while the
// statement steps under this authorizer.
func (s *workspaceStore) check(p *admit.Plan) sqlite.AuthorizerFn {
	if s.staged == nil {
		return p.Check
	}
	return func(code sqlite.AuthorizerActionCode, x, y, db, origin string) sqlite.AuthorizerReturnCode {
		if origin == "" && p.Persistent() {
			if p.Writes[admit.Object{DB: "main", Name: schema.Fold(y)}] {
				if c, wx, wy, wdb := sqlite.SessionTableInfo("main", y); code == c && x == wx && y == wy && db == wdb {
					return sqlite.AuthorizerOK
				}
			}
			if c, wx, wy, wdb := sqlite.SessionDefaults(); code == c && x == wx && y == wy && db == wdb {
				return sqlite.AuthorizerOK
			}
		}
		return p.Check(code, x, y, db, origin)
	}
}

// agentSchema digests the main schema objects an agent may create or drop.
// DDL is outside changesets, so publication compares this instead.
func (s *workspaceStore) agentSchema(ctx context.Context) ([32]byte, error) {
	var sum [32]byte
	rows, err := s.c.QueryContext(ctx, "SELECT type,name,tbl_name,coalesce(sql,'') FROM main.sqlite_schema ORDER BY type,name")
	if err != nil {
		return sum, err
	}
	defer func() { _ = rows.Close() }()
	h := sha256.New()
	for rows.Next() {
		var kind, name, table, ddl string
		if err := rows.Scan(&kind, &name, &table, &ddl); err != nil {
			return sum, err
		}
		if s.policy.Reserved(name) || s.policy.Reserved(table) {
			continue
		}
		for _, field := range []string{kind, name, table, ddl} {
			fmt.Fprintf(h, "%d:%s", len(field), field)
		}
	}
	if err := rows.Err(); err != nil {
		return sum, err
	}
	copy(sum[:], h.Sum(nil))
	return sum, nil
}

// recordedRows returns the row changes a session recorded. SQLite cannot give
// them for a table whose columns changed and changed back while it recorded.
// Publication compares the images themselves, so nothing is lost: those tables
// are copied from the staged image instead of replayed.
func recordedRows(session *sqlite.Session) ([]byte, error) {
	rows, err := session.Changeset()
	var refused *sqlite.Error
	if errors.As(err, &refused) && refused.Code()&255 == lib.SQLITE_SCHEMA {
		return nil, nil
	}
	return rows, err
}

// settleStaged hands the connection's changeset to the stage owner. It runs
// after any open transaction rolled back, so only committed staged work counts.
func (s *workspaceStore) settleStaged(ctx context.Context, rolledBack bool) error {
	session := s.staged
	s.staged = nil
	committed := s.stagedCommitted
	s.stagedCommitted = false
	out := StagedClose{Opened: s.stagedSchema, Closed: s.stagedSchema, Committed: committed}
	err := sqlconn.Access(s.c, func(sqlconn.Control) error {
		defer session.Delete()
		if !rolledBack {
			return fail(Uncertain, "staged transaction did not roll back")
		}
		var err error
		out.Changeset, err = recordedRows(session)
		return err
	})
	if err != nil {
		_ = s.leases["main"].Staged(StagedClose{Failed: true})
		return err
	}
	if committed {
		if out.Closed, err = s.agentSchema(ctx); err != nil {
			_ = s.leases["main"].Staged(StagedClose{Failed: true})
			return err
		}
		afterSeq, err := s.agentSequences(ctx)
		if err != nil {
			return err
		}
		out.SequenceChanged = !maps.Equal(s.stagedSeq, afterSeq)
	}
	out.Written = s.stagedWritten
	out.Inputs = s.stagedInputs
	if len(s.stagedDropped) > 0 {
		out.DroppedTables = slices.Sorted(maps.Keys(s.stagedDropped))
	}
	return s.leases["main"].Staged(out)
}

func (s *workspaceStore) agentSequences(ctx context.Context) (map[string]int64, error) {
	return readAgentSequences(ctx, s.c, s.policy)
}

func readAgentSequences(ctx context.Context, c *sql.Conn, policy admit.Policy) (map[string]int64, error) {
	var exists bool
	if err := c.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM main.sqlite_schema WHERE name='sqlite_sequence')").Scan(&exists); err != nil {
		return nil, err
	}
	if !exists {
		return nil, nil
	}
	rows, err := c.QueryContext(ctx, "SELECT name, seq FROM main.sqlite_sequence ORDER BY name")
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := map[string]int64{}
	for rows.Next() {
		var name string
		var seq int64
		if err := rows.Scan(&name, &seq); err != nil {
			return nil, err
		}
		if policy.Reserved(name) || schema.IsIntentTable(name) {
			continue
		}
		out[name] = seq
	}
	return out, rows.Err()
}

func (s *workspaceStore) recordDroppedTables(ctx context.Context) error {
	rows, err := s.c.QueryContext(ctx, "SELECT name FROM main.howl_objects WHERE kind='table' AND name NOT IN (SELECT name FROM main.sqlite_schema WHERE type='table')")
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return err
		}
		if s.policy.Reserved(name) {
			continue
		}
		if s.tx.dropped == nil {
			s.tx.dropped = map[string]bool{}
		}
		s.tx.dropped[schema.Fold(name)] = true
	}
	return rows.Err()
}

func (s *workspaceStore) isStaged() bool { return s.leases["main"].Staged != nil }

func (s *session) beginStaged(ctx context.Context, p *admit.Plan, deps proof) (bool, error) {
	all := proof{}
	all.merge(s.store.tx.deps)
	all.merge(deps)
	if err := s.store.authorize(ctx, all); err != nil {
		return false, err
	}
	if err := s.store.acquireWriter(ctx); err != nil {
		return false, err
	}
	auto := s.store.autocommit()
	if auto {
		if _, err := s.store.c.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
			return false, err
		}
	}
	if err := s.store.pin(ctx); err != nil {
		return false, err
	}
	s.store.tx.mark(deps)
	return auto, nil
}

// flushStagedCommit records the changeset of a just-committed staged
// transaction while the staged writer lock is still held, preserving exact
// commit order across interleaved handles, then starts a fresh session.
func (s *workspaceStore) flushStagedCommit(ctx context.Context) error {
	if s.staged == nil {
		return nil
	}
	out := StagedClose{Opened: s.stagedSchema, Committed: true, Inputs: s.stagedInputs}
	err := sqlconn.Access(s.c, func(raw sqlconn.Control) error {
		session := s.staged
		s.staged = nil
		defer session.Delete()
		var csErr error
		out.Changeset, csErr = recordedRows(session)
		if csErr != nil {
			return csErr
		}
		next, nextErr := raw.NewSession("main", func(table string) bool { return !s.policy.Reserved(table) })
		if nextErr != nil {
			return nextErr
		}
		s.staged = next
		return nil
	})
	if err != nil {
		_ = s.leases["main"].Staged(StagedClose{Failed: true})
		return err
	}
	if out.Closed, err = s.agentSchema(ctx); err != nil {
		_ = s.leases["main"].Staged(StagedClose{Failed: true})
		return err
	}
	s.stagedCommitted = false
	return s.leases["main"].Staged(out)
}

func (s *session) finishStaged(ctx context.Context, sql string) error {
	if err := s.store.validateSchema(ctx, "main"); err != nil {
		return err
	}
	ids := s.store.tx.deps.roots(s.store.leases["main"].RootID)
	inputs := s.store.inputGenerations(s.store.tx.deps)
	delete(inputs, s.store.leases["main"].RootID)
	err := s.store.publish(ctx, ids, func() error {
		if err := ctx.Err(); err != nil {
			return err
		}
		_, err := s.store.c.ExecContext(context.WithoutCancel(ctx), sql)
		if err == nil {
			if s.store.tx.writes > 0 {
				s.store.stagedWritten = true
			}
			for id, generation := range inputs {
				if s.store.stagedInputs == nil {
					s.store.stagedInputs = map[string]int64{}
				}
				s.store.stagedInputs[id] = generation
			}
			for name := range s.store.tx.dropped {
				if s.store.stagedDropped == nil {
					s.store.stagedDropped = map[string]bool{}
				}
				s.store.stagedDropped[name] = true
			}
			s.store.tx = transaction{}
		}
		return err
	})
	if err != nil {
		return fmt.Errorf("staged commit: %w", err)
	}
	s.store.stagedCommitted = true
	flushErr := s.store.flushStagedCommit(context.WithoutCancel(ctx))
	s.store.releaseWriter()
	return errors.Join(flushErr, s.flush(ctx), s.store.deliverIntents(ctx))
}

var errNotStaged = errors.New("staged lease required")

// stagedStatement names the host's savepoint around one staged write. It
// is released before the statement returns, so it never nests with the
// program's own savepoints across statements.
const stagedStatement = "howl_staged_statement"

func (s *workspaceStore) openStatement(ctx context.Context) error {
	_, err := s.c.ExecContext(ctx, "SAVEPOINT "+stagedStatement)
	return err
}

func (s *workspaceStore) closeStatement(ctx context.Context, keep bool) error {
	ctx = context.WithoutCancel(ctx)
	var err error
	if !keep {
		_, err = s.c.ExecContext(ctx, "ROLLBACK TO "+stagedStatement)
	}
	_, release := s.c.ExecContext(ctx, "RELEASE "+stagedStatement)
	return errors.Join(err, release)
}

// chargeStatement charges the staged image's size after the statement, so
// quota exhaustion is the statement's error rather than a later commit's.
func (s *workspaceStore) chargeStatement(ctx context.Context, deps proof) error {
	ids := deps.roots(s.leases["main"].RootID)
	return s.publish(ctx, ids, func() error { return nil })
}

// abandonStaged rolls back the implicit transaction of a staged statement
// whose commit failed, so the failed statement leaves no effect.
func (s *session) abandonStaged(ctx context.Context) error {
	if !s.store.isStaged() || s.store.autocommit() {
		return nil
	}
	_, err := s.store.c.ExecContext(context.WithoutCancel(ctx), "ROLLBACK")
	s.discard(0)
	s.store.tx = transaction{}
	s.store.releaseWriter()
	return err
}
