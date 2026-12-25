package invariants_test

import (
	"strings"
	"testing"

	"github.com/lycaon/lycaon/test/contract/invariants"
	"github.com/lycaon/lycaon/test/contract/invariants/invariantstest"
	"github.com/lycaon/lycaon/test/contract/invariants/storedrecords"
)

// storedRecordsFixture is a store whose record reaches the write through a
// reader, a record parameter and a caller in another package.
var storedRecordsFixture = map[string]string{
	"lycaon/internal/db/schema.sql": `CREATE TABLE widgets (
    id TEXT PRIMARY KEY,
    name TEXT NOT NULL,
    revision INTEGER NOT NULL
) STRICT;
CREATE TABLE labels (
    widget_id TEXT PRIMARY KEY,
    label TEXT NOT NULL
) STRICT;
`,
	"lycaon/internal/db/queries/widgets.sql": `-- name: GetWidget :one
SELECT id, name, revision FROM widgets WHERE id = ?;

-- name: SetWidget :exec
UPDATE widgets SET name = sqlc.arg(name) WHERE id = sqlc.arg(id);

-- name: SetWidgetAtRevision :execrows
UPDATE widgets SET name = sqlc.arg(name), revision = revision + 1
WHERE id = sqlc.arg(id) AND revision = sqlc.arg(revision);
`,
	"lycaon/internal/db/db.go": `package db

import (
	"context"
	"database/sql"
)

type Queries struct{ tx *sql.Tx }

type Widget struct {
	ID, Name string
	Revision int64
}

type SetWidgetParams struct{ Name, ID string }

type SetWidgetAtRevisionParams struct {
	Name, ID string
	Revision int64
}

func (q *Queries) WithTx(tx *sql.Tx) *Queries { return &Queries{tx: tx} }

func (q *Queries) GetWidget(ctx context.Context, id string) (Widget, error)          { return Widget{}, nil }
func (q *Queries) SetWidget(ctx context.Context, arg SetWidgetParams) error           { return nil }
func (q *Queries) SetWidgetAtRevision(ctx context.Context, arg SetWidgetAtRevisionParams) (int64, error) {
	return 1, nil
}
`,
	"lycaon/internal/store/store.go": `package store

import (
	"context"
	"database/sql"
	"errors"

	"github.com/lycaon/lycaon/internal/db"
)

type Widget struct{ ID, Name string }

type Store struct {
	database *sql.DB
	queries  *db.Queries
}

func load(ctx context.Context, q *db.Queries, id string) (Widget, error) {
	row, err := q.GetWidget(ctx, id)
	return Widget{ID: row.ID, Name: row.Name}, err
}

func (s *Store) Get(ctx context.Context, id string) (Widget, error) {
	return load(ctx, s.queries, id)
}

func (s *Store) Change(ctx context.Context, id string, change func(*Widget)) error {
	tx, err := s.database.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	q := s.queries.WithTx(tx)
	widget, err := load(ctx, q, id)
	if err != nil {
		return err
	}
	change(&widget)
	if err := save(ctx, q, widget); err != nil {
		return err
	}
	return tx.Commit()
}

func save(ctx context.Context, q *db.Queries, widget Widget) error {
	return q.SetWidget(ctx, db.SetWidgetParams{Name: widget.Name, ID: widget.ID})
}

func (s *Store) Rename(ctx context.Context, id, name string) error {
	widget, err := s.Get(ctx, id)
	if err != nil {
		return err
	}
	return s.queries.SetWidget(ctx, db.SetWidgetParams{Name: name, ID: widget.ID})
}

func (s *Store) RenameIfUnchanged(ctx context.Context, id string) error {
	row, err := s.queries.GetWidget(ctx, id)
	if err != nil {
		return err
	}
	changed, err := s.queries.SetWidgetAtRevision(ctx, db.SetWidgetAtRevisionParams{Name: row.Name + "!", ID: id, Revision: row.Revision})
	if err == nil && changed == 0 {
		err = errors.New("the widget changed")
	}
	return err
}
`,
}

const replaceInStore = `
func (s *Store) Replace(ctx context.Context, widget Widget) error {
	tx, err := s.database.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	if err := save(ctx, s.queries.WithTx(tx), widget); err != nil {
		return err
	}
	return tx.Commit()
}
`

