package storedtext

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"

	"github.com/lycaon/lycaon/internal/db"
)

// Screening is the policy and the evidence that apply to one session now.
type Screening struct {
	// Redact masks every known secret and keeps the line breaks.
	Redact func(string) string
	// Blank masks them at their own length, so no line or byte moves.
	Blank func(string) string
	// Lasting is a digest of the rules and of the evidence that a restart
	// keeps, Passing one of the evidence it loses.
	Lasting, Passing string
}

// Pass is one screening of the copies one session holds.
type Pass struct {
	SessionID string
	// Generation orders the evidence of passes over one session tree.
	Generation    uint64
	Redact, Blank func(string) string
}

// Owner screens the copies its store keeps and returns how many it rewrote.
type Owner func(ctx context.Context, pass Pass) (int, error)

// Sweeper screens a session's stored copies as the declaration says.
type Sweeper struct {
	database db.ReadHandle
	mu       sync.Mutex
	screen   Screener
	owners   map[string]Owner
	keys     map[string][]string
	// passing is the evidence each session was last screened against that a
	// restart loses, so it is not stored.
	passing map[string]string
}

// Screener returns the screening of one session.
type Screener func(ctx context.Context, projectID, sessionID string) Screening

func New(database db.ReadHandle) *Sweeper {
	return &Sweeper{database: database, owners: map[string]Owner{}, keys: map[string][]string{}, passing: map[string]string{}}
}

// SetScreener installs the policy for sweeps and for the writes that settle a
// row. Without one only the owners run.
func (s *Sweeper) SetScreener(ctx context.Context, screen Screener) error {
	s.mu.Lock()
	s.screen = screen
	s.mu.Unlock()
	store, ok := s.database.(*db.Store)
	if !ok {
		return nil
	}
	var settled []db.SettledText
	for name, table := range Declared().Tables {
		for _, rows := range table.Screened {
			if rows.Settled != "" {
				settled = append(settled, db.SettledText{Table: name, Session: rows.Session, Settled: rows.Settled, Text: rows.Text, JSON: rows.JSON})
			}
		}
	}
	return store.ScreenSettledText(ctx, settled, func(projectID, sessionID, value string, isJSON bool) string {
		redact := screen(context.WithoutCancel(ctx), projectID, sessionID).Redact
		switch {
		case redact == nil:
			return value
		case isJSON:
			return ScreenJSON(value, redact)
		default:
			return redact(value)
		}
	})
}

// Bind installs the store that owns the columns declared under name.
func (s *Sweeper) Bind(name string, owner Owner) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.owners[name] = owner
}

// Unbound lists the declared owners that no store has claimed.
func (s *Sweeper) Unbound() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.DeleteFunc(Declared().Owners(), func(name string) bool { return s.owners[name] != nil })
}

// Sweep screens every copy the session holds and returns how many it rewrote.
// A failed or stopped pass stays recorded as owed. Recording that takes the
// writer, so a row that ended without this evidence is there to be read.
func (s *Sweeper) Sweep(ctx context.Context, sessionID string, generation uint64) (int, error) {
	began, err := s.begin(ctx, sessionID)
	if err != nil || began.current {
		return 0, err
	}
	pass := Pass{SessionID: sessionID, Generation: generation, Redact: began.screening.Redact, Blank: began.screening.Blank}
	rewritten := 0
	var failed error
	note := func(name string, n int, err error) {
		rewritten += n
		if err != nil {
			failed = errors.Join(failed, fmt.Errorf("%s: %w", name, err))
		}
	}
	if pass.Redact != nil {
		tables := Declared().Tables
		for _, name := range slices.Sorted(maps.Keys(tables)) {
			for _, rows := range tables[name].Screened {
				n, err := s.sweepRows(ctx, name, rows, pass)
				note(name, n, err)
			}
		}
	}
	for _, name := range Declared().Owners() {
		s.mu.Lock()
		owner := s.owners[name]
		s.mu.Unlock()
		if owner == nil {
			note(name, 0, errors.New("no store is bound"))
			continue
		}
		n, err := owner(ctx, pass)
		note(name, n, err)
	}
	if database, ok := s.database.(*db.Store); ok && rewritten > 0 {
		database.RequestWALTruncation()
	}
	if err := errors.Join(failed, ctx.Err()); err != nil {
		return rewritten, err
	}
	return rewritten, s.finish(ctx, sessionID, began)
}

