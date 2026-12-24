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
`,
	"lycaon/internal/db/queries/widgets.sql": `-- name: GetWidget :one
SELECT id, name, revision FROM widgets WHERE id = ?;

-- name: SetWidget :exec
UPDATE widgets SET name = sqlc.arg(name) WHERE id = sqlc.arg(id);

-- name: SetWidgetAtRevision :exec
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
func (q *Queries) SetWidgetAtRevision(ctx context.Context, arg SetWidgetAtRevisionParams) error {
	return nil
}
`,
	"lycaon/internal/store/store.go": `package store

import (
	"context"
	"database/sql"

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
	return s.queries.SetWidgetAtRevision(ctx, db.SetWidgetAtRevisionParams{Name: row.Name + "!", ID: id, Revision: row.Revision})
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