func TestStoredRecordsFollowWhatIsWrittenToItsRead(t *testing.T) {
	const store = "lycaon/internal/store/store.go"
	const service = "lycaon/internal/service/service.go"
	rule := invariantstest.Rule(t, storedrecords.Family, "what-is-written-back-was-read-in-its-transaction")
	check := func(files map[string]string, want invariantstest.Outcome, violations ...string) {
		t.Helper()
		res := invariants.Evaluate(invariantstest.Fixture(t, files), invariantstest.Bare(rule))
		invariantstest.Expect(t, res, want, len(violations))
		for i, key := range violations {
			if !strings.HasPrefix(res.Violations[i].Message, key+":") {
				t.Errorf("violation %d = %q, want %s", i, res.Violations[i], key)
			}
		}
	}
	check(storedRecordsFixture, invariantstest.Passes)

	early := strings.Replace(storedRecordsFixture[store], "widget, err := load(ctx, q, id)", "widget, err := s.Get(ctx, id)", 1)
	check(invariantstest.With(storedRecordsFixture, map[string]string{store: early}), invariantstest.Violates, "internal/store/store.go:Change SetWidget")

	check(invariantstest.With(storedRecordsFixture, map[string]string{
		store: storedRecordsFixture[store] + replaceInStore,
		service: `package service

import (
	"context"

	"github.com/lycaon/lycaon/internal/store"
)

func Shout(ctx context.Context, st *store.Store, id string) error {
	widget, err := st.Get(ctx, id)
	if err != nil {
		return err
	}
	widget.Name += "!"
	return st.Replace(ctx, widget)
}
`,
	}), invariantstest.Violates, "internal/service/service.go:Shout SetWidget")
}

// writtenInCode holds a function that reads a widget's name and one that
// stores it, with statements written in code; BODY stands for what is judged.
const writtenInCode = `package written

import (
	"context"
	"database/sql"
	_ "embed"
	"errors"
	"strings"
)

type execer interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

var errChanged = errors.New("the widget changed")

type widget struct {
	name     string
	revision int64
}

type row interface{ Scan(...any) error }

func scanWidget(r row) (widget, error) {
	var w widget
	return w, r.Scan(&w.name, &w.revision)
}

const columns = "name, revision"

func read(ctx context.Context, x execer, id string) (widget, error) {
	return scanWidget(x.QueryRowContext(ctx, "SELECT "+columns+" FROM widgets WHERE id = ?", id))
}

func run(ctx context.Context, x execer, statement string, args ...any) error {
	_, err := x.ExecContext(ctx, statement, args...)
	return err
}

EXTRA

func Change(ctx context.Context, database *sql.DB, id string) error {
	tx, err := database.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	BODY
	return tx.Commit()
}

func Shorten(name string) string { return strings.TrimSpace(name) }
`

