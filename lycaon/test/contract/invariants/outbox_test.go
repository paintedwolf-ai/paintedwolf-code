package invariants_test

import (
	"github.com/lycaon/lycaon/test/contract/invariants/invariantstest"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/test/contract/invariants"
	"github.com/lycaon/lycaon/test/contract/invariants/outbox"
)

// outboxFixture is a module shaped like the host's persistence: sqlc
// queries, an outbox with EnqueueTx, stores that write through both, and
// callers reaching them through interfaces.
var outboxFixture = map[string]string{
	"lycaon/internal/db/queries/widgets.sql": `-- name: InsertWidget :exec
-- Callers that insert into audits do so in their own query.
INSERT INTO widgets (id) VALUES (?);

-- name: UpdateWidget :exec
UPDATE widgets SET name = ? WHERE id = ?;

-- name: InsertAudit :exec
INSERT INTO audits (id) VALUES (?);
`,
	"lycaon/internal/db/db.go": `package db

import (
	"context"
	"database/sql"
)

type Queries struct{ tx *sql.Tx }

func New(tx *sql.Tx) *Queries { return &Queries{tx: tx} }

func (q *Queries) InsertWidget(ctx context.Context) error { return nil }
func (q *Queries) UpdateWidget(ctx context.Context) error { return nil }
func (q *Queries) InsertAudit(ctx context.Context) error  { return nil }
`,
	"lycaon/internal/eventoutbox/outbox.go": `package eventoutbox

import (
	"context"
	"database/sql"
)

type Outbox struct{}

func (o *Outbox) EnqueueTx(ctx context.Context, tx *sql.Tx, topic string) error { return nil }
`,
	"lycaon/internal/store/store.go": `package store

import (
	"context"
	"database/sql"

	"github.com/lycaon/lycaon/internal/db"
)

type enqueuer interface {
	EnqueueTx(ctx context.Context, tx *sql.Tx, topic string) error
}

type Store struct{ out enqueuer }

// CreateWidget announces its write: widgets carries events.
func (s *Store) CreateWidget(ctx context.Context, tx *sql.Tx) error {
	if err := db.New(tx).InsertWidget(ctx); err != nil {
		return err
	}
	if err := s.recordCreation(ctx); err != nil {
		return err
	}
	return s.out.EnqueueTx(ctx, tx, "widget")
}

// recordCreation is covered by its announcing caller; the helper it calls is
// not handed the transaction, so its write stands alone.
func (s *Store) recordCreation(ctx context.Context) error {
	return s.auditWidget(ctx)
}

func (s *Store) auditWidget(ctx context.Context) error {
	return db.New(nil).UpdateWidget(ctx)
}

// CreateStampedWidget announces; the write it delegates is covered by it.
func (s *Store) CreateStampedWidget(ctx context.Context, tx *sql.Tx) error {
	if err := s.stampWidget(ctx, tx); err != nil {
		return err
	}
	return s.out.EnqueueTx(ctx, tx, "widget")
}

func (s *Store) stampWidget(ctx context.Context, tx *sql.Tx) error {
	return setWidgetName(ctx, db.New(tx))
}

// setWidgetName writes inside the transaction it is handed.
func setWidgetName(ctx context.Context, q *db.Queries) error {
	return q.UpdateWidget(ctx)
}

// RenameWidget changes an event-carrying row and announces nothing.
func (s *Store) RenameWidget(ctx context.Context, tx *sql.Tx) error {
	return db.New(tx).UpdateWidget(ctx)
}

// Log opens its own transaction and announces.
func (s *Store) Log(ctx context.Context) error {
	return s.CreateWidget(ctx, nil)
}

// MarkSeen writes an event-carrying row outside any announcing transaction.
func (s *Store) MarkSeen(ctx context.Context) error {
	return db.New(nil).UpdateWidget(ctx)
}

// RecordAudit writes a table no announcing function writes.
func (s *Store) RecordAudit(ctx context.Context, tx *sql.Tx) error {
	return db.New(tx).InsertAudit(ctx)
}
`,
	"lycaon/internal/service/service.go": `package service

import (
	"context"
	"database/sql"

	"github.com/lycaon/lycaon/internal/store"
)

// Touch reaches an announcing store method and an unrelated silent one; the
// first announces in its own transaction and does not cover the second.
func Touch(ctx context.Context, st *store.Store) error {
	if err := st.Log(ctx); err != nil {
		return err
	}
	return st.MarkSeen(ctx)
}

// widgets is satisfied by *store.Store.
type widgets interface {
	CreateWidget(ctx context.Context, tx *sql.Tx) error
}

// Rebuild reaches the announcing store method through an interface.
func Rebuild(ctx context.Context, tx *sql.Tx, w widgets) error {
	return w.CreateWidget(ctx, tx)
}
`,
	"lycaon/internal/cache/cache.go": `package cache

// Cache has a method named like a mutating query; it writes nothing.
type Cache struct{ n int }

func (c *Cache) UpdateWidget() { c.n++ }

// Warm calls it; a name-matching scan would call this a widgets writer.
func Warm(c *Cache) { c.UpdateWidget() }

// RenameWidget shares a silent mutator's name and is unrelated to it.
func RenameWidget() {}

// CreateWidget shares an announcing method's name and announces nothing.
func CreateWidget() {}

// Refresh calls the look-alike, not the store's announcing method.
func Refresh() { CreateWidget(); RenameWidget() }
`,
}

