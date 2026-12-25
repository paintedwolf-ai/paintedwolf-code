package shell

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/lycaon/lycaon/internal/howl/internal/admit"
	"github.com/lycaon/lycaon/internal/howl/internal/sqlconn"
)

// An undo has one rule: it returns each table whose saved rows the last such
// transaction removed or replaced to how it was saved before, under the name it
// had. Everything else that transaction or a later one made stays, a table's
// new name and a dropped view included, because no saved row was lost by it.
//
// SQLite rolls the copy back with the user's effects, including savepoints.
func (s *workspaceStore) checkpoint(ctx context.Context, w Write) (err error) {
	generation := w.Generation + 1
	if err := sqlconn.Change(ctx, s.c, "SAVEPOINT howl_capture"); err != nil {
		return err
	}
	prevCovered := s.tx.covered
	released := false
	defer func() {
		if err != nil {
			s.tx.covered = prevCovered
			if !released && !s.autocommit() {
				err = errors.Join(err,
					sqlconn.Change(context.WithoutCancel(ctx), s.c, "ROLLBACK TO howl_capture"),
					sqlconn.Change(context.WithoutCancel(ctx), s.c, "RELEASE howl_capture"),
				)
			}
		}
	}()
	if err := s.clearCheckpoints(ctx, generation); err != nil {
		return err
	}
	copies := 0
	for _, name := range w.Objects {
		if w.PriorRows[name] == 0 || s.tx.covered[name] {
			continue
		}
		before := s.tx.saved[name]
		if before == nil {
			if before, err = s.savedLayout(ctx, name, generation); err != nil {
				return err
			}
		}
		saved, err := s.capture(ctx, name, before)
		if err != nil {
			return err
		}
		s.tx.cover(name)
		if saved {
			copies++
		}
	}
	if copies == 0 {
		// Nothing saved is lost, so the previous undo stays.
		if err := sqlconn.Change(ctx, s.c, "ROLLBACK TO howl_capture"); err != nil {
			return err
		}
	}
	released = true
	return sqlconn.Change(ctx, s.c, "RELEASE howl_capture")
}

func (s *workspaceStore) checkpointOne(ctx context.Context, name string, before *committed) (err error) {
	if err := sqlconn.Change(ctx, s.c, "SAVEPOINT howl_capture"); err != nil {
		return err
	}
	released := false
	defer func() {
		if err != nil && !released && !s.autocommit() {
			err = errors.Join(err,
				sqlconn.Change(context.WithoutCancel(ctx), s.c, "ROLLBACK TO howl_capture"),
				sqlconn.Change(context.WithoutCancel(ctx), s.c, "RELEASE howl_capture"),
			)
		}
	}()
	if err := s.clearCheckpoints(ctx, before.Generation); err != nil {
		return err
	}
	saved, err := s.capture(ctx, name, before)
	if err != nil {
		return err
	}
	if !saved {
		if err := sqlconn.Change(ctx, s.c, "ROLLBACK TO howl_capture"); err != nil {
			return err
		}
	}
	released = true
	if err := sqlconn.Change(ctx, s.c, "RELEASE howl_capture"); err != nil {
		return err
	}
	s.tx.cover(name)
	return nil
}

// Restore is host-only. The approval binds both the current destination
// generation and the exact preceding images, including intervening changes.
func Restore(ctx context.Context, in Invocation, expectedGeneration int64) (Result, error) {
	return runTransfer(ctx, in, func(ctx context.Context, s *session) error {
		if err := s.checkDelivery(ctx); err != nil {
			return err
		}
		if expectedGeneration != s.store.generations["main"] {
			return fail(Stale, "stale restore request")
		}
		if err := s.store.acquireWriter(ctx); err != nil {
			return err
		}
		if err := sqlconn.Change(ctx, s.store.c, "PRAGMA foreign_keys=OFF; BEGIN IMMEDIATE"); err != nil {
			return err
		}
		if err := s.store.pin(ctx); err != nil {
			return err
		}
		w := Write{Destructive: true, RootID: s.store.leases["main"].RootID, Generation: expectedGeneration, PriorRows: map[string]int64{}}
		rows, err := s.store.c.QueryContext(ctx, "SELECT name,generation,digest FROM main.howl_checkpoint ORDER BY name")
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		hashes := map[string]string{}
		var sqlText strings.Builder
		for rows.Next() {
			var name, digest string
			var generation int64
			if err := rows.Scan(&name, &generation, &digest); err != nil {
				return err
			}
			if s.store.policy.Reserved(name) || generation > expectedGeneration || generation < 1 {
				return fail(Recovery, "invalid checkpoint")
			}
			deps, err := s.store.objects(ctx, "main", name)
			if err != nil {
				return err
			}
			if err := s.store.authorize(ctx, deps); err != nil {
				return err
			}
			s.store.tx.mark(deps)
			var exists bool
			if err := s.store.c.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM main.sqlite_schema WHERE name=? COLLATE NOCASE AND type='table')", name).Scan(&exists); err != nil {
				return err
			}
			if exists {
				var n int64
				if err := s.store.c.QueryRowContext(ctx, "SELECT count(*) FROM main."+quote(name)).Scan(&n); err != nil {
					return err
				}
				w.PriorRows[name] = n
			}
			w.Objects = append(w.Objects, name)
			hashes[name] = digest
			fmt.Fprintf(&sqlText, "RESTORE %s %d %s\n", quote(name), generation, digest)
		}
		if err := errors.Join(rows.Err(), rows.Close()); err != nil {
			return err
		}
		if len(w.Objects) == 0 {
			return fail(Missing, "no reversible checkpoint")
		}
		w.SQL = sqlText.String()
		for _, name := range w.Objects {
			if err := s.readCheckpoint(ctx, name, hashes[name], false); err != nil {
				return err
			}
		}
		// A previously granted decision only. An interactive review must
		// reject the current call and retry under a new generation check.
		w.Sources = s.store.tx.deps.ordered()
		if err := s.approve(ctx, w); err != nil {
			return err
		}
		for _, name := range w.Objects {
			if err := s.readCheckpoint(ctx, name, hashes[name], true); err != nil {
				return err
			}
		}
		// Check the entire restored set before publication. Suppress cascades
		// only on this dedicated restore connection while replacing tables.
		var invalid bool
		if err := s.store.c.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM pragma_foreign_key_check)").Scan(&invalid); err != nil {
			return err
		}
		if invalid {
			return fail(Admission, "inconsistent restored constraints")
		}
		if err := s.store.clearCheckpoints(ctx, -1); err != nil {
			return err
		}
		return s.finish(ctx, "COMMIT")
	})
}

