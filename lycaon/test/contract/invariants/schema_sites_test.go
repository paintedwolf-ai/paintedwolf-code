package invariants_test

import (
	"strings"
	"testing"

	"github.com/lycaon/lycaon/test/contract/invariants"
	"github.com/lycaon/lycaon/test/contract/invariants/invariantstest"
	"github.com/lycaon/lycaon/test/contract/invariants/sqlschema"
)

func TestSchemaSites(t *testing.T) {
	t.Parallel()
	// The lifetime registry covers every table in the store. Use its matching
	// schema as the control and insert one new table at a known position.
	corpus, err := invariants.Shared()
	if err != nil {
		t.Fatalf("load schema corpus: %v", err)
	}
	complete := corpus.Text(invariants.SchemaPath)
	const query = "lycaon/internal/db/queries/list.sql"
	const trigger = `CREATE TABLE worker_jobs(id INTEGER);
CREATE TABLE audits(id INTEGER);
CREATE TABLE event_outbox(id INTEGER);
CREATE TRIGGER record AFTER INSERT ON worker_jobs BEGIN $; END;
`
	for _, tc := range []struct {
		rule, key, schema, bad, good string
		line                         int
	}{
		{"person-columns-are-keyed-constrained-and-indexed", "notes.author_person_id",
			peopleSchema + "$", "DROP INDEX idx_notes_author;", "", 3},
		{"person-actor-vocabulary-names-the-person", "events",
			peopleSchema + "CREATE TABLE events (actor_kind TEXT CHECK(actor_kind IN ('$')));", "human", "machine", 8},
		{"no-trigger-writes-the-event-outbox", "record",
			trigger, "INSERT INTO event_outbox VALUES (new.id)", "INSERT INTO audits VALUES (new.id)", 4},
		{"event-tables-have-no-inserting-triggers", "record",
			trigger, "INSERT INTO audits VALUES (new.id)", "UPDATE audits SET id = new.id", 4},
		{"every-table-declares-its-lifetime", "unregistered",
			"$\n" + complete, "CREATE TABLE unregistered(id INTEGER);", "", 1},
		{"enum-columns-match-go", "visitor",
			"CREATE TABLE people(role TEXT CHECK(role IN ('',\n-- values:internal/people.Role\n'host'$)));", ",'visitor'", "", 3},
		{"record-stamps-are-never-domain-time", "internal/db/queries/list.sql",
			"CREATE TABLE items(updated_at INTEGER, created_at INTEGER);", "updated_at", "created_at", 2},
	} {
		t.Run(tc.rule, func(t *testing.T) {
			t.Parallel()
			rule := invariantstest.Bare(invariantstest.Rule(t, sqlschema.Family, tc.rule))
			for _, pair := range []struct {
				value string
				want  invariantstest.Outcome
			}{{tc.bad, invariantstest.Violates}, {tc.good, invariantstest.Passes}} {
				files := map[string]string{invariants.SchemaPath: strings.Replace(tc.schema, "$", pair.value, 1)}
				path := invariants.SchemaPath
				switch tc.rule {
				case "event-tables-have-no-inserting-triggers":
					files = invariantstest.With(outboxFixture, files)
				case "enum-columns-match-go":
					files["lycaon/internal/people/role.go"] = "package people\ntype Role string\nconst Host Role = \"host\"\n"
				case "record-stamps-are-never-domain-time":
					files[query] = "-- name: List :many\nSELECT * FROM items ORDER BY " + pair.value + ";"
					files["lycaon/internal/db/sql.go"] = "package db\n"
					path = query
				}
				c := invariantstest.Fixture(t, files)
				res := invariants.Evaluate(c, rule)
				c.Close()
				invariantstest.Expect(t, res, pair.want, 1)
				if pair.want == invariantstest.Violates {
					id := invariants.ID{Call: "check", Finding: "violation", Key: tc.key}
					if tc.rule == "enum-columns-match-go" {
						id = invariants.ID{Call: "values_0", Finding: "only_in_registered", Key: tc.key}
					}
					invariantstest.ExpectSite(t, res.Violations, path, tc.line, 0, id)
				}
			}
		})
	}
}