// The scan resolves calls by type: unannounced writes to an event-carrying
// table are reported (one with no announcing caller, one whose caller's only
// announce runs in another package's transaction, and a helper below an
// announcing caller that is not handed its transaction). Helpers inside an
// announcing transaction, look-alike names, interface dispatch to an
// announcing store, and a table no announcing writer makes event-carrying
// are not.
func TestOutboxScanResolvesCallsByType(t *testing.T) {
	t.Parallel()
	corpus := invariantstest.Fixture(t, outboxFixture)
	res := invariants.Evaluate(corpus, invariantstest.Bare(invariantstest.Rule(t, outbox.Family, "mutators-announce-their-transition")))
	invariantstest.Expect(t, res, invariantstest.Violates, 3)
	for i, key := range []string{
		"internal/store/store.go:MarkSeen",
		"internal/store/store.go:RenameWidget",
		"internal/store/store.go:auditWidget",
	} {
		if !strings.HasPrefix(res.Violations[i].Message, key+" writes widgets ") {
			t.Errorf("violation %d = %q, want %s writing widgets", i, res.Violations[i], key)
		}
	}
	invariantstest.Expect(t, invariants.Evaluate(corpus, invariantstest.Rule(t, outbox.Family, "enqueues-take-a-mutation-transaction")), invariantstest.Passes, 0)
}

// The family invariantstest.Fails on each kind of drift.
func TestOutboxClosureFailsClosed(t *testing.T) {
	t.Parallel()
	mutators := invariantstest.Bare(invariantstest.Rule(t, outbox.Family, "mutators-announce-their-transition"))
	exempted := mutators
	exempted.Exempt = []invariants.Exemption{{Key: "internal/store/store.go:CreateWidget", Reason: "fixture"}}
	for name, tc := range map[string]struct {
		rule  invariants.Invariant
		files map[string]string
		want  invariantstest.Outcome
	}{
		"seeded violation": {rule: mutators, files: outboxFixture, want: invariantstest.Violates},
		"renamed anchor": {rule: mutators, files: invariantstest.With(outboxFixture, map[string]string{
			"lycaon/internal/eventoutbox/outbox.go": strings.ReplaceAll(outboxFixture["lycaon/internal/eventoutbox/outbox.go"], "EnqueueTx", "Enqueue"),
		}), want: invariantstest.MissesAnchor},
		"stale exemption": {rule: exempted, files: outboxFixture, want: invariantstest.StaleExemption},
		"empty corpus":    {rule: mutators, files: invariantstest.With(outboxFixture, map[string]string{"lycaon/internal/db/queries/widgets.sql": ""}), want: invariantstest.Fails},
		"unparsable file": {rule: mutators, files: invariantstest.With(outboxFixture, map[string]string{
			"lycaon/internal/store/broken.go": "package store\n\nfunc broken( {\n",
		}), want: invariantstest.Fails},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			invariantstest.Expect(t, invariants.Evaluate(invariantstest.Fixture(t, tc.files), tc.rule), tc.want, 0)
		})
	}
}

