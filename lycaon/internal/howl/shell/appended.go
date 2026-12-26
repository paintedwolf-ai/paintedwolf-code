package shell

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/howl/hardening"
	"github.com/lycaon/lycaon/internal/howl/internal/admit"
	"github.com/lycaon/lycaon/internal/howl/internal/sqlconn"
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
	// key holds key column positions for tables without an addressable rowid.
	key []int
	// staged is the precautionary copy table in main for a table without any
	// reachable row identity, promoted on the first destructive change or
	// dropped at commit.
	staged string
}

type tableAppends struct {
	runs [][2]int64
	keys [][]any
}

// appended tracks the rows an open transaction added across all remembered
// tables under one shared byte limit.
type appended struct {
	tables map[*committed]*tableAppends
	held   int
	err    error
}

type tableMark struct {
	runs    int
	lastEnd int64
	keys    int
}

type appendMark struct {
	tables map[*committed]tableMark
	held   int
	err    error
}

func (a *appended) table(b *committed) *tableAppends {
	if a.tables == nil {
		a.tables = map[*committed]*tableAppends{}
	}
	ta := &tableAppends{}
	a.tables[b] = ta
	return ta
}

func (a *appended) add(b *committed, d sqlite.SQLitePreUpdateData) {
	if d.Op != lib.SQLITE_INSERT || a.err != nil {
		return
	}
	ta := a.tables[b]
	if b.RowID {
		if ta != nil {
			if n := len(ta.runs); n > 0 && ta.runs[n-1][1] < math.MaxInt64 && ta.runs[n-1][1]+1 == d.NewRowID {
				ta.runs[n-1][1] = d.NewRowID
				return
			}
		}
		if a.held+16 > appendedBytes {
			a.err = fail(BudgetExceeded, "too many scattered rows added before a destructive change")
			return
		}
		if ta == nil {
			ta = a.table(b)
		}
		ta.runs = append(ta.runs, [2]int64{d.NewRowID, d.NewRowID})
		a.held += 16
		return
	}
	row := make([]any, d.Count())
	if err := d.New(row...); err != nil {
		a.err = err
		return
	}
	cost := 0
	for _, column := range b.key {
		cost += 32
		switch v := row[column].(type) {
		case string:
			cost += len(v)
		case []byte:
			cost += len(v)
		}
	}
	if a.held+cost > appendedBytes {
		a.err = fail(BudgetExceeded, "too many scattered rows added before a destructive change")
		return
	}
	key := make([]any, len(b.key))
	for i, column := range b.key {
		if raw, ok := row[column].([]byte); ok {
			key[i] = slices.Clone(raw)
		} else {
			key[i] = row[column]
		}
	}
	if ta == nil {
		ta = a.table(b)
	}
	ta.keys = append(ta.keys, key)
	a.held += cost
}

func (a *appended) snapshot() appendMark {
	m := appendMark{held: a.held, err: a.err}
	if len(a.tables) == 0 {
		return m
	}
	m.tables = make(map[*committed]tableMark, len(a.tables))
	for b, ta := range a.tables {
		tm := tableMark{runs: len(ta.runs), keys: len(ta.keys)}
		if tm.runs > 0 {
			tm.lastEnd = ta.runs[tm.runs-1][1]
		}
		m.tables[b] = tm
	}
	return m
}

func (a *appended) restore(m appendMark) {
	a.held = m.held
	a.err = m.err
	for b, ta := range a.tables {
		tm, ok := m.tables[b]
		if !ok {
			delete(a.tables, b)
			continue
		}
		ta.runs = ta.runs[:tm.runs]
		if tm.runs > 0 {
			ta.runs[tm.runs-1][1] = tm.lastEnd
		}
		clear(ta.keys[tm.keys:])
		ta.keys = ta.keys[:tm.keys]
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
		if w.PriorRows[name] == 0 {
			s.tx.cover(name)
			continue
		}
		before, err := s.savedLayout(ctx, name, w.Generation+1)
		if err != nil {
			return err
		}
		if !before.RowID && len(before.key) == 0 {
			if err := s.stageCopy(ctx, name, before); err != nil {
				return err
			}
		} else if err := s.watchAppends(ctx); err != nil {
			return err
		}
		s.tx.saved = maps.Clone(s.tx.saved)
		if s.tx.saved == nil {
			s.tx.saved = map[string]*committed{}
		}
		s.tx.saved[name] = before
	}
	if from, to, ok := renamedTable(p.Tokens); ok {
		s.tx.rename(from, to)
	}
	return nil
}

