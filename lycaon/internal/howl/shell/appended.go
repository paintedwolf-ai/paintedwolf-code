package shell

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"maps"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/howl/hardening"
	"github.com/lycaon/lycaon/internal/howl/internal/admit"
	"github.com/lycaon/lycaon/internal/howl/schema"
	"modernc.org/sqlite"
	lib "modernc.org/sqlite/lib"
)

// appendedBytes bounds what one transaction remembers of its new rows.
const appendedBytes = 1 << 20

// committed is how a table was saved before the open transaction first wrote
// to it. Until the first change that needs an undo copy a transaction only
// adds rows, columns and indexes, so the saved table is what is there without
// the added rows.
type committed struct {
	preimage
	columns int
	// Rows with a rowid are added in runs. Other tables name them by key.
	key  []int
	runs [][2]int64
	keys [][]any
	held int
	err  error
}

func (b *committed) add(d sqlite.SQLitePreUpdateData) {
	if d.Op != lib.SQLITE_INSERT || b.err != nil {
		return
	}
	if b.RowID {
		if n := len(b.runs); n > 0 && b.runs[n-1][1]+1 == d.NewRowID {
			b.runs[n-1][1] = d.NewRowID
			return
		}
		b.runs = append(b.runs, [2]int64{d.NewRowID, d.NewRowID})
		b.held += 16
	} else {
		row := make([]any, d.Count())
		if err := d.New(row...); err != nil {
			b.err = err
			return
		}
		key := make([]any, len(b.key))
		for i, column := range b.key {
			key[i] = row[column]
			b.held += 32
			switch v := key[i].(type) {
			case string:
				b.held += len(v)
			case []byte:
				key[i] = slices.Clone(v)
				b.held += len(v)
			}
		}
		b.keys = append(b.keys, key)
	}
	if b.held > appendedBytes {
		b.runs, b.keys = nil, nil
		b.err = fail(BudgetExceeded, "too many scattered rows added before a destructive change")
	}
}

// remember notes how the tables of a write were saved, before a transaction
// that stays open changes them.
func (s *workspaceStore) remember(ctx context.Context, p *admit.Plan, w Write) error {
	if p.Intent != "" {
		return nil
	}
	for _, name := range w.Objects {
		if _, exists := w.PriorRows[name]; !exists {
			if w.Effects[name] == schema.EffectCreateTable {
				s.tx.cover(name)
			}
			continue
		}
		if s.tx.covered[name] || s.tx.saved[name] != nil {
			continue
		}
		before, err := s.savedLayout(ctx, name, w.Generation+1)
		if err != nil {
			return err
		}
		if before.err = s.watchAppends(ctx); before.err != nil {
			return before.err
		}
		s.tx.saved = maps.Clone(s.tx.saved)
		if s.tx.saved == nil {
			s.tx.saved = map[string]*committed{}
		}
		s.tx.saved[name] = before
	}
	if from, to, ok := renamedTable(p.Tokens); ok {
		s.tx.saved = maps.Clone(s.tx.saved)
		if before := s.tx.saved[from]; before != nil {
			delete(s.tx.saved, from)
			s.tx.saved[to] = before
		}
		if s.tx.covered[from] {
			s.tx.cover(to)
		}
	}
	return nil
}

// cover says that a table needs no undo copy in this transaction any more.
func (tx *transaction) cover(name string) {
	tx.covered = maps.Clone(tx.covered)
	if tx.covered == nil {
		tx.covered = map[string]bool{}
	}
	tx.covered[name] = true
}

func renamedTable(t []string) (from, to string, ok bool) {
	if len(t) > 0 && t[len(t)-1] == ";" {
		t = t[:len(t)-1]
	}
	n := len(t)
	if n < 6 || admit.Fold(t[0]) != "alter" || admit.Fold(t[n-3]) != "rename" || admit.Fold(t[n-2]) != "to" {
		return "", "", false
	}
	return admit.Identifier(t[n-4]), admit.Identifier(t[n-1]), true
}

func (s *workspaceStore) watchAppends(ctx context.Context) error {
	if s.appends != nil {
		return nil
	}
	release, err := s.in.Budget.Reserve(ctx, s.leases["main"].RootID, appendedBytes)
	if err != nil {
		return err
	}
	s.appends = release
	return s.c.Raw(func(raw any) error {
		hooks, ok := raw.(sqlite.HookRegisterer)
		if !ok {
			return errors.New("managed SQLite driver unavailable")
		}
		hooks.RegisterPreUpdateHook(func(d sqlite.SQLitePreUpdateData) {
			if d.DatabaseName != "main" {
				return
			}
			if before := s.tx.saved[admit.Fold(d.TableName)]; before != nil {
				before.add(d)
			}
		})
		return nil
	})
}

