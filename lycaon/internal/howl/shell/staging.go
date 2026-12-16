package shell

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"

	"github.com/lycaon/lycaon/internal/howl/internal/admit"
	"github.com/lycaon/lycaon/internal/howl/internal/sqlconn"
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
	s.stagedSchema = schema
	return sqlconn.Access(s.c, func(raw sqlconn.Control) error {
		session, err := raw.NewSession("main", func(table string) bool { return !s.policy.Reserved(table) })
		s.staged = session
		return err
	})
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

// settleStaged hands the connection's changeset to the stage owner. It runs
// after any open transaction rolled back, so only committed staged work counts.
func (s *workspaceStore) settleStaged(ctx context.Context, rolledBack bool) error {
	session := s.staged
	s.staged = nil
	out := StagedClose{Opened: s.stagedSchema}
	err := sqlconn.Access(s.c, func(sqlconn.Control) error {
		defer session.Delete()
		if !rolledBack {
			return fail(Uncertain, "staged transaction did not roll back")
		}
		var err error
		out.Changeset, err = session.Changeset()
		return err
	})
	if err != nil {
		return err
	}
	if out.Closed, err = s.agentSchema(ctx); err != nil {
		return err
	}
	return s.leases["main"].Staged(out)
}

func (s *workspaceStore) isStaged() bool { return s.leases["main"].Staged != nil }

func (s *session) beginStaged(ctx context.Context, p *admit.Plan, deps proof) (bool, error) {
	if p.Intent != "" {
		return false, fail(Unsupported, "edit requests are not staged")
	}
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

func (s *session) finishStaged(ctx context.Context, sql string) error {
	if err := s.store.validateSchema(ctx, "main"); err != nil {
		return err
	}
	ids := s.store.tx.deps.roots(s.store.leases["main"].RootID)
	err := s.store.publish(ctx, ids, func() error {
		if err := ctx.Err(); err != nil {
			return err
		}
		_, err := s.store.c.ExecContext(context.WithoutCancel(ctx), sql)
		if err == nil {
			s.store.tx = transaction{}
		}
		return err
	})
	if err != nil {
		return fmt.Errorf("staged commit: %w", err)
	}
	s.store.releaseWriter()
	return s.flush(ctx)
}

var errNotStaged = errors.New("staged lease required")