// rename moves both saved and covered facts with the renamed table and clears
// what either name held before.
func (tx *transaction) rename(from, to string) {
	if from == to {
		return
	}
	if tx.saved != nil {
		tx.saved = maps.Clone(tx.saved)
		if before := tx.saved[from]; before != nil {
			tx.saved[to] = before
		} else {
			delete(tx.saved, to)
		}
		delete(tx.saved, from)
	}
	if tx.covered != nil {
		tx.covered = maps.Clone(tx.covered)
		if tx.covered[from] {
			tx.covered[to] = true
		} else {
			delete(tx.covered, to)
		}
		delete(tx.covered, from)
	}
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
			name := admit.Fold(d.TableName)
			if s.tx.covered[name] {
				return
			}
			if before := s.tx.saved[name]; before != nil && before.staged == "" {
				s.tx.appends.add(before, d)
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
	if s.tx.appends.err != nil {
		return s.tx.appends.err
	}
	ta := s.tx.appends.tables[b]
	if ta == nil {
		return nil
	}
	backup := "main." + backupName(name)
	for _, run := range ta.runs {
		// #nosec G202 -- backupName uses a fixed prefix and a hex digest.
		if _, err := s.c.ExecContext(ctx, "DELETE FROM "+backup+" WHERE rowid BETWEEN ? AND ?", run[0], run[1]); err != nil {
			return err
		}
	}
	if len(ta.keys) == 0 {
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
	for _, key := range ta.keys {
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

func stagedName(name string) string {
	return fmt.Sprintf("howl_staged_%x", sha256.Sum256([]byte(admit.Fold(name))))
}

// stageCopy saves a precautionary copy of a table with no reachable row
// identity before its first addition. It is not an undo until a destructive
// change promotes it, rolls back with any enclosing savepoint, and is dropped
// at commit if never promoted.
func (s *workspaceStore) stageCopy(ctx context.Context, name string, b *committed) (err error) {
	current, err := storedColumns(ctx, s.c, name)
	if err != nil {
		return err
	}
	if len(current.names) < b.columns {
		return fail(Recovery, "changed table layout")
	}
	columns := make([]string, b.columns)
	for i := range columns {
		columns[i] = backupColumn(i)
	}
	staged := stagedName(b.Table)
	if err := sqlconn.Change(ctx, s.c, "SAVEPOINT howl_stage"); err != nil {
		return err
	}
	released := false
	defer func() {
		if err != nil && !released && !s.autocommit() {
			err = errors.Join(err,
				sqlconn.Change(context.WithoutCancel(ctx), s.c, "ROLLBACK TO howl_stage"),
				sqlconn.Change(context.WithoutCancel(ctx), s.c, "RELEASE howl_stage"),
			)
		}
	}()
	// #nosec G202 -- stagedName uses a fixed prefix and a hex digest; quote escapes stored names.
	if _, err := s.c.ExecContext(ctx, "CREATE TABLE main."+staged+"("+strings.Join(columns, ",")+")"); err != nil {
		return err
	}
	if err := wide([]*sql.Conn{s.c}, func() error {
		// #nosec G202 -- stagedName uses a fixed prefix and a hex digest; quote escapes stored names.
		_, err := s.c.ExecContext(ctx, "INSERT INTO main."+staged+"("+strings.Join(columns, ",")+") SELECT "+strings.Join(current.names[:b.columns], ",")+" FROM main."+quote(name))
		return err
	}); err != nil {
		return err
	}
	released = true
	if err := sqlconn.Change(ctx, s.c, "RELEASE howl_stage"); err != nil {
		return err
	}
	b.staged = staged
	return nil
}

// dropStaged removes precautionary copies that were never promoted to an undo.
func (s *workspaceStore) dropStaged(ctx context.Context) error {
	for _, b := range s.tx.saved {
		if b.staged == "" {
			continue
		}
		// #nosec G202 -- stagedName uses a fixed prefix and a hex digest.
		if _, err := s.c.ExecContext(ctx, "DROP TABLE IF EXISTS main."+b.staged); err != nil {
			return err
		}
	}
	return nil
}

func (s *workspaceStore) capture(ctx context.Context, name string, b *committed) (saved bool, _ error) {
	key := admit.Fold(b.Table)
	meta := b.preimage
	columns := make([]string, b.columns)
	for i := range columns {
		columns[i] = backupColumn(i)
	}
	if b.staged != "" {
		if _, err := s.c.ExecContext(ctx, "CREATE TABLE main."+strings.TrimPrefix(backupDDL(key, b.columns), "CREATE TABLE ")); err != nil {
			return false, err
		}
		err := wide([]*sql.Conn{s.c}, func() error {
			cols := strings.Join(columns, ",")
			// #nosec G202 -- backupName, stagedName, and backupColumn use fixed prefixes and hex/integer tokens.
			if _, err := s.c.ExecContext(ctx, "INSERT INTO main."+backupName(key)+"("+cols+") SELECT "+cols+" FROM main."+b.staged); err != nil {
				return err
			}
			// #nosec G202 -- stagedName uses a fixed prefix and a hex digest.
			if _, err := s.c.ExecContext(ctx, "DROP TABLE main."+b.staged); err != nil {
				return err
			}
			return s.finishCapture(ctx, key, b.columns, &meta)
		})
		return meta.Rows != 0, err
	}
	current, err := storedColumns(ctx, s.c, name)
	if err != nil {
		return false, err
	}
	if len(current.names) < b.columns {
		return false, fail(Recovery, "changed table layout")
	}
	target, source := "", current.names[:b.columns]
	if b.RowID {
		target, source = "rowid,", append([]string{current.rowid}, source...)
	}
	if _, err := s.c.ExecContext(ctx, "CREATE TABLE main."+strings.TrimPrefix(backupDDL(key, b.columns), "CREATE TABLE ")); err != nil {
		return false, err
	}
	err = wide([]*sql.Conn{s.c}, func() error {
		// #nosec G202 -- quote escapes stored names. Backup names are hex and rowid aliases are fixed.
		if _, err := s.c.ExecContext(ctx, "INSERT INTO main."+backupName(key)+"("+target+strings.Join(columns, ",")+") SELECT "+strings.Join(source, ",")+" FROM main."+quote(name)); err != nil {
			return err
		}
		if s.tx.saved[name] == b {
			if err := s.removeAppended(ctx, key, b, current.at); err != nil {
				return err
			}
		}
		return s.finishCapture(ctx, key, b.columns, &meta)
	})
	return meta.Rows != 0, err
}

func (s *workspaceStore) finishCapture(ctx context.Context, key string, columns int, meta *preimage) error {
	if err := s.c.QueryRowContext(ctx, "SELECT count(*) FROM main."+backupName(key)).Scan(&meta.Rows); err != nil {
		return err
	}
	if meta.Rows == 0 {
		_, err := s.c.ExecContext(ctx, "DROP TABLE main."+backupName(key))
		return err
	}
	descriptor, err := json.Marshal(*meta)
	if err != nil {
		return err
	}
	digest, err := s.preimageDigest(ctx, key, string(descriptor), columns, meta.Rows)
	if err != nil {
		return err
	}
	_, err = s.c.ExecContext(ctx, "INSERT INTO main.howl_checkpoint VALUES(?,?,?,?,?)", key, meta.Generation, digest, columns, string(descriptor))
	return err
}
