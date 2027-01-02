package promptrender

import (
	"testing"

	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
)

func TestOfferedStatementsAreHeldToTheirReader(t *testing.T) {
	t.Parallel()
	planService, err := recordrelations.WriteService(recordrelations.Plan)
	testutil.FailErr(t, "plan service", err)
	verdictService, err := recordrelations.WriteService(recordrelations.Verdicts)
	testutil.FailErr(t, "verdict service", err)
	reader := func(services ...string) prompts.Reader {
		r, err := prompts.NewReader(prompts.HostFacts{
			Profiles: []sandbox.ToolProfile{{
				ID:                    prompts.CoordinatorProfileID,
				Tools:                 map[string]bool{"command": true},
				CommandEffects:        toolcontract.AllCommandEffects(),
				RecordWriteOperations: recordrelations.WriteOperations(),
			}},
			RootCount:       1,
			RecordsDatabase: `"$db/records.db"`,
			RecordServices:  services,
			SessionMode:     "agent",
		}, prompts.TurnProjection{ProfileID: prompts.CoordinatorProfileID, Declared: true})
		testutil.FailErr(t, "reader", err)
		return r
	}
	lead, planless := reader(planService, verdictService), reader()
	const insert = "sqlite3 \"$db/records.db\" \"INSERT INTO plan(label) VALUES ('<deliverable>')\""
	for _, tc := range []struct {
		name   string
		text   string
		reader prompts.Reader
		want   int
	}{
		{"a change that the reader may make", insert, lead, 0},
		{"the same change without its service", insert, planless, 1},
		{"a number left to the reader", `sqlite3 "$db/records.db" "UPDATE plan SET state = 'done' WHERE id = <id>"`, lead, 0},
		{"a statement over several lines", "sqlite3 \"$db/records.db\" <<'SQL'\nINSERT INTO plan(label)\nVALUES ('it''s done');\nSQL\n", lead, 0},
		{"approved json mutation functions", "sqlite3 \"$db/records.db\" <<'SQL'\nUPDATE verdicts SET verdict = json_set(json_remove(json_replace(json_patch(verdict, '{}'), '$.a', 1), '$.b'), '$.set_asides', json_insert('[]', '$[#]', json_object('reason', 'r'))) WHERE id = 'v1';\nSQL\n", lead, 0},
		{"an unapproved sql function", `sqlite3 -readonly "$db/records.db" "SELECT load_extension('x') FROM plan"`, lead, 1},
		{"a column that the table has not", `sqlite3 "$db/records.db" "INSERT INTO plan(labels) VALUES ('a')"`, lead, 1},
		{"a column that the host fills", `sqlite3 "$db/records.db" "INSERT INTO plan(id, label) VALUES (1, 'a')"`, lead, 1},
		{"a statement with a mistake", `sqlite3 "$db/records.db" "INSERT INTO plan(label) VALUES ('a'"`, lead, 1},
		{"a read", `sqlite3 -readonly "$db/records.db" "SELECT id, label FROM plan"`, planless, 0},
		{"a read of a missing table", `sqlite3 -readonly "$db/records.db" "SELECT id FROM plans"`, lead, 1},
		{"no statement", `sqlite3 "$db/records.db" and then ask`, lead, 1},
	} {
		if got := offeredStatementViolations(tc.text, tc.reader); len(got) != tc.want {
			t.Errorf("%s: %d violations, want %d: %v", tc.name, len(got), tc.want, got)
		}
	}
}
