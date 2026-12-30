package invariants_test

import (
	"strings"
	"testing"

	"github.com/lycaon/lycaon/test/contract/invariants"
	"github.com/lycaon/lycaon/test/contract/invariants/invariantstest"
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
	defer corpus.Close()
	res := invariants.Evaluate(corpus, invariantstest.Bare(invariantstest.Rule(t, outbox.Family, "mutators-announce-their-transition")))
	invariantstest.Expect(t, res, invariantstest.Violates, 3)
	const file = "internal/store/store.go"
	invariantstest.ExpectSites(t, res.Violations, []invariants.Finding{
		{Call: "check", Name: "violation", File: "lycaon/" + file, Line: 33, Column: 1, Key: file + ":auditWidget"},
		{Call: "check", Name: "violation", File: "lycaon/" + file, Line: 55, Column: 1, Key: file + ":RenameWidget"},
		{Call: "check", Name: "violation", File: "lycaon/" + file, Line: 65, Column: 1, Key: file + ":MarkSeen"},
	})
	invariantstest.Expect(t, invariants.Evaluate(corpus, invariantstest.Rule(t, outbox.Family, "enqueues-take-a-mutation-transaction")), invariantstest.Passes, 0)
}

func TestOutboxViolations(t *testing.T) {
	t.Parallel()
	const (
		store = "internal/store/store.go"
		save  = `package store
import (
	"database/sql"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/eventoutbox"
)
func save(q *db.Queries, o *eventoutbox.Outbox, tx *sql.Tx) {
	q.Save()
	$
}`
		enqueue = `o.EnqueueTx("saved", tx)`
		begin   = `tx, _ = conn.BeginTx(nil, nil)`
	)
	local := strings.Replace(save, "tx *sql.Tx", "conn *sql.DB, other fake", 1) + `
type fake struct{}
func (fake) BeginTx(any, any) (*sql.Tx, error) { return nil, nil }`
	mutation := map[string]string{
		"lycaon/internal/db/queries/save.sql": "-- name: Save :exec\nUPDATE worker_jobs SET state = 'done';",
		"lycaon/internal/db/db.go":            "package db\ntype Queries struct{}\nfunc (*Queries) Save() {}",
		"lycaon/internal/eventoutbox/outbox.go": `package eventoutbox
import "database/sql"
type Outbox struct{}
func (*Outbox) EnqueueTx(topic string, tx *sql.Tx) {}`,
	}
	wiring := map[string]string{
		"lycaon/internal/app/wire.go": `package app
import "github.com/lycaon/lycaon/internal/store"
func wire(s *store.First) { s.SetEventOutbox() }`,
	}
	for _, tc := range []struct {
		name, key string
		line      int
		base      map[string]string
		source    string
		bad, good string
	}{
		{"mutators-announce-their-transition", store + ":save", 7, mutation, save, "", enqueue},
		{"enqueues-take-a-mutation-transaction", store + ":save", 9, mutation, save,
			"{ var tx *sql.Tx; " + enqueue + " }", enqueue},
		{"enqueues-take-a-mutation-transaction", store + ":save", 9, mutation, save,
			"tx = nil; " + enqueue, enqueue},
		{"enqueues-take-a-mutation-transaction", store + ":save", 9, mutation, local,
			"var tx *sql.Tx; " + enqueue + "; " + begin, "var tx *sql.Tx; " + begin + "; " + enqueue},
		{"enqueues-take-a-mutation-transaction", store + ":save", 9, mutation, local,
			"tx, _ := other.BeginTx(nil, nil); " + enqueue, "tx, _ := conn.BeginTx(nil, nil); " + enqueue},
		{"outbox-bearing-stores-are-wired", store + ":Second.SetEventOutbox", 5, wiring,
			"package store\ntype First struct{}\nfunc (*First) SetEventOutbox() {}\n$",
			"type Second struct{}\nfunc (*Second) SetEventOutbox() {}", ""},
		{"outbox-bearing-stores-are-wired", store + ":Second.SetEventOutbox", 5, wiring,
			`package store
type First struct{ child Second }
func (s *First) SetEventOutbox() { $ }
type Second struct{}
func (*Second) SetEventOutbox() {}`, "", "s.child.SetEventOutbox()"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			rule := invariantstest.Bare(invariantstest.Rule(t, outbox.Family, tc.name))
			for _, want := range []invariantstest.Outcome{invariantstest.Violates, invariantstest.Passes} {
				change := tc.bad
				if want == invariantstest.Passes {
					change = tc.good
				}
				files := invariantstest.With(tc.base, map[string]string{
					"lycaon/" + store: strings.Replace(tc.source, "$", change, 1),
				})
				corpus := invariantstest.Fixture(t, files)
				res := invariants.Evaluate(corpus, rule)
				corpus.Close()
				invariantstest.Expect(t, res, want, 1)
				if want == invariantstest.Violates {
					col := res.Violations[0].Column
					if col <= 0 {
						t.Fatalf("expected non-zero column for %s:%d", store, tc.line)
					}
					invariantstest.ExpectSite(t, res.Violations, "lycaon/"+store, tc.line, col, invariants.ID{Call: "check", Finding: "violation", Key: tc.key})
				}
			}
		})
	}
}

