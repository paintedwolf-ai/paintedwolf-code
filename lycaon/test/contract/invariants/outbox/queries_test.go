package outbox

import (
	"strings"
	"testing"
)

func TestSQLCMutatingReDetectsInsertOrIgnoreAndReplace(t *testing.T) {
	cases := []struct {
		name string
		sql  string
		want string
	}{
		{"insert or ignore", "INSERT OR IGNORE INTO workflow_steps (id) VALUES (?);", "workflow_steps"},
		{"insert or replace", "INSERT OR REPLACE INTO outbox_events (id) VALUES (?);", "outbox_events"},
		{"update or ignore", "UPDATE OR IGNORE workflow_runs SET status = ? WHERE id = ?;", "workflow_runs"},
		{"plain insert", "INSERT INTO sessions (id) VALUES (?);", "sessions"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			matches := sqlcMutatingRe.FindAllStringSubmatch(tc.sql, -1)
			if len(matches) != 1 || strings.ToLower(matches[0][1]) != tc.want {
				t.Fatalf("matches for %q = %v, want table %q", tc.sql, matches, tc.want)
			}
		})
	}
}
