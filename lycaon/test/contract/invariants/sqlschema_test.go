package invariants_test

import (
	"strings"
	"testing"

	"github.com/lycaon/lycaon/test/contract/invariants"
	"github.com/lycaon/lycaon/test/contract/invariants/invariantstest"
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
				file, col := tc.site.File, 0
				if !strings.HasPrefix(file, "lycaon/") {
					file = "lycaon/" + file
					col = 11
				}
				invariantstest.ExpectSite(t, result.Violations, file, tc.site.Line, col, invariants.ID{Call: "check", Finding: "violation", Key: tc.site.Key})
			}
		})
	}
}

func TestUndecidedOverlaysUseTheView(t *testing.T) {
	t.Parallel()
	rule := invariantstest.Rule(t, sqlschema.Family, "undecided-overlays-use-the-view")
	baseSchema := "CREATE VIEW IF NOT EXISTS undecided_worker_overlays AS SELECT id FROM worker_jobs WHERE merge_status = 'pending';\n"
	for name, tc := range map[string]struct {
		files map[string]string
		want  invariantstest.Outcome
		site  invariants.Finding
	}{
		"view query and update assignment pass": {
			files: map[string]string{
				"lycaon/internal/db/schema.sql":              baseSchema,
				"lycaon/internal/db/queries/worker_jobs.sql": "SELECT id FROM undecided_worker_overlays;\nUPDATE worker_jobs SET merge_status = 'pending' WHERE id = ?;\n",
			},
			want: invariantstest.Passes,
		},
		"direct WHERE merge_status = pending fails": {
			files: map[string]string{
				"lycaon/internal/db/schema.sql":              baseSchema,
				"lycaon/internal/db/queries/worker_jobs.sql": "SELECT id FROM worker_jobs WHERE merge_status = 'pending';\n",
			},
			want: invariantstest.Violates,
			site: invariants.Finding{File: "lycaon/internal/db/queries/worker_jobs.sql", Line: 1, Key: "lycaon/internal/db/queries/worker_jobs.sql"},
		},
		"aliased AND j.merge_status = pending fails": {
			files: map[string]string{
				"lycaon/internal/db/schema.sql":          baseSchema,
				"lycaon/internal/db/queries/workers.sql": "SELECT j.id FROM worker_jobs j WHERE j.project_id = ? AND j.merge_status = 'pending';\n",
			},
			want: invariantstest.Violates,
			site: invariants.Finding{File: "lycaon/internal/db/queries/workers.sql", Line: 1, Key: "lycaon/internal/db/queries/workers.sql"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			result := invariants.Evaluate(invariantstest.Fixture(t, tc.files), rule)
			invariantstest.Expect(t, result, tc.want, 1)
			if tc.want == invariantstest.Violates {
				invariantstest.ExpectSite(t, result.Violations, tc.site.File, tc.site.Line, result.Violations[0].Column, invariants.ID{Call: "check", Finding: "violation", Key: tc.site.Key})
			}
		})
	}
}