func TestStoredRecordsReadStatementsWrittenInCode(t *testing.T) {
	const file = "lycaon/internal/written/written.go"
	const change = "internal/written/written.go:Change statement on widgets"
	rule := invariantstest.Rule(t, storedrecords.Family, "what-is-written-back-was-read-in-its-transaction")
	const setColumn = `func setColumn(ctx context.Context, x execer, column, value, id string) error {
	_, err := x.ExecContext(ctx, "UPDATE widgets SET "+column+" = ? WHERE id = ?", value, id)
	return err
}`
	const embedded = `//go:embed rename.sql
var renameSQL string`
	const listed = `var changes = []struct{ name, statement string }{
	{"rename", "UPDATE widgets SET name = ? WHERE id = ?"},
}`
	const claim = `func claim(ctx context.Context, tx *sql.Tx, w widget, id string) (bool, error) {
	result, err := tx.ExecContext(ctx, "UPDATE widgets SET revision = revision + 1 WHERE id = ? AND revision = ?", id, w.revision)
	if err != nil {
		return false, err
	}
	n, err := result.RowsAffected()
	return n == 1, err
}

func rename(ctx context.Context, tx *sql.Tx, w widget, id string) error {
	_, err := tx.ExecContext(ctx, "UPDATE widgets SET name = ? WHERE id = ?", w.name, id)
	return err
}`
	const rename = `rename(ctx, tx, w, id); err != nil {
		return err
	}`
	const readFirst = `w, err := read(ctx, database, id)
	if err != nil {
		return err
	}
	`
	for _, tc := range []struct {
		name, body string
		violation  string
		extra      string
	}{
		{"read in the transaction", `w, err := read(ctx, tx, id)
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, "UPDATE widgets SET name = ? WHERE id = ?", w.name+"!", id); err != nil {
		return err
	}`, "", ""},
		{"read before the transaction", `w, err := read(ctx, database, id)
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, "UPDATE widgets SET name = ? WHERE id = ?", w.name+"!", id); err != nil {
		return err
	}`, change, ""},
		{"written through a helper", `w, err := read(ctx, database, id)
	if err != nil {
		return err
	}
	if err := run(ctx, tx, "UPDATE widgets SET name = ? WHERE id = ?", Shorten(w.name), id); err != nil {
		return err
	}`, change, ""},
		{"written with a prepared statement", `var name string
	if err := database.QueryRowContext(ctx, "SELECT name FROM widgets WHERE id = ?", id).Scan(&name); err != nil {
		return err
	}
	stmt, err := tx.PrepareContext(ctx, "INSERT INTO widgets (id, name, revision) VALUES (?, ?, 1) ON CONFLICT (id) DO UPDATE SET name = excluded.name")
	if err != nil {
		return err
	}
	if _, err := stmt.ExecContext(ctx, id, name); err != nil {
		return err
	}`, change, ""},
		{"only the key was read", `var found string
	if err := database.QueryRowContext(ctx, "SELECT id FROM widgets WHERE id = ?", id).Scan(&found); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, "UPDATE widgets SET name = 'new' WHERE id = ?", found); err != nil {
		return err
	}`, "", ""},
		{"a condition refuses a changed row", `w, err := read(ctx, database, id)
	if err != nil {
		return err
	}
	result, err := tx.ExecContext(ctx, "UPDATE widgets SET name = ?, revision = revision + 1 WHERE id = ? AND revision = ?", w.name+"!", id, w.revision)
	if err != nil {
		return err
	}
	if n, err := result.RowsAffected(); err != nil || n == 0 {
		return errors.Join(err, errChanged)
	}`, "", ""},
		{"nobody reads that the row was refused", `w, err := read(ctx, database, id)
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, "UPDATE widgets SET name = ?, revision = revision + 1 WHERE id = ? AND revision = ?", w.name+"!", id, w.revision); err != nil {
		return err
	}`, change, ""},
		{"a column named by its callers", `if err := setColumn(ctx, tx, "name", "new", id); err != nil {
		return err
	}`, "", setColumn},
		{"a column known only at run time", `if err := setColumn(ctx, tx, id, "new", id); err != nil {
		return err
	}`, "internal/written/written.go:setColumn statement on widgets", setColumn},
		{"the failure of a read is stored", `_, failed := read(ctx, database, id)
	if _, err := tx.ExecContext(ctx, "UPDATE widgets SET name = ? WHERE id = ?", failed.Error(), id); err != nil {
		return err
	}`, "", ""},
		{"another function refuses a changed row first", readFirst + `if ok, err := claim(ctx, tx, w, id); err != nil || !ok {
		return errors.Join(err, errChanged)
	}
	if err := ` + rename, "", claim},
		{"a changed row is refused only sometimes", readFirst + `if w.name == "" {
		if ok, err := claim(ctx, tx, w, id); err != nil || !ok {
			return errors.Join(err, errChanged)
		}
	}
	if err := ` + rename, change, claim},
		{"nobody asks whether the row was refused", readFirst + `_, err = claim(ctx, tx, w, id)
	if err := ` + rename, change, claim},
		{"a row read together with one that is checked", `var label string
	var revision int64
	if err := database.QueryRowContext(ctx, "SELECT l.label, w.revision FROM labels l JOIN widgets w ON w.id = l.widget_id WHERE w.id = ?", id).Scan(&label, &revision); err != nil {
		return err
	}
	if ok, err := claim(ctx, tx, widget{revision: revision}, id); err != nil || !ok {
		return errors.Join(err, errChanged)
	}
	if _, err := tx.ExecContext(ctx, "UPDATE labels SET label = ? WHERE widget_id = ?", label+"!", id); err != nil {
		return err
	}`, "", claim},
		{"written with an embedded file", readFirst + `if _, err := tx.ExecContext(ctx, renameSQL, w.name+"!", id); err != nil {
		return err
	}`, change, embedded},
		{"written with a listed statement", readFirst + `for _, one := range changes {
		if _, err := tx.ExecContext(ctx, one.statement, w.name+"!", id); err != nil {
			return err
		}
	}`, change, listed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			files := invariantstest.With(storedRecordsFixture, map[string]string{
				file:                                 strings.NewReplacer("BODY", tc.body, "EXTRA", tc.extra).Replace(writtenInCode),
				"lycaon/internal/written/rename.sql": "UPDATE widgets SET name = ? WHERE id = ?;\n",
			})
			res := invariants.Evaluate(invariantstest.Fixture(t, files), invariantstest.Bare(rule))
			if tc.violation == "" {
				invariantstest.Expect(t, res, invariantstest.Passes, 0)
				return
			}
			invariantstest.Expect(t, res, invariantstest.Violates, 1)
			if !strings.HasPrefix(res.Violations[0].Message, tc.violation+":") {
				t.Errorf("violation = %q, want %s", res.Violations[0], tc.violation)
			}
		})
	}
}
