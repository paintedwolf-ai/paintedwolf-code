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

func TestPersonColumnsAreIndexed(t *testing.T) {
	t.Parallel()
	columns := invariantstest.Rule(t, sqlschema.Family, "person-columns-are-keyed-constrained-and-indexed")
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
		site  invariants.Finding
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
			site: invariants.Finding{File: "lycaon/internal/db/queries/a.sql", Line: 1, Key: "lycaon/internal/db/queries/a.sql:status"},
		},
		"go sql literal values mark rejected": {
			files: base(map[string]string{
				"lycaon/internal/db/sample.go": markedGo,
			}),
			want: invariantstest.Violates,
			site: invariants.Finding{File: "internal/db/sample.go", Line: 3, Key: "internal/db/sample.go:<package>:status"},
		},
		"quoted dash-dash literal does not hide following IN list": {
			files: base(map[string]string{
				"lycaon/internal/db/queries/quoted.sql": quotedDashDashQuery,
			}),
			want: invariantstest.Violates,
			site: invariants.Finding{File: "lycaon/internal/db/queries/quoted.sql", Line: 1, Key: "lycaon/internal/db/queries/quoted.sql:status"},
		},
		"escaped single quote before dash-dash does not hide following IN list": {
			files: base(map[string]string{
				"lycaon/internal/db/queries/escaped.sql": escapedQuoteDashDashQuery,
			}),
			want: invariantstest.Violates,
			site: invariants.Finding{File: "lycaon/internal/db/queries/escaped.sql", Line: 1, Key: "lycaon/internal/db/queries/escaped.sql:status"},
		},
		"plain SQL line comment inside IN list rejected": {
			files: base(map[string]string{
				"lycaon/internal/db/queries/comment.sql": plainCommentQuery,
			}),
			want: invariantstest.Violates,
			site: invariants.Finding{File: "lycaon/internal/db/queries/comment.sql", Line: 1, Key: "lycaon/internal/db/queries/comment.sql:status"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			result := invariants.Evaluate(invariantstest.Fixture(t, tc.files), rule)
			invariantstest.Expect(t, result, tc.want, 1)
			if tc.want == invariantstest.Violates {
				invariantstest.ExpectSite(t, result.Violations, tc.site.File, tc.site.Line, tc.site.Key)
			}
		})
	}
}

func TestUndecidedChangesIgnoreRoundOutcome(t *testing.T) {
	t.Parallel()
	rule := invariantstest.Rule(t, sqlschema.Family, "undecided-changes-ignore-round-outcome")
	apiStub := `package api

type WorkerStatus string
type WorkerMergeStatus string

const (
	WorkerStatusComplete     WorkerStatus      = "complete"
	WorkerMergeStatusPending WorkerMergeStatus = "pending"
)

func (s WorkerMergeStatus) IsInFlight() bool { return s == WorkerMergeStatusPending }

type WorkerTask struct {
	Status      WorkerStatus
	MergeStatus WorkerMergeStatus
}

func WorkerTaskOverlayOpen(task *WorkerTask) bool {
	return task != nil && task.MergeStatus.IsInFlight()
}
`
	base := func(extra map[string]string) map[string]string {
		files := map[string]string{
			invariants.SchemaPath:             "CREATE TABLE worker_jobs (id TEXT PRIMARY KEY, status TEXT, merge_status TEXT) STRICT;\n",
			"lycaon/pkg/api/worker_stub.go":   apiStub,
			"lycaon/internal/sample/dummy.go": "package sample\n",
		}
		for k, v := range extra {
			files[k] = v
		}
		return files
	}
	for name, tc := range map[string]struct {
		files map[string]string
		want  invariantstest.Outcome
		site  invariants.Finding
	}{
		"passing Go uses merge status alone": {
			files: base(map[string]string{
				"lycaon/internal/sample/check.go": "package sample\n\nimport \"github.com/lycaon/lycaon/pkg/api\"\n\nfunc pending(t api.WorkerTask) bool { return t.MergeStatus == api.WorkerMergeStatusPending }\n",
			}),
			want: invariantstest.Passes,
		},
		"failing Go joins complete with pending": {
			files: base(map[string]string{
				"lycaon/internal/sample/check.go": "package sample\n\nimport \"github.com/lycaon/lycaon/pkg/api\"\n\nfunc pending(t api.WorkerTask) bool { return t.Status == api.WorkerStatusComplete && t.MergeStatus == api.WorkerMergeStatusPending }\n",
			}),
			want: invariantstest.Violates,
			site: invariants.Finding{File: "internal/sample/check.go", Line: 5, Key: "internal/sample/check.go:pending"},
		},
		"failing SQL joins complete with pending": {
			files: base(map[string]string{
				"lycaon/internal/db/queries/sample.sql": "SELECT id FROM worker_jobs WHERE status = 'complete' AND merge_status = 'pending';\n",
			}),
			want: invariantstest.Violates,
			site: invariants.Finding{File: "lycaon/internal/db/queries/sample.sql", Line: 1, Key: "lycaon/internal/db/queries/sample.sql:complete-and-pending"},
		},
		"passing SQL queries view": {
			files: base(map[string]string{
				"lycaon/internal/db/queries/sample.sql": "SELECT id FROM undecided_worker_overlays;\n",
			}),
			want: invariantstest.Passes,
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			result := invariants.Evaluate(invariantstest.Fixture(t, tc.files), rule)
			invariantstest.Expect(t, result, tc.want, 1)
			if tc.want == invariantstest.Violates {
				invariantstest.ExpectSite(t, result.Violations, tc.site.File, tc.site.Line, tc.site.Key)
			}
		})
	}
}
