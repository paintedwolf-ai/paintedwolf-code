package invariants_test

import (
	"github.com/lycaon/lycaon/test/contract/invariants/invariantstest"
	"testing"

	"github.com/lycaon/lycaon/test/contract/invariants"
	"github.com/lycaon/lycaon/test/contract/invariants/sqlschema"
)

const peopleSchema = `PRAGMA foreign_keys = ON;
CREATE TABLE people (id TEXT PRIMARY KEY) STRICT;
CREATE TABLE notes (
    id TEXT PRIMARY KEY,
    author_person_id TEXT NOT NULL REFERENCES people(id)
) STRICT;
CREATE INDEX idx_notes_author ON notes(author_person_id);
`

// The family invariantstest.Fails on each kind of drift, shown on rows over the live
// schema.
func TestSQLSchemaFailsClosed(t *testing.T) {
	t.Parallel()
	columns := invariantstest.Rule(t, sqlschema.Family, "person-columns-are-keyed-constrained-and-indexed")
	actors := invariantstest.Bare(invariantstest.Rule(t, sqlschema.Family, "person-actor-vocabulary-names-the-person"))
	actors.Exempt = []invariants.Exemption{{Key: "retired_table", Reason: "fixture"}}
	tree := func(schema string) map[string]string {
		return map[string]string{invariants.SchemaPath: schema}
	}
	for name, tc := range map[string]struct {
		rule  invariants.Invariant
		files map[string]string
		want  invariantstest.Outcome
	}{
		"clean": {rule: columns, files: tree(peopleSchema), want: invariantstest.Passes},
		"seeded violation": {rule: columns, files: tree(`CREATE TABLE people (id TEXT PRIMARY KEY) STRICT;
CREATE TABLE notes (id TEXT PRIMARY KEY, author_person_id TEXT NOT NULL REFERENCES people(id)) STRICT;
`), want: invariantstest.Violates},
		"renamed anchor":  {rule: columns, files: map[string]string{"lycaon/internal/db/store.sql": peopleSchema}, want: invariantstest.MissesAnchor},
		"stale exemption": {rule: actors, files: tree(peopleSchema), want: invariantstest.StaleExemption},
		"empty corpus":    {rule: columns, files: tree("PRAGMA foreign_keys = ON;\n"), want: invariantstest.Fails},
		"unparsable file": {rule: columns, files: tree("CREATE TABLE people (id TEXT PRIMARY KEY\n"), want: invariantstest.Fails},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			invariantstest.Expect(t, invariants.Evaluate(invariantstest.Fixture(t, tc.files), tc.rule), tc.want, 1)
		})
	}
}