func (s *session) readCheckpoint(ctx context.Context, name, digest string, apply bool) error {
	var descriptor string
	var generation int64
	var columns int
	if err := s.store.c.QueryRowContext(ctx, "SELECT generation,columns,descriptor FROM main.howl_checkpoint WHERE name=?", name).Scan(&generation, &columns, &descriptor); err != nil {
		return err
	}
	var m preimage
	if json.Unmarshal([]byte(descriptor), &m) != nil || m.Generation != generation || m.Root != s.store.leases["main"].RootID || admit.Fold(m.Table) != admit.Fold(name) {
		return fail(Recovery, "invalid checkpoint")
	}
	deps := proof{}
	for _, src := range m.Sources {
		deps.add(src)
	}
	if err := s.store.authorize(ctx, deps); err != nil {
		return err
	}
	if !apply {
		s.store.tx.mark(deps)
		var got string
		if err := wide([]*sql.Conn{s.store.c}, func() (err error) {
			got, err = s.store.preimageDigest(ctx, name, descriptor, columns, m.Rows)
			return err
		}); err != nil {
			return err
		}
		if got != digest {
			return fail(Recovery, "checkpoint content changed")
		}
		return nil
	}
	// #nosec G202 -- quote escapes object and stored column names. Backup names use fixed hex digits.
	text := "DROP TABLE IF EXISTS main." + quote(name)
	toks, _, err := sqlconn.Lex(s.store.c, text)
	if err != nil {
		return err
	}
	plan, err := s.store.policy.Compile(ctx, s.store.c, text, toks)
	if err != nil {
		return err
	}
	for obj := range plan.Writes {
		if obj.DB != "main" || obj.Name != admit.Fold(name) {
			return fail(Admission, "checkpoint would change dependent objects")
		}
	}
	if err := sqlconn.Authorize(s.store.c, plan.Check); err != nil {
		return err
	}
	_, step := s.store.c.ExecContext(ctx, text)
	if err := errors.Join(step, sqlconn.Authorize(s.store.c, nil)); err != nil {
		return err
	}
	if err := s.store.record(ctx, plan, deps); err != nil {
		return err
	}
	created, err := createTable(ctx, s.store.c, m.Table, s.store.policy, m.DDL)
	if err != nil {
		return err
	}
	cols, err := storedColumns(ctx, s.store.c, m.Table)
	if err != nil {
		return err
	}
	from := make([]string, len(cols.names))
	for i := range from {
		from[i] = backupColumn(i)
	}
	if m.RowID {
		from = append(from, "rowid")
	} else {
		cols.rowid = ""
	}
	var r sql.Result
	if err := wide([]*sql.Conn{s.store.c}, func() (err error) {
		// #nosec G202 -- quote escapes object and stored column names. Backup names use fixed hex digits.
		r, err = s.store.c.ExecContext(ctx, "INSERT INTO main."+quote(m.Table)+"("+strings.Join(cols.all(), ",")+") SELECT "+strings.Join(from, ",")+" FROM main."+backupName(name)+" ORDER BY rowid")
		return err
	}); err != nil {
		return err
	}
	if n, err := r.RowsAffected(); err != nil {
		return err
	} else if n != m.Rows {
		return fail(Recovery, "incomplete restored table")
	}
	if m.Sequence.Valid {
		if _, err := s.store.c.ExecContext(ctx, "UPDATE main.sqlite_sequence SET seq=? WHERE name=?", m.Sequence.Int64, m.Table); err != nil {
			return err
		}
	}
	s.store.tx.mark(deps)
	s.result.recordSources(deps)
	return s.store.record(ctx, created, deps)
}