// savedLayout describes a table as it is now.
func (s *workspaceStore) savedLayout(ctx context.Context, name string, generation int64) (*committed, error) {
	deps, err := s.objects(ctx, "main", name)
	if err != nil {
		return nil, err
	}
	if err := s.authorize(ctx, deps); err != nil {
		return nil, err
	}
	s.tx.mark(deps)
	b := &committed{preimage: preimage{Generation: generation, Root: s.leases["main"].RootID, Sources: deps.ordered()}}
	if err := s.c.QueryRowContext(ctx, "SELECT name FROM main.howl_objects WHERE name=? AND kind='table'", name).Scan(&b.Table); err != nil {
		return nil, err
	}
	if b.DDL, err = declarations(ctx, s.c, b.Table); err != nil {
		return nil, err
	}
	var seq bool
	if err := s.c.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM main.sqlite_schema WHERE name='sqlite_sequence')").Scan(&seq); err != nil {
		return nil, err
	}
	if seq {
		err = s.c.QueryRowContext(ctx, "SELECT seq FROM main.sqlite_sequence WHERE name=?", b.Table).Scan(&b.Sequence)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return nil, err
		}
	}
	stored, err := storedColumns(ctx, s.c, b.Table)
	if err != nil {
		return nil, err
	}
	b.columns, b.RowID, b.key = len(stored.names), stored.rowid != "", stored.key
	return b, nil
}

// removeAppended takes the rows the open transaction added out of a fresh
// undo copy. The copy of a table without rowids holds its key columns by
// position among the stored ones.
func (s *workspaceStore) removeAppended(ctx context.Context, name string, b *committed, positions []int) error {
	if b.err != nil {
		return b.err
	}
	backup := "main." + backupName(name)
	for _, run := range b.runs {
		// #nosec G202 -- backupName uses a fixed prefix and a hex digest.
		if _, err := s.c.ExecContext(ctx, "DELETE FROM "+backup+" WHERE rowid BETWEEN ? AND ?", run[0], run[1]); err != nil {
			return err
		}
	}
	if len(b.keys) == 0 {
		return nil
	}
	list, match := make([]string, len(positions)), make([]string, len(positions))
	for i, p := range positions {
		list[i] = backupColumn(p)
		match[i] = list[i] + " IS ?"
	}
	const index = "main.howl_before_key"
	if _, err := s.c.ExecContext(ctx, "CREATE INDEX "+index+" ON "+backupName(name)+"("+strings.Join(list, ",")+")"); err != nil {
		return err
	}
	for _, key := range b.keys {
		// #nosec G202 -- backupName uses a fixed prefix and a hex digest.
		if _, err := s.c.ExecContext(ctx, "DELETE FROM "+backup+" WHERE "+strings.Join(match, " AND "), key...); err != nil {
			return err
		}
	}
	_, err := s.c.ExecContext(ctx, "DROP INDEX "+index)
	return err
}

// wide lets the host copy the row id beside every column a table may have.
func wide(conns []*sql.Conn, work func() error) (err error) {
	type saved struct {
		conn  *sql.Conn
		prior int
	}
	restores := make([]saved, 0, len(conns))
	defer func() {
		for i := len(restores) - 1; i >= 0; i-- {
			_, reset := sqlite.Limit(restores[i].conn, lib.SQLITE_LIMIT_COLUMN, restores[i].prior)
			err = errors.Join(err, reset)
		}
	}()
	for _, c := range conns {
		prior, limitErr := sqlite.Limit(c, lib.SQLITE_LIMIT_COLUMN, hardening.MaxColumns+1)
		if limitErr != nil {
			return limitErr
		}
		restores = append(restores, saved{conn: c, prior: prior})
	}
	return work()
}

func (s *workspaceStore) capture(ctx context.Context, name string, b *committed) (saved bool, _ error) {
	current, err := storedColumns(ctx, s.c, name)
	if err != nil {
		return false, err
	}
	if len(current.names) < b.columns {
		return false, fail(Recovery, "changed table layout")
	}
	target, source := "", current.names[:b.columns]
	columns := make([]string, b.columns)
	for i := range columns {
		columns[i] = backupColumn(i)
	}
	if b.RowID {
		target, source = "rowid,", append([]string{current.rowid}, source...)
	}
	key := admit.Fold(b.Table)
	if _, err := s.c.ExecContext(ctx, "CREATE TABLE main."+strings.TrimPrefix(backupDDL(key, b.columns), "CREATE TABLE ")); err != nil {
		return false, err
	}
	err = wide([]*sql.Conn{s.c}, func() error {
		// #nosec G202 -- quote escapes stored names. Backup names are hex and rowid aliases are fixed.
		if _, err := s.c.ExecContext(ctx, "INSERT INTO main."+backupName(key)+"("+target+strings.Join(columns, ",")+") SELECT "+strings.Join(source, ",")+" FROM main."+quote(name)); err != nil {
			return err
		}
		if err := s.removeAppended(ctx, key, b, current.at); err != nil {
			return err
		}
		if err := s.c.QueryRowContext(ctx, "SELECT count(*) FROM main."+backupName(key)).Scan(&b.Rows); err != nil {
			return err
		}
		if b.Rows == 0 {
			_, err := s.c.ExecContext(ctx, "DROP TABLE main."+backupName(key))
			return err
		}
		descriptor, err := json.Marshal(b.preimage)
		if err != nil {
			return err
		}
		digest, err := s.preimageDigest(ctx, key, string(descriptor), b.columns, b.Rows)
		if err != nil {
			return err
		}
		_, err = s.c.ExecContext(ctx, "INSERT INTO main.howl_checkpoint VALUES(?,?,?,?,?)", key, b.Generation, digest, b.columns, string(descriptor))
		return err
	})
	return b.Rows != 0, err
}