func TestSQLSchemaVocabularyListsOnlyStripValuesMarkInSchema(t *testing.T) {
	t.Parallel()
	rule := invariantstest.Rule(t, sqlschema.Family, "vocabulary-lists-have-declared-sources")
	markedSchema := `CREATE TABLE items (
    status TEXT NOT NULL CHECK (status IN (
        -- values:internal/sample.Status
        'open', 'closed'
    ))
) STRICT;
`
	markedQuery := `SELECT * FROM items WHERE status IN (
    -- values:internal/sample.Status
    'open', 'closed'
);
`
	markedGo := "package db\n\nconst q = \"SELECT * FROM items WHERE status IN (\\n-- values:internal/sample.Status\\n'open', 'closed')\"\n"
	quotedDashDashQuery := `SELECT * FROM items WHERE tag = '--' AND status IN ('open', 'closed');
`
	escapedQuoteDashDashQuery := `SELECT * FROM items WHERE tag = 'it''s -- ok' AND status IN ('open', 'closed');
`
	plainCommentQuery := `SELECT * FROM items WHERE status IN (
    -- plain SQL comment
    'open', 'closed'
);
`

	base := func(extra map[string]string) map[string]string {
		files := map[string]string{
			invariants.SchemaPath:        markedSchema,
			"lycaon/internal/db/stub.go": "package db\n",
			"lycaon/cmd/stub/stub.go":    "package stub\n",
			"lycaon/pkg/stub/stub.go":    "package stub\n",
		}
		for k, v := range extra {
			files[k] = v
		}
		return files
	}

	for name, tc := range map[string]struct {
		files map[string]string
		want  invariantstest.Outcome
	}{
		"schema values mark allowed": {
			files: base(nil),
			want:  invariantstest.Passes,
		},
		"non-schema sql values mark rejected": {
			files: base(map[string]string{
				"lycaon/internal/db/queries/a.sql": markedQuery,
			}),
			want: invariantstest.Violates,
		},
		"go sql literal values mark rejected": {
			files: base(map[string]string{
				"lycaon/internal/db/sample.go": markedGo,
			}),
			want: invariantstest.Violates,
		},
		"quoted dash-dash literal does not hide following IN list": {
			files: base(map[string]string{
				"lycaon/internal/db/queries/quoted.sql": quotedDashDashQuery,
			}),
			want: invariantstest.Violates,
		},
		"escaped single quote before dash-dash does not hide following IN list": {
			files: base(map[string]string{
				"lycaon/internal/db/queries/escaped.sql": escapedQuoteDashDashQuery,
			}),
			want: invariantstest.Violates,
		},
		"plain SQL line comment inside IN list rejected": {
			files: base(map[string]string{
				"lycaon/internal/db/queries/comment.sql": plainCommentQuery,
			}),
			want: invariantstest.Violates,
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			invariantstest.Expect(t, invariants.Evaluate(invariantstest.Fixture(t, tc.files), rule), tc.want, 1)
		})
	}
}

func TestSQLSchemaGuardedExtractions(t *testing.T) {
	t.Parallel()
	rule := invariantstest.Bare(invariantstest.Rule(t, sqlschema.Family, "sql-queries-guard-json-extract-with-json-valid"))
	const protected = "CASE WHEN json_valid(data) THEN json_extract(data, '$.id') END"
	for name, tc := range map[string]struct {
		expr string
		want invariantstest.Outcome
	}{
		"nested call":       {"CASE WHEN json_valid(item) THEN length(json_extract(item, '$.name')) END", invariantstest.Passes},
		"other column":      {"json_extract(data, '$.name')", invariantstest.Violates},
		"sibling case arm":  {"CASE WHEN json_valid(item) THEN 1 ELSE json_extract(item, '$.name') END", invariantstest.Violates},
		"literal":           {"'json_valid(item)', json_extract(item, '$.name')", invariantstest.Violates},
		"subquery":          {"json_extract((SELECT item FROM rows), '$.id')", invariantstest.Violates},
		"stored value":      {"json_extract(t.value, '$.id') FROM rows t", invariantstest.Violates},
		"virtual value":     {"json_extract(t.value, '$.id') FROM json_each(sqlc.arg(items)) t", invariantstest.Passes},
		"alias in subquery": {"CASE WHEN json_valid(t.item) THEN (SELECT json_extract(t.item, '$.name') FROM rows t) END", invariantstest.Violates},
		"bound name":        {"json_extract(sqlc.arg(data), '$.name')", invariantstest.Passes},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			fixture := invariantstest.Fixture(t, map[string]string{
				"lycaon/internal/db/queries/items.sql": "-- name: Item :one\nSELECT " + protected + ", " + tc.expr + ";",
			})
			result := invariants.Evaluate(fixture, rule)
			invariantstest.Expect(t, result, tc.want, 1)
			if tc.want == invariantstest.Violates {
				invariantstest.ExpectSite(t, result.Violations, "internal/db/queries/items.sql", 1, "")
			}
		})
	}
}