func TestOpenRunExamples(t *testing.T) {
	t.Parallel()
	const store = "internal/store/store.go"
	base := map[string]string{
		"lycaon/internal/db/schema.sql": `CREATE TABLE workflow_runs (id TEXT PRIMARY KEY);
CREATE TABLE jobs (id TEXT PRIMARY KEY, name TEXT, workflow_run_id TEXT);`,
		"lycaon/internal/db/queries/jobs.sql": `-- name: InsertJob :exec
INSERT INTO jobs (id, workflow_run_id) VALUES (?, ?);

-- name: MoveJob :exec
UPDATE jobs SET workflow_run_id = ? WHERE id = ?;

-- name: RenameJob :exec
UPDATE jobs SET name = ? WHERE workflow_run_id = ?;`,
		"lycaon/internal/db/db.go": `package db
type Queries struct{}
func (*Queries) InsertJob() {}
func (*Queries) MoveJob() {}
func (*Queries) RenameJob() {}`,
		"lycaon/internal/workflow/runstate/open.go": `package runstate
import "github.com/lycaon/lycaon/internal/db"
func RequireOpenRun(q *db.Queries) {}
func RefuseEnded() {}`,
		"lycaon/internal/workflow/persistence/transactions.go": `package persistence
type Transactions struct{}
func (*Transactions) revisionConflict() {}`,
	}
	const ask = "runstate.RequireOpenRun(q)\n\t"
	for _, tc := range []struct{ name, bad, good string }{
		{"a new row", "q.InsertJob()", ask + "q.InsertJob()"},
		{"a row that changes its run", "q.MoveJob()", ask + "q.MoveJob()"},
		{"a row that keeps its run", "q.InsertJob()", "q.RenameJob()"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			rule := invariantstest.Bare(invariantstest.Rule(t, outbox.RunFamily, "additions-ask-their-run"))
			for body, want := range map[string]invariantstest.Outcome{tc.bad: invariantstest.Violates, tc.good: invariantstest.Passes} {
				corpus := invariantstest.Fixture(t, invariantstest.With(base, map[string]string{"lycaon/" + store: `package store
import (
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/workflow/runstate"
)
var _ = runstate.RequireOpenRun
func save(q *db.Queries) {
	` + body + `
}`}))
				res := invariants.Evaluate(corpus, rule)
				corpus.Close()
				invariantstest.Expect(t, res, want, 1)
				if want == invariantstest.Violates {
					invariantstest.ExpectSite(t, res.Violations, "lycaon/"+store, 7, 1, invariants.ID{Call: "check", Finding: "violation", Key: store + ":save"})
				}
			}
		})
	}
}

func TestUnannouncedCallerOfCoveredTxScopedHelperIsCaught(t *testing.T) {
	t.Parallel()
	rule := invariantstest.Bare(invariantstest.Rule(t, outbox.Family, "mutators-announce-their-transition"))
	files := map[string]string{
		"lycaon/go.mod": "module github.com/lycaon/lycaon\n\ngo 1.26\n",
		"lycaon/internal/db/queries/jobs.sql": `-- name: InsertWorkerJob :exec
INSERT INTO worker_jobs (id) VALUES (?);`,
		"lycaon/internal/db/db.go": `package db
type Queries struct{}
func (*Queries) InsertWorkerJob() {}`,
		"lycaon/internal/eventoutbox/outbox.go": `package eventoutbox
import "database/sql"
type Outbox struct{}
func (*Outbox) EnqueueTx(*sql.Tx) {}`,
		"lycaon/internal/worker/store.go": `package worker
import (
	"database/sql"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/eventoutbox"
)
func insertTask(q *db.Queries) { q.InsertWorkerJob() }
func InsertTask(q *db.Queries, o *eventoutbox.Outbox, tx *sql.Tx) {
	insertTask(q)
	o.EnqueueTx(tx)
}
func EnqueueWithTx(q *db.Queries) {
	insertTask(q)
}`,
	}
	corpus := invariantstest.Fixture(t, files)
	res := invariants.Evaluate(corpus, rule)
	corpus.Close()
	invariantstest.Expect(t, res, invariantstest.Violates, 1)
	invariantstest.ExpectSite(t, res.Violations, "lycaon/internal/worker/store.go", 12, 1, invariants.ID{Call: "check", Finding: "violation", Key: "internal/worker/store.go:EnqueueWithTx"})
}
