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
	actors.Exempt = []invariants.Exemption{{Call: "check", Finding: "violation", Key: "retired_table", Reason: "fixture"}}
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
		"lowercase in list rejected": {
			files: base(map[string]string{
				"lycaon/internal/db/queries/lower.sql": "SELECT * FROM roots WHERE kind in ('attached', 'draft');\n",
			}),
			want: invariantstest.Violates,
		},
		"empty sentinel only list preserved": {
			files: base(map[string]string{
				"lycaon/internal/db/queries/empty.sql": "SELECT * FROM roots WHERE kind IN ('');\n",
			}),
			want: invariantstest.Passes,
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			invariantstest.Expect(t, invariants.Evaluate(invariantstest.Fixture(t, tc.files), rule), tc.want, 1)
		})
	}
}

func TestSQLSchemaEnumColumnsCatchExtraBeforeMarkerMalformedAndPreserveAliases(t *testing.T) {
	t.Parallel()
	rule := invariantstest.Rule(t, sqlschema.Family, "enum-columns-match-go")
	const goPkg = `package sample
type RootKind string
type RootKindAlias = RootKind
const (
	RootKindUnset    RootKind      = ""
	RootKindAttached RootKind      = "attached"
	RootKindDraft    RootKindAlias = "draft"
	RootKindOutside  RootKind      = "outside"
)
`
	eval := func(schema string) invariants.Result {
		return invariants.Evaluate(invariantstest.Fixture(t, map[string]string{
			invariants.SchemaPath:          schema,
			"lycaon/internal/sample/go.go": goPkg,
		}), rule)
	}

	// Clean: wrapped across lines, inline comment, alias constant, empty sentinel ignored.
	clean := `CREATE TABLE project_roots (
    kind TEXT NOT NULL CHECK (kind IN (
        -- values:internal/sample.RootKind
        '',
        'attached',
        -- keep draft explicit
        'draft', 'outside'
    ))
) STRICT;
`
	invariantstest.Expect(t, eval(clean), invariantstest.Passes, 0)

	// Extra allowed literal before the values marker must be caught.
	extraBefore := `CREATE TABLE project_roots (
    kind TEXT NOT NULL CHECK (kind IN (
        'legacy',
        -- values:internal/sample.RootKind
        'attached', 'draft', 'outside'
    ))
) STRICT;
`
	invariantstest.Expect(t, eval(extraBefore), invariantstest.Violates, 1)

	// Malformed marker among valid markers must be caught instead of silently skipped.
	malformedAmongValid := `CREATE TABLE project_roots (
    kind TEXT NOT NULL CHECK (kind IN (
        -- values:internal/sample.RootKind
        'attached', 'draft', 'outside'
    )),
    other TEXT NOT NULL CHECK (other IN (
        -- values:internal/sample
        'attached', 'draft', 'outside'
    ))
) STRICT;
`
	invariantstest.Expect(t, eval(malformedAmongValid), invariantstest.Violates, 1)
}