func TestWorkerObservationOwners(t *testing.T) {
	t.Parallel()
	rule := invariantstest.Rule(t, sqlschema.Family, "only-the-effective-worker-round-decides-producer-readiness")
	fixture := invariantstest.Fixture(t, map[string]string{
		"lycaon/pkg/api/api.go": `package api
func WorkerOutputState() {}
func WorkerOutputReady() {}
`,
		"lycaon/internal/db/db.go": `package db
type Queries struct{}
func (Queries) WorkerPrerequisiteStates() {}
func (Queries) LatestAcceptedWorkerReport() {}
`,
		"lycaon/internal/worker/jobstate/reader.go": `package jobstate
import "github.com/lycaon/lycaon/internal/db"
import "github.com/lycaon/lycaon/pkg/api"
type Reader struct{}
func Prerequisite() { api.WorkerOutputState() }
func loadWorkerPrerequisites(q db.Queries) { q.WorkerPrerequisiteStates() }
func (Reader) EnqueueJobEventTx(q db.Queries) { q.WorkerPrerequisiteStates() }
`,
		"lycaon/internal/app/build.go": `package app
import "github.com/lycaon/lycaon/internal/db"
type serveBuilder struct{}
func (serveBuilder) blockedPrerequisites(q db.Queries) { _ = q.WorkerPrerequisiteStates }
`,
		"lycaon/internal/worker/report.go": `package worker
import "github.com/lycaon/lycaon/internal/db"
func latestAcceptedReport(q db.Queries) { q.LatestAcceptedWorkerReport() }
`,
		"lycaon/internal/roster/roster.go": `package roster
import "github.com/lycaon/lycaon/internal/db"
import "github.com/lycaon/lycaon/pkg/api"
func read(q db.Queries) {
	api.WorkerOutputReady()
	_ = q.WorkerPrerequisiteStates
	q.LatestAcceptedWorkerReport()
	api.WorkerOutputState()
}
`,
	})
	result := invariants.Evaluate(fixture, rule)
	invariantstest.Expect(t, result, invariantstest.Violates, 4)
	for line := 5; line <= 8; line++ {
		invariantstest.ExpectSite(t, result.Violations, "internal/roster/roster.go", line, "")
	}
}

func TestWorkerInstructionReaders(t *testing.T) {
	t.Parallel()
	rule := invariantstest.Rule(t, sqlschema.Family, "worker-instructions-have-one-reader-per-row")
	files := map[string]string{
		"lycaon/internal/db/db.go": `package db
type Workers struct{ CharterJson, FilesJson, CriteriaJson string }
type WorkerJobs struct{ FilesJson string }
`,
		"lycaon/internal/workerrecords/read.go": `package workerrecords
import "github.com/lycaon/lycaon/internal/db"
type Worker struct{}
func (*Worker) readInstructions(row db.Workers) { _, _, _ = row.CharterJson, row.FilesJson, row.CriteriaJson }
`,
		"lycaon/internal/worker/jobstate/read.go": `package jobstate
import "github.com/lycaon/lycaon/internal/db"
type Reader struct{}
func (Reader) FromRow(row db.WorkerJobs) { _ = row.FilesJson }
`,
	}
	invariantstest.Expect(t, invariants.Evaluate(invariantstest.Fixture(t, files), rule), invariantstest.Passes, 0)
	files["lycaon/internal/other/read.go"] = `package other
import "github.com/lycaon/lycaon/internal/db"
type Alias = db.Workers
type nested struct { db.WorkerJobs }
func read(w *Alias, job nested) {
	_ = w.CharterJson
	_ = w.FilesJson
	_ = w.CriteriaJson
	_ = job.FilesJson
}
`
	result := invariants.Evaluate(invariantstest.Fixture(t, files), rule)
	invariantstest.Expect(t, result, invariantstest.Violates, 4)
	for line := 6; line <= 9; line++ {
		invariantstest.ExpectSite(t, result.Violations, "internal/other/read.go", line, "")
	}
}