// sweepRows finds the rows to change in a read snapshot, so that only those
// take the writer.
func (s *Sweeper) sweepRows(ctx context.Context, table string, rows Rows, pass Pass) (int, error) {
	keys, err := s.primaryKey(ctx, table)
	if err != nil {
		return 0, err
	}
	columns := rows.columns()
	found, err := s.hits(ctx, table, keys, columns, rows, pass)
	if err != nil {
		return 0, err
	}
	rewritten := 0
	var failed error
	for _, key := range found {
		if err := ctx.Err(); err != nil {
			return rewritten, errors.Join(failed, err)
		}
		changed, err := s.rewrite(ctx, table, keys, key, columns, rows, pass.Redact)
		if err != nil {
			failed = errors.Join(failed, err)
		}
		if changed {
			rewritten++
		}
	}
	return rewritten, failed
}

func (s *Sweeper) hits(ctx context.Context, table string, keys, columns []string, rows Rows, pass Pass) ([][]any, error) {
	tx, err := s.database.BeginReadTx(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	result, err := tx.QueryContext(ctx, `SELECT `+quoted(append(slices.Clone(keys), columns...))+` FROM "`+table+`" WHERE `+rows.where(), pass.SessionID) //nolint:gosec // Only declared identifiers form the statement.
	if err != nil {
		return nil, err
	}
	defer func() { _ = result.Close() }()
	var found [][]any
	for result.Next() {
		key, values, into := make([]any, len(keys)), make([]sql.NullString, len(columns)), []any{}
		for i := range key {
			into = append(into, &key[i])
		}
		for i := range values {
			into = append(into, &values[i])
		}
		if err := result.Scan(into...); err != nil {
			return nil, err
		}
		for i := range key {
			if text, ok := key[i].([]byte); ok {
				key[i] = string(text)
			}
		}
		for i, value := range values {
			if value.String != "" && rows.screen(i, value.String, pass.Redact) != value.String {
				found = append(found, key)
				break
			}
		}
	}
	return found, result.Err()
}

// columns are the ones to screen, texts first.
func (r Rows) columns() []string { return slices.Concat(r.Text, r.JSON) }

// screen masks one value of the i-th column, texts first.
func (r Rows) screen(i int, value string, redact func(string) string) string {
	if i < len(r.Text) {
		return redact(value)
	}
	return ScreenJSON(value, redact)
}

// rewrite screens one row inside its own write, so no change to it is lost.
func (s *Sweeper) rewrite(ctx context.Context, table string, keys []string, key []any, columns []string, rows Rows, redact func(string) string) (bool, error) {
	tx, err := s.database.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback() }()
	where := ` WHERE "` + strings.Join(keys, `" = ? AND "`) + `" = ?`
	values, into := make([]sql.NullString, len(columns)), []any{}
	for i := range values {
		into = append(into, &values[i])
	}
	err = tx.QueryRowContext(ctx, `SELECT `+quoted(columns)+` FROM "`+table+`"`+where, key...).Scan(into...)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	changed := false
	for i, column := range columns {
		if values[i].String == "" {
			continue
		}
		screened := rows.screen(i, values[i].String, redact)
		if screened == values[i].String {
			continue
		}
		err := replace(ctx, tx, table, column, screened, where, key, rows.SHA256)
		if err != nil && i >= len(rows.Text) {
			// A mask can be longer than its value and break the column's size
			// limit. Without the text around it the document is shorter.
			screened = ScreenJSON(values[i].String, func(text string) string {
				if redact(text) == text {
					return text
				}
				return ""
			})
			err = replace(ctx, tx, table, column, screened, where, key, rows.SHA256)
		}
		if err != nil {
			return false, fmt.Errorf("%s: %w", column, err)
		}
		changed = true
	}
	return changed, tx.Commit()
}

func replace(ctx context.Context, tx *sql.Tx, table, column, value, where string, key []any, digests map[string]string) error {
	set, args := `"`+column+`" = ?`, []any{value}
	for digest, covered := range digests {
		if covered == column {
			sum := sha256.Sum256([]byte(value))
			set, args = set+`, "`+digest+`" = ?`, append(args, hex.EncodeToString(sum[:]))
		}
	}
	_, err := tx.ExecContext(ctx, `UPDATE "`+table+`" SET `+set+where, append(args, key...)...) //nolint:gosec // Only declared identifiers form the statement.
	return err
}

func quoted(columns []string) string { return `"` + strings.Join(columns, `", "`) + `"` }

func (s *Sweeper) primaryKey(ctx context.Context, table string) ([]string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if keys := s.keys[table]; keys != nil {
		return keys, nil
	}
	rows, err := s.database.QueryContext(ctx, `SELECT name FROM pragma_table_info(?) WHERE pk > 0 ORDER BY pk`, table)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var keys []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, err
		}
		keys = append(keys, name)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(keys) == 0 {
		return nil, fmt.Errorf("table %s has no primary key", table)
	}
	s.keys[table] = keys
	return keys, nil
}