// openRunFixture has a table with a run, the doors that ask the run, and
// stores that write with and without asking.
var openRunFixture = map[string]string{
	invariants.SchemaPath: `CREATE TABLE workflow_runs (id TEXT PRIMARY KEY);
CREATE TABLE jobs (id TEXT PRIMARY KEY, run_id TEXT REFERENCES workflow_runs(id), done INTEGER);
CREATE TABLE notes (id TEXT PRIMARY KEY);
`,
	"lycaon/internal/db/queries/jobs.sql": `-- name: InsertJob :exec
INSERT INTO jobs (id, run_id) VALUES (?, ?);

-- name: MoveJob :exec
UPDATE jobs SET run_id = ? WHERE id = ?;

-- name: FinishJob :exec
UPDATE jobs SET done = 1 WHERE run_id = ?;

-- name: InsertNote :exec
INSERT INTO notes (id) VALUES (?);
`,
	"lycaon/internal/db/db.go": `package db

import "context"

type Queries struct{}

func (q *Queries) InsertJob(ctx context.Context) error  { return nil }
func (q *Queries) MoveJob(ctx context.Context) error    { return nil }
func (q *Queries) FinishJob(ctx context.Context) error  { return nil }
func (q *Queries) InsertNote(ctx context.Context) error { return nil }
`,
	"lycaon/internal/workflow/runstate/open_run.go": `package runstate

import (
	"context"

	"github.com/lycaon/lycaon/internal/db"
)

func RequireOpenRun(ctx context.Context, q *db.Queries, runID string) error { return nil }

func RefuseEnded(status string) error { return nil }
`,
	"lycaon/internal/workflow/persistence/transactions.go": `package persistence

type Transactions struct{}

func (s *Transactions) revisionConflict() error { return nil }

func (s *Transactions) Commit() error { return s.revisionConflict() }
`,
	"lycaon/internal/store/store.go": `package store

import (
	"context"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/workflow/runstate"
)

func Add(ctx context.Context, q *db.Queries) error {
	if err := runstate.RequireOpenRun(ctx, q, "run"); err != nil {
		return err
	}
	return insert(ctx, q)
}

func insert(ctx context.Context, q *db.Queries) error { return q.InsertJob(ctx) }

func Finish(ctx context.Context, q *db.Queries) error { return q.FinishJob(ctx) }

func Note(ctx context.Context, q *db.Queries) error { return q.InsertNote(ctx) }
`,
	"lycaon/internal/other/other.go": `package other

import (
	"context"

	"github.com/lycaon/lycaon/internal/db"
)

func AddUnasked(ctx context.Context, q *db.Queries) error { return q.InsertJob(ctx) }

func MoveUnasked(ctx context.Context, q *db.Queries) error { return q.MoveJob(ctx) }
`,
}

// What gives a run a row without asking the run is reported; a helper of a
// function that asked, a change to a row the run has, and a table without a
// run are not.
func TestAdditionsAskTheirRun(t *testing.T) {
	t.Parallel()
	rule := invariantstest.Bare(invariantstest.Rule(t, outbox.RunFamily, "additions-ask-their-run"))
	res := invariants.Evaluate(invariantstest.Fixture(t, openRunFixture), rule)
	invariantstest.Expect(t, res, invariantstest.Violates, 2)
	for i, key := range []string{"internal/other/other.go:AddUnasked", "internal/other/other.go:MoveUnasked"} {
		if !strings.HasPrefix(res.Violations[i].Message, key+" adds jobs ") {
			t.Errorf("violation %d = %q, want %s adding jobs", i, res.Violations[i], key)
		}
	}
}
