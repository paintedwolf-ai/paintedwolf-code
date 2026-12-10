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

// A literal list of identifier values fails wherever a statement lives outside
// a migration step; a codegen region passes.
func TestVocabularyListsFailInEveryStatementSource(t *testing.T) {
	t.Parallel()
	rule := invariantstest.Rule(t, sqlschema.Family, "vocabulary-lists-have-declared-sources")
	const region = "status IN (\n  -- codegen:Status:start\n  'open', 'closed'\n  -- codegen:Status:end\n)"
	files := func(extra map[string]string) map[string]string {
		base := map[string]string{
			invariants.SchemaPath:                    "CREATE TABLE notes (status TEXT NOT NULL CHECK (" + region + ")) STRICT;\n",
			"lycaon/internal/db/migrations/step.sql": "SELECT 1 FROM notes WHERE status IN ('open', 'closed');\n",
			"lycaon/internal/notes/open.sql":         "SELECT 1 FROM notes WHERE " + region + ";\n",
			"lycaon/internal/notes/notes.go":         "package notes\n\nconst bound = \"SELECT 1 FROM notes WHERE status IN (?, ?)\"\n",
		}
		for rel, body := range extra {
			base[rel] = body
		}
		return base
	}
	for name, tc := range map[string]struct {
		files map[string]string
		want  invariantstest.Outcome
	}{
		"declared":       {files: files(nil), want: invariantstest.Passes},
		"sql file":       {files: files(map[string]string{"lycaon/internal/notes/closed.sql": "SELECT 1 FROM notes WHERE status NOT IN ('open');\n"}), want: invariantstest.Violates},
		"go string":      {files: files(map[string]string{"lycaon/internal/notes/list.go": "package notes\n\nconst list = `SELECT 1 FROM notes WHERE status IN ('open', 'closed')`\n"}), want: invariantstest.Violates},
		"schema literal": {files: files(map[string]string{invariants.SchemaPath: "CREATE TABLE notes (status TEXT NOT NULL CHECK (status IN ('open', 'closed'))) STRICT;\n"}), want: invariantstest.Violates},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			invariantstest.Expect(t, invariants.Evaluate(invariantstest.Fixture(t, tc.files), rule), tc.want, 1)
		})
	}
}
